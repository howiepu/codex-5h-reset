package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

//go:embed web/index.html
var page []byte

var instance = newWarmer(callHost)

const managementBase = "/v0/management/plugins/" + pluginID
const resourcePath = "/v0/resource/plugins/" + pluginID + "/status"

type envelope struct {
	OK     bool       `json:"ok"`
	Result any        `json:"result,omitempty"`
	Error  *hostError `json:"error,omitempty"`
}

type hostError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

func (e *hostError) Error() string { return e.Code }

type managementRequest struct {
	Method, Path string
	Headers      http.Header
	Body         []byte
	Query        url.Values
}
type managementResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

func dispatch(w *warmer, method string, raw []byte) (any, error) {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		var req struct {
			ConfigYAML []byte `json:"config_yaml"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, errors.New("插件配置请求格式错误")
		}
		cfg, err := parseConfig(req.ConfigYAML)
		if err != nil {
			return nil, err
		}
		w.Configure(cfg)
		return registration(cfg), nil
	case "scheduler.pick":
		return w.quotaPick(raw)
	case "usage.handle":
		return struct{}{}, w.observeQuotaUsage(raw)
	case "plugin.quiesce", "plugin.shutdown":
		w.Stop()
		return struct{}{}, nil
	case "management.register":
		return map[string]any{
			"routes": []map[string]string{
				{"Method": "GET", "Path": "/plugins/" + pluginID + "/status"},
				{"Method": "POST", "Path": "/plugins/" + pluginID + "/run"},
				{"Method": "GET", "Path": "/plugins/" + pluginID + "/logs"},
				{"Method": "GET", "Path": "/plugins/" + pluginID + "/accounts"},
				{"Method": "GET", "Path": "/plugins/" + pluginID + "/token-refresh"},
				{"Method": "POST", "Path": "/plugins/" + pluginID + "/connection"},
				{"Method": "POST", "Path": "/plugins/" + pluginID + "/stop"},
				{"Method": "POST", "Path": "/plugins/" + pluginID + "/test-notification"},
				{"Method": "POST", "Path": "/plugins/" + pluginID + "/test-model"},
			},
			"resources": []map[string]string{{"Path": "/status", "Menu": pluginName, "Description": "Codex 每日预热设置与运行记录"}},
		}, nil
	case "management.handle":
		var req managementRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, errors.New("管理请求格式错误")
		}
		return w.handleManagement(req), nil
	default:
		return nil, errors.New("不支持的插件方法")
	}
}

func registration(cfg config) any {
	return map[string]any{
		"schema_version": 1,
		"metadata": map[string]any{
			"Name": pluginName, "Version": version, "Author": "howiepu", "GitHubRepository": repository,
			"ConfigFields": []map[string]string{
				// 显示名由管理页直接读写，单独改名不应重启定时任务和额度复查。
				{"Name": "account_names", "Type": "object", "Description": "仅在本插件管理页显示的自定义名称，按完整 CPA 凭证 ID 保存"},
				{"Name": "model", "Type": "string", "Description": "预热使用的 Codex 模型"},
				{"Name": "prompt", "Type": "string", "Description": "发送给每个账号的消息"},
				{"Name": "random_arithmetic", "Type": "boolean", "Description": "每次账号请求发送随机算术题，启用后忽略 prompt，默认关闭"},
				{"Name": "warmup_quota_check", "Type": "boolean", "Description": "预热前检查额度，默认开启；关闭只允许预热跳过额度保护"},
				{"Name": "quota_guard_enabled", "Type": "boolean", "Description": "开启指定 Codex 账号的额度保护，需要 CPA v8.1.4 或更新版本"},
				{"Name": "quota_guard_accounts", "Type": "object", "Description": "按凭证 ID 设置 five_hour_min_remaining、weekly_min_remaining；百分比 0 关闭对应窗口检查"},
				{"Name": "timezone", "Type": "string", "Description": "每日定时使用的 IANA 时区"},
				{"Name": "schedules", "Type": "array", "Description": "每日计划：id、at（HH:MM）、enabled"},
				{"Name": "max_log_entries", "Type": "integer", "Description": "保留的日志数，1–2000"},
				{"Name": "state_file", "Type": "string", "Description": "运行历史 JSON 路径，应位于持久化卷内"},
				{"Name": "history_retention_days", "Type": "integer", "Description": "日志归档保留天数，1–365，默认 30"},
				{"Name": "token_refresh_enabled", "Type": "boolean", "Description": "开启 Codex 令牌提前刷新，后台按账号串行调用 CPA 刷新接口，默认关闭"},
				{"Name": "token_refresh_before_hours", "Type": "number", "Description": "距离外层令牌到期的提前小时数，默认 120（5 天）"},
				{"Name": "notify_webhook_url", "Type": "string", "Description": "可选：预热失败、后台额度异常和恢复通知的 Webhook 地址"},
				{"Name": "notify_webhook_method", "Type": "string", "Description": "Webhook 请求方法，默认 POST"},
				{"Name": "notify_webhook_format", "Type": "string", "Description": "Webhook Body 格式：json、form 或 text，默认 json"},
				{"Name": "notify_webhook_headers", "Type": "object", "Description": "Webhook 自定义请求头，可填写 Authorization，仅保存于 CPA 配置"},
				{"Name": "notify_webhook_body", "Type": "string", "Description": "Webhook 请求体模板，支持 {{notification}} 等变量，留空使用默认摘要"},
				{"Name": "notify_bark_url", "Type": "string", "Description": "可选：Bark 推送地址，含设备 key"},
			},
		},
		"capabilities": map[string]bool{"management_api": true, "scheduler": cfg.Enabled && cfg.QuotaGuardEnabled, "scheduler_across_priorities": true, "usage_plugin": cfg.Enabled && cfg.QuotaGuardEnabled},
	}
}

func (w *warmer) handleManagement(req managementRequest) managementResponse {
	if req.Path == resourcePath && req.Method == http.MethodGet {
		return managementResponse{StatusCode: http.StatusOK, Headers: http.Header{"Content-Type": {"text/html; charset=utf-8"}, "Cache-Control": {"no-store"}, "X-Content-Type-Options": {"nosniff"}}, Body: page}
	}
	switch req.Method + " " + req.Path {
	case "GET " + managementBase + "/status":
		return jsonResponse(http.StatusOK, w.Status())
	case "GET " + managementBase + "/logs":
		logs, err := w.Logs(req.Query.Get("day"))
		if err != nil {
			return jsonResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return jsonResponse(http.StatusOK, map[string]any{"logs": logs})
	case "GET " + managementBase + "/accounts":
		accounts, err := w.Accounts()
		if err != nil {
			return jsonResponse(http.StatusBadGateway, map[string]string{"error": err.Error()})
		}
		return jsonResponse(http.StatusOK, map[string]any{"accounts": accounts})
	case "GET " + managementBase + "/token-refresh":
		return jsonResponse(http.StatusOK, w.TokenRefreshStatus())
	case "POST " + managementBase + "/connection":
		if err := w.cacheConnection(req); err != nil {
			return jsonResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return jsonResponse(http.StatusOK, connectionState{Cached: true})
	case "POST " + managementBase + "/test-model":
		return w.testModel(req.Body)
	case "POST " + managementBase + "/test-notification":
		var cfg config
		trimmed := bytes.TrimSpace(req.Body)
		decoder := json.NewDecoder(bytes.NewReader(trimmed))
		decoder.DisallowUnknownFields()
		if !json.Valid(trimmed) || trimmed[0] != '{' || decoder.Decode(&cfg) != nil {
			return jsonResponse(http.StatusBadRequest, map[string]string{"error": "测试通知请求格式错误"})
		}
		if err := validateNotificationConfig(&cfg); err != nil {
			return jsonResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		if cfg.NotifyWebhookURL == "" && cfg.NotifyBarkURL == "" {
			return jsonResponse(http.StatusBadRequest, map[string]string{"error": "请先填写 Webhook 或 Bark 地址"})
		}
		payload, _ := json.Marshal(map[string]string{"title": pluginName + " 测试通知", "body": "通知通道测试，请忽略此消息。", "group": pluginID, "source": "test"})
		return jsonResponse(http.StatusOK, map[string]any{"results": sendNotifications(cfg, payload)})
	case "POST " + managementBase + "/stop":
		var body struct {
			RunID string `json:"run_id"`
		}
		if json.Unmarshal(req.Body, &body) != nil || body.RunID == "" {
			return jsonResponse(http.StatusBadRequest, map[string]string{"error": "停止请求需要 run_id"})
		}
		if !w.StopRun(body.RunID) {
			return jsonResponse(http.StatusConflict, map[string]string{"error": "该轮已结束，请刷新状态"})
		}
		return jsonResponse(http.StatusOK, map[string]any{"status": w.Status()})
	case "POST " + managementBase + "/run":
		var body runRequest
		if len(req.Body) > 0 {
			trimmed := bytes.TrimSpace(req.Body)
			decoder := json.NewDecoder(bytes.NewReader(trimmed))
			decoder.DisallowUnknownFields()
			if !json.Valid(trimmed) || trimmed[0] != '{' || decoder.Decode(&body) != nil {
				return jsonResponse(http.StatusBadRequest, map[string]string{"error": "运行请求格式错误或包含未知字段"})
			}
		}
		job, duplicate, err := w.startRun("manual", body)
		if err != nil {
			code := http.StatusBadGateway
			if errors.Is(err, errInvalidRun) {
				code = http.StatusBadRequest
			}
			if errors.Is(err, errBusy) || errors.Is(err, errDisabled) {
				code = http.StatusConflict
			}
			return jsonResponse(code, map[string]string{"error": err.Error()})
		}
		if !body.Async {
			<-job.done
		}
		w.mu.Lock()
		progress, results := job.progress, append([]result{}, job.results...)
		w.mu.Unlock()
		code := http.StatusOK
		if progress.FinishedAt == nil {
			code = http.StatusAccepted
		} else if progress.Error != "" {
			code = http.StatusBadGateway
			if progress.Error == errInvalidRun.Error() {
				code = http.StatusBadRequest
			}
		}
		return jsonResponse(code, map[string]any{"results": results, "progress": progress, "duplicate": duplicate, "status": w.Status(), "error": progress.Error})
	default:
		return jsonResponse(http.StatusNotFound, map[string]string{"error": "未找到接口或请求方法不受支持"})
	}
}

func jsonResponse(code int, value any) managementResponse {
	body, err := json.Marshal(value)
	if err != nil {
		code, body = http.StatusInternalServerError, []byte(fmt.Sprintf(`{"error":%q}`, "响应编码失败"))
	}
	return managementResponse{StatusCode: code, Headers: http.Header{"Content-Type": {"application/json; charset=utf-8"}, "Cache-Control": {"no-store"}}, Body: body}
}
