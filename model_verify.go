package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
)

type modelTestRequest struct {
	AuthID       string `json:"auth_id"`
	AuthIndex    string `json:"auth_index"`
	Model        string `json:"model"`
	ConfirmQuota bool   `json:"confirm_quota"`
}

func (w *warmer) testModel(raw []byte) managementResponse {
	var input modelTestRequest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > 8192 || !json.Valid(raw) || decoder.Decode(&input) != nil || strings.TrimSpace(input.AuthID) == "" {
		return jsonResponse(http.StatusBadRequest, map[string]string{"error": "请选择一个有效账号"})
	}
	input.Model = strings.TrimSpace(input.Model)
	if input.Model == "" || len(input.Model) > 512 || strings.IndexFunc(input.Model, unicode.IsControl) >= 0 {
		return jsonResponse(http.StatusBadRequest, map[string]string{"error": "请输入有效的模型名称"})
	}

	// 与预热轮次分开计数。重配置或卸载时等待在途验证完成并归档。
	w.mu.Lock()
	if !w.accepting || w.modelTests[input.AuthID] {
		message := "该账号正在测试，请稍后查看运行日志"
		if !w.accepting {
			message = errDisabled.Error()
		}
		w.mu.Unlock()
		return jsonResponse(http.StatusConflict, map[string]string{"error": message})
	}
	stateFile := w.cfg.StateFile
	if w.modelTests == nil {
		w.modelTests = make(map[string]bool)
	}
	w.modelTests[input.AuthID] = true
	w.runs.Add(1)
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		delete(w.modelTests, input.AuthID)
		w.mu.Unlock()
		w.runs.Done()
	}()

	accounts, err := w.codexAccounts()
	if err != nil {
		return jsonResponse(http.StatusBadGateway, map[string]string{"error": err.Error()})
	}
	var target authEntry
	for _, account := range accounts {
		if account.ID == input.AuthID && account.AuthIndex == input.AuthIndex {
			target = account
			break
		}
	}
	if target.ID == "" || target.Disabled || strings.EqualFold(target.Status, "disabled") {
		return jsonResponse(http.StatusConflict, map[string]string{"error": "账号已变更、停用或不存在，请刷新账号列表"})
	}
	conn, err := readConnection(stateFile)
	if err != nil {
		return jsonResponse(http.StatusConflict, map[string]string{"error": err.Error()})
	}
	w.mu.Lock()
	accepting := w.accepting
	guarded := w.quotaReasonLocked(target.ID, time.Now()) != ""
	w.mu.Unlock()
	if !accepting {
		return jsonResponse(http.StatusConflict, map[string]string{"error": errDisabled.Error()})
	}
	if !input.ConfirmQuota && guarded {
		return jsonResponse(http.StatusConflict, map[string]string{"error": "quota_confirmation_required"})
	}

	start := time.Now()
	r := verifyModel(conn, target, input.Model)
	r.DurationMS = time.Since(start).Milliseconds()
	level, message := "info", "模型测试成功"
	if !r.Success {
		level, message = "error", r.Error
	}
	w.log(level, "model.test", message, map[string]any{
		"auth_id": target.ID, "label": target.Label, "model": input.Model, "success": r.Success,
		"status_code": r.StatusCode, "duration_ms": r.DurationMS, "error_kind": r.ErrorKind,
	})
	// 内层 401/403 可能来自被测账号，不能让管理页误判当前登录失效。
	return jsonResponse(http.StatusOK, r)
}

func verifyModel(conn managementConnection, auth authEntry, model string) result {
	r := result{AuthID: auth.ID, Model: model}
	payload, _ := json.Marshal(map[string]string{"name": auth.ID, "auth_index": auth.AuthIndex, "model": model})
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, conn.URL+"/v8/management/credentials/verify", bytes.NewReader(payload))
	if err != nil {
		r.ErrorKind, r.Error = "connection", "CPA 后台管理地址无效，请重新连接"
		return r
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+conn.Key)
	resp, err := tokenRefreshClient.Do(req)
	if err != nil {
		r.ErrorKind, r.Error = failureForStatus(0)
		return r
	}
	defer resp.Body.Close()
	r.StatusCode = resp.StatusCode

	// 只读取验证回执。credential、原始错误与模型正文不返回页面，也不写日志。
	var receipt struct {
		Status     string `json:"status"`
		Verified   *bool  `json:"verified"`
		Error      string `json:"error"`
		Credential struct {
			ID        string `json:"id"`
			AuthIndex string `json:"auth_index"`
		} `json:"credential"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if err != nil || len(raw) > 1<<20 {
		r.ErrorKind, r.Error = failureForStatus(0)
		return r
	}
	if json.Unmarshal(raw, &receipt) != nil {
		receipt.Verified, receipt.Error = nil, ""
	}
	credential := receipt.Credential
	detail := strings.ToLower(receipt.Error)
	switch {
	case (credential.ID != "" && credential.ID != auth.ID) ||
		(credential.AuthIndex != "" && auth.AuthIndex != "" && credential.AuthIndex != auth.AuthIndex):
		r.ErrorKind, r.Error = "uncertain", "CPA 回执中的账号不匹配，测试结果未确认"
	case resp.StatusCode == http.StatusOK && receipt.Status == "ok" && receipt.Verified != nil && *receipt.Verified && receipt.Error == "":
		r.Success = true
	case receipt.Verified == nil && (resp.StatusCode == 401 || resp.StatusCode == 403):
		r.ErrorKind, r.Error = "management_auth", "CPA 拒绝后台管理认证，请在顶部重新连接"
	case receipt.Error == "auth file not found":
		r.ErrorKind, r.Error = "account_missing", "CPA 找不到该账号，请刷新账号列表"
	case receipt.Verified == nil && resp.StatusCode == 404:
		r.ErrorKind, r.Error = "unsupported", "CPA 模型验证接口不可用，请检查 CPA 版本和管理地址"
	case strings.Contains(detail, "requires sign-in"):
		r.ErrorKind, r.Error = "authorization", "该账号需要重新登录后才能测试"
	case strings.Contains(detail, "credential is disabled"):
		r.ErrorKind, r.Error = "disabled", "账号已停用，请刷新账号列表"
	case strings.Contains(detail, "model_not_found"), strings.Contains(detail, "model not found"), strings.Contains(detail, "unsupported model"):
		r.ErrorKind, r.Error = "model", "模型不存在或当前账号无权使用，请检查模型名称和权限"
	case strings.Contains(detail, "proxy connect"), strings.Contains(detail, "proxyconnect"), strings.Contains(detail, "socks connect"):
		r.ErrorKind, r.Error = "proxy", "代理连接失败，请检查该账号使用的代理出口"
	case strings.Contains(detail, "context deadline exceeded"), strings.Contains(detail, "i/o timeout"):
		r.ErrorKind, r.Error = "uncertain", "连接上游超时，结果未确认，请先检查 CPA 日志"
	case resp.StatusCode == 409:
		r.ErrorKind, r.Error = "uncertain", "账号状态冲突，验证结果未生效，请刷新账号列表"
	case resp.StatusCode == 403:
		r.ErrorKind, r.Error = "forbidden", "账号访问受限，请检查模型权限或账号状态"
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		r.ErrorKind, r.Error = "uncertain", "CPA 未确认验证成功，请检查模型名称和 CPA 日志"
	default:
		r.ErrorKind, r.Error = failureForStatus(resp.StatusCode)
	}
	return r
}
