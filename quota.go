package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const quotaScanInterval = 15 * time.Second
const accountLoadGrace = 90 * time.Second
const accountLoadRetry = 3 * time.Second
const quotaPollInterval = time.Minute
const quotaMaxAge = 2 * time.Minute
const quotaQueryTimeout = 20 * time.Second

type quotaRule struct {
	FiveHourMin float64 `yaml:"five_hour_min_remaining" json:"five_hour_min_remaining"`
	WeeklyMin   float64 `yaml:"weekly_min_remaining" json:"weekly_min_remaining"`
}

type quotaWindow struct {
	Remaining  float64   `json:"remaining"`
	ResetAt    time.Time `json:"reset_at"`
	ObservedAt time.Time `json:"observed_at"`
}

type quotaRecord struct {
	FiveHour   *quotaWindow `json:"five_hour,omitempty"`
	Weekly     *quotaWindow `json:"weekly,omitempty"`
	Paused     bool         `json:"paused"`
	Reason     string       `json:"reason,omitempty"`
	Error      string       `json:"error,omitempty"`
	ErrorKind  string       `json:"error_kind,omitempty"`
	StatusCode int          `json:"status_code,omitempty"`
	CheckedAt  time.Time    `json:"checked_at"`
	NextCheck  time.Time    `json:"next_check"`
}

type quotaAccountStatus struct {
	ID string `json:"id"`
	quotaRecord
	Rule     quotaRule `json:"rule"`
	Failures int       `json:"consecutive_failures,omitempty"`
}

type quotaStatus struct {
	Enabled  bool                 `json:"enabled"`
	Accounts []quotaAccountStatus `json:"accounts"`
	Error    string               `json:"error,omitempty"`
}

type quotaFetchError struct {
	Message    string
	Kind       string
	StatusCode int
	Hold       bool
	RetryAt    time.Time
	upstream   bool
	incident   *quotaIncident
}

func (e *quotaFetchError) Error() string { return e.Message }

// CPA 管理请求和管理请求转发的上游响应各有一个状态码，只有前者能暂停整条查询队列。
func quotaHTTPError(code int, headers http.Header, management bool) *quotaFetchError {
	e := &quotaFetchError{Kind: "quota_query", StatusCode: code, upstream: !management}
	source := "上游"
	if management {
		source = "CPA 管理接口"
	}
	switch {
	case management && (code == 401 || code == 403):
		e.Kind, e.Hold = "management_auth", true
		e.Message = fmt.Sprintf("CPA 管理认证失败（HTTP %d），后台查询已暂停；请检查管理密钥和访问权限并重新连接", code)
	case management && code == 404:
		e.Hold = true
		e.Message = "CPA 额度管理接口不存在（HTTP 404），后台查询已暂停；请检查地址和版本并重新连接"
	case code == 401:
		e.Kind = "authorization"
		e.Message = "账号额度查询认证失败（HTTP 401），请检查 CPA 凭据与令牌刷新"
	case code == 403:
		e.Kind = "authorization"
		e.Message = "上游拒绝额度查询（HTTP 403），请检查账号权限和访问限制"
	case code == 429:
		e.Message = source + "额度查询被限流（HTTP 429），等待退避后复查"
	case code == 408 || code == 504:
		e.Message = fmt.Sprintf("%s额度查询超时（HTTP %d），等待复查", source, code)
	default:
		e.Message = fmt.Sprintf("%s额度查询失败（HTTP %d），等待复查", source, code)
	}
	if code == 429 || code == 503 {
		now := time.Now()
		e.RetryAt = quotaRetryAt(headers, now)
		if code == 429 && e.RetryAt.IsZero() {
			e.RetryAt = now.Add(5 * time.Minute)
		}
	}
	return e
}

func quotaRetryAt(headers http.Header, now time.Time) time.Time {
	value := ""
	for key, values := range headers {
		if strings.EqualFold(key, "Retry-After") && len(values) > 0 {
			value = values[0]
			break
		}
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds > 0 && seconds < 365*24*3600 {
		return now.Add(time.Duration(seconds) * time.Second)
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at
	}
	return time.Time{}
}

func validateQuotaRules(rules map[string]quotaRule) error {
	if len(rules) > 200 {
		return fmt.Errorf("额度保护最多配置 200 个账号")
	}
	for id, rule := range rules {
		if id == "" || strings.TrimSpace(id) != id || len(id) > 512 || strings.ContainsAny(id, "\r\n\t") {
			return fmt.Errorf("额度保护必须使用有效的 CPA 凭证 ID")
		}
		for _, value := range []float64{rule.FiveHourMin, rule.WeeklyMin} {
			if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 99 {
				return fmt.Errorf("额度下限必须在 0 到 99%% 之间，0 表示不检查该窗口")
			}
		}
		if rule.FiveHourMin == 0 && rule.WeeklyMin == 0 {
			return fmt.Errorf("受保护账号至少需要设置一个非零额度下限")
		}
	}
	return nil
}

func quotaBlockReason(record quotaRecord, rule quotaRule, now time.Time) string {
	for _, item := range []struct {
		name    string
		minimum float64
		window  *quotaWindow
	}{
		{"5 小时", rule.FiveHourMin, record.FiveHour}, {"周", rule.WeeklyMin, record.Weekly},
	} {
		if item.minimum == 0 {
			continue
		}
		if item.window == nil {
			return "等待确认" + item.name + "额度；上游未提供该窗口时请关闭该窗口检查"
		}
		window := item.window
		if window.ObservedAt.IsZero() || now.Sub(window.ObservedAt) > quotaMaxAge || window.ObservedAt.After(now.Add(time.Minute)) {
			return item.name + "额度读数已过期，等待复查"
		}
		if !window.ResetAt.IsZero() && !window.ResetAt.After(now) {
			return item.name + "窗口已到重置时间，等待上游确认"
		}
		if window.Remaining <= item.minimum {
			return fmt.Sprintf("%s剩余 %.2f%%，已达到保留下限 %.2f%%", item.name, window.Remaining, item.minimum)
		}
		// 留出固定恢复缓冲，避免临界读数反复暂停和恢复。
		if record.Paused && window.Remaining < math.Min(100, item.minimum+2) {
			return item.name + "额度尚未超过恢复缓冲"
		}
	}
	return ""
}

func (w *warmer) quotaReasonLocked(id string, now time.Time) string {
	if !w.accepting || !w.cfg.QuotaGuardEnabled {
		return ""
	}
	rule, exists := w.cfg.QuotaGuardAccounts[id]
	if !exists {
		return ""
	}
	if w.quotaHold != nil {
		return w.quotaHold.Message
	}
	if w.stateLocked || w.stateError != "" {
		return "额度保护状态不可读写，等待恢复"
	}
	verified, attempted := w.quotaVerified[id]
	if failure := w.history.QuotaGuard[id].Error; attempted && failure != "" {
		return failure
	}
	if !verified {
		if !attempted && now.Before(w.startupUntil) {
			return "等待 CPA 加载账号并复查额度"
		}
		return "等待本次启动或配置更新后的额度复查"
	}
	return quotaBlockReason(w.history.QuotaGuard[id], rule, now)
}

func (w *warmer) quotaReason(id string, now time.Time) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.quotaReasonLocked(id, now)
}

func (w *warmer) quotaPreflight(id string, now time.Time) (string, *quotaFetchError) {
	w.mu.Lock()
	defer w.mu.Unlock()
	reason := w.quotaReasonLocked(id, now)
	if reason == "" {
		return "", nil
	}
	if w.quotaHold != nil {
		failure := *w.quotaHold
		failure.incident = w.history.QuotaIncidents[""]
		return reason, &failure
	}
	if w.stateLocked || w.stateError != "" {
		return reason, &quotaFetchError{Message: reason, Kind: "quota_query"}
	}
	if _, attempted := w.quotaVerified[id]; attempted && w.history.QuotaGuard[id].Error != "" {
		record := w.history.QuotaGuard[id]
		kind := record.ErrorKind
		if kind == "disabled" || kind == "api_key" {
			return reason, nil
		}
		if kind == "" {
			kind = "quota_query"
		}
		return reason, &quotaFetchError{Message: reason, Kind: kind, StatusCode: record.StatusCode, incident: w.history.QuotaIncidents[id]}
	}
	return reason, nil
}

func (w *warmer) quotaStatusLocked(now time.Time) quotaStatus {
	view := quotaStatus{Enabled: w.accepting && w.cfg.QuotaGuardEnabled, Accounts: []quotaAccountStatus{}}
	if w.quotaHold != nil {
		view.Error = w.quotaHold.Message
	}
	for id, rule := range w.cfg.QuotaGuardAccounts {
		record := w.history.QuotaGuard[id]
		if _, attempted := w.quotaVerified[id]; !attempted {
			record.Error, record.ErrorKind, record.StatusCode = "", "", 0
		}
		record.Reason = w.quotaReasonLocked(id, now)
		record.Paused = record.Reason != ""
		if w.quotaHold != nil {
			record.Error, record.ErrorKind, record.StatusCode = w.quotaHold.Message, w.quotaHold.Kind, w.quotaHold.StatusCode
		}
		row := quotaAccountStatus{ID: id, quotaRecord: record, Rule: rule}
		if issue := w.history.QuotaIncidents[id]; issue != nil && w.quotaHold == nil && record.Error != "" {
			row.Failures = issue.Failures
		}
		view.Accounts = append(view.Accounts, row)
	}
	sort.Slice(view.Accounts, func(i, j int) bool { return view.Accounts[i].ID < view.Accounts[j].ID })
	return view
}

func (w *warmer) allowWarmup(id string) string {
	// 使用宿主内部 caller_scope 识别本次预热，不信任客户端可伪造的请求头。
	scope := pluginID + ":" + rand.Text()
	w.mu.Lock()
	w.warmupScopes[scope] = id
	w.mu.Unlock()
	return scope
}

func (w *warmer) finishWarmup(scope string) {
	w.mu.Lock()
	delete(w.warmupScopes, scope)
	w.mu.Unlock()
}

func (w *warmer) quotaPick(raw []byte) (any, error) {
	var req struct {
		Candidates []struct{ ID, Provider string }
		Options    struct{ Metadata map[string]any }
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, fmt.Errorf("额度保护调度请求格式无效")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	scope, _ := req.Options.Metadata["caller_scope"].(string)
	bypassID := w.warmupScopes[scope]
	excluded := []string{}
	for _, candidate := range req.Candidates {
		if candidate.Provider == "codex" && (bypassID == "" || candidate.ID != bypassID) && w.quotaReasonLocked(candidate.ID, time.Now()) != "" {
			excluded = append(excluded, candidate.ID)
		}
	}
	return map[string]any{"handled": false, "exclude_candidates": excluded}, nil
}

func mergeQuotaWindow(previous, next *quotaWindow) *quotaWindow {
	if next == nil {
		return previous
	}
	if previous == nil {
		return next
	}
	if next.ObservedAt.Before(previous.ObservedAt) {
		return previous
	}
	if !previous.ResetAt.IsZero() && !next.ResetAt.IsZero() && next.ResetAt.Before(previous.ResetAt.Add(-90*time.Second)) {
		return previous
	}
	sameWindow := !previous.ResetAt.IsZero() && !next.ResetAt.IsZero() && math.Abs(next.ResetAt.Sub(previous.ResetAt).Seconds()) <= 90
	if sameWindow && next.Remaining > previous.Remaining {
		copy := *next
		copy.Remaining = previous.Remaining
		return &copy
	}
	return next
}

func (w *warmer) storeQuota(id string, five, weekly *quotaWindow, checked time.Time, failure string, verified bool) {
	var fetchError *quotaFetchError
	if failure != "" {
		fetchError = &quotaFetchError{Message: failure, Kind: "quota_query"}
	}
	w.mu.Lock()
	entry, storageError := w.storeQuotaLocked(id, five, weekly, checked, fetchError, verified)
	w.mu.Unlock()
	if entry != nil {
		w.emitLog(*entry, storageError)
	}
}

func (w *warmer) storeQuotaLocked(id string, five, weekly *quotaWindow, checked time.Time, failure *quotaFetchError, verified bool) (*logEntry, string) {
	if _, exists := w.cfg.QuotaGuardAccounts[id]; !exists || !w.accepting || !w.cfg.QuotaGuardEnabled {
		return nil, ""
	}
	if w.history.QuotaGuard == nil {
		w.history.QuotaGuard = map[string]quotaRecord{}
	}
	record := w.history.QuotaGuard[id]
	previousReason, previousError := record.Reason, record.Error
	record.FiveHour, record.Weekly = mergeQuotaWindow(record.FiveHour, five), mergeQuotaWindow(record.Weekly, weekly)
	if !checked.IsZero() {
		w.quotaVerified[id] = verified
		record.CheckedAt, record.NextCheck, record.Error = checked, checked.Add(quotaPollInterval), ""
		record.ErrorKind, record.StatusCode = "", 0
		if failure != nil {
			record.Error, record.ErrorKind, record.StatusCode = failure.Message, failure.Kind, failure.StatusCode
		}
		for _, window := range []*quotaWindow{record.FiveHour, record.Weekly} {
			if window != nil && window.ResetAt.After(checked) && window.ResetAt.Before(record.NextCheck) {
				record.NextCheck = window.ResetAt.Add(2 * time.Second)
			}
		}
		if failure != nil && failure.RetryAt.After(record.NextCheck) {
			record.NextCheck = failure.RetryAt
		}
	}
	record.Reason = quotaBlockReason(record, w.cfg.QuotaGuardAccounts[id], time.Now())
	if record.Error != "" {
		record.Reason = record.Error
	}
	record.Paused = record.Reason != ""
	failures := 0
	if !checked.IsZero() && (verified || failure != nil) {
		failures = w.recordQuotaCheckLocked(id, failure, record.Reason)
	}
	// 临时错误保持阻断，在接下来两次轮询中尽早复查；不缩短限流退避。
	retrying := failure != nil && failure.Kind == "quota_query" && !failure.Hold && failures > 0 && failures < quotaFailureThreshold
	if retrying && failure.RetryAt.IsZero() && (failure.StatusCode == 0 || failure.StatusCode == 408 || failure.StatusCode >= 500) {
		record.NextCheck = checked.Add(time.Duration(failures) * quotaScanInterval)
	}
	w.history.QuotaGuard[id] = record
	var entry *logEntry
	storageError := ""
	if previousReason != record.Reason || (failures == quotaFailureThreshold && record.ErrorKind == "quota_query") {
		level, event, message := "info", "quota_guard.recovered", "额度复查通过，账号已解除保护"
		if record.Paused {
			event, message = "quota_guard.paused", record.Reason
			if previousError != "" && verified && record.Error == "" {
				message = "额度查询已恢复，仍受保护：" + record.Reason
			}
		}
		if retrying {
			event = "quota_guard.retrying"
		} else if record.Error != "" && record.ErrorKind != "disabled" && record.ErrorKind != "api_key" {
			level, event = "warn", "quota_guard.query_failed"
		}
		item := logEntry{Time: time.Now().UTC(), Level: level, Event: event, Message: message, Fields: map[string]any{"auth_id": id, "error_kind": record.ErrorKind, "status_code": record.StatusCode}}
		if failures != 0 {
			item.Fields["consecutive_failures"] = failures
		}
		storageError, entry = w.logLocked(item), &item
	} else {
		w.persistLocked()
	}
	return entry, storageError
}

func parseQuotaWindow(raw json.RawMessage, observed time.Time) (*quotaWindow, int, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, 0, nil
	}
	var value struct {
		Used       *float64 `json:"used_percent"`
		Seconds    int      `json:"limit_window_seconds"`
		ResetAt    int64    `json:"reset_at"`
		ResetAfter *float64 `json:"reset_after_seconds"`
	}
	if json.Unmarshal(raw, &value) != nil || value.Used == nil || math.IsNaN(*value.Used) || math.IsInf(*value.Used, 0) || *value.Used < 0 || *value.Used > 100 {
		return nil, 0, fmt.Errorf("上游额度窗口格式无效")
	}
	window := &quotaWindow{Remaining: 100 - *value.Used, ObservedAt: observed}
	if value.ResetAt > 0 {
		window.ResetAt = time.Unix(value.ResetAt, 0).UTC()
	} else if value.ResetAfter != nil && *value.ResetAfter > 0 && *value.ResetAfter <= 8*24*3600 {
		window.ResetAt = observed.Add(time.Duration(*value.ResetAfter * float64(time.Second)))
	}
	return window, value.Seconds, nil
}

func parseCodexQuota(raw []byte, observed time.Time) (five, weekly *quotaWindow, err error) {
	var data struct {
		RateLimit struct {
			Primary   json.RawMessage `json:"primary_window"`
			Secondary json.RawMessage `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if json.Unmarshal(raw, &data) != nil {
		return nil, nil, fmt.Errorf("上游额度响应格式无效")
	}
	for _, rawWindow := range []json.RawMessage{data.RateLimit.Primary, data.RateLimit.Secondary} {
		window, seconds, parseErr := parseQuotaWindow(rawWindow, observed)
		if parseErr != nil {
			return nil, nil, parseErr
		}
		switch seconds {
		case 18000:
			five = window
		case 604800:
			weekly = window
		}
	}
	if five == nil && weekly == nil {
		return nil, nil, fmt.Errorf("上游未返回可识别的 5 小时或周额度窗口")
	}
	return five, weekly, nil
}

func codexAccountID(raw []byte) string {
	var data struct {
		AccountID string `json:"account_id"`
		IDToken   string `json:"id_token"`
	}
	if len(raw) > 2<<20 || json.Unmarshal(raw, &data) != nil {
		return ""
	}
	if data.AccountID != "" {
		return data.AccountID
	}
	parts := strings.Split(data.IDToken, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		Auth struct {
			AccountID string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	return claims.Auth.AccountID
}

func (w *warmer) fetchQuota(ctx context.Context, connection managementConnection, auth authEntry, observed time.Time) (*quotaWindow, *quotaWindow, error) {
	if auth.AuthIndex == "" {
		return nil, nil, fmt.Errorf("该账号缺少 auth_index")
	}
	var stored struct {
		JSON json.RawMessage `json:"json"`
	}
	if w.host("host.auth.get", map[string]string{"auth_index": auth.AuthIndex}, &stored) != nil {
		return nil, nil, fmt.Errorf("无法读取 CPA 账号信息")
	}
	accountID := codexAccountID(stored.JSON)
	if accountID == "" {
		return nil, nil, fmt.Errorf("CPA 账号缺少可确认的 ChatGPT account_id")
	}
	body, _ := json.Marshal(map[string]any{"auth_index": auth.AuthIndex, "method": "GET", "url": "https://chatgpt.com/backend-api/wham/usage", "header": map[string]string{"Authorization": "Bearer $TOKEN$", "Chatgpt-Account-Id": accountID, "User-Agent": "codex_cli_rs/0.101.0", "Accept": "application/json"}})
	ctx, cancel := context.WithTimeout(ctx, quotaQueryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, connection.URL+"/v8/management/requests/api-call", bytes.NewReader(body))
	if err != nil {
		return nil, nil, fmt.Errorf("CPA 后台管理地址无效")
	}
	req.Header.Set("Authorization", "Bearer "+connection.Key)
	req.Header.Set("Content-Type", "application/json")
	response, err := tokenRefreshClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, fmt.Errorf("CPA 额度查询超时，等待复查")
		}
		return nil, nil, fmt.Errorf("CPA 额度查询未确认，等待复查")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return nil, nil, quotaHTTPError(response.StatusCode, response.Header, true)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 2<<20+1))
	if err != nil || len(raw) > 2<<20 {
		return nil, nil, fmt.Errorf("CPA 额度响应无法读取")
	}
	var result struct {
		StatusCode int         `json:"status_code"`
		Body       string      `json:"body"`
		Header     http.Header `json:"header"`
	}
	if json.Unmarshal(raw, &result) != nil || result.StatusCode < 100 || result.StatusCode > 599 {
		return nil, nil, fmt.Errorf("CPA 额度响应格式无效")
	}
	if result.StatusCode < 200 || result.StatusCode >= 300 {
		return nil, nil, quotaHTTPError(result.StatusCode, result.Header, false)
	}
	return parseCodexQuota([]byte(result.Body), observed)
}

func (w *warmer) quotaLoop(ctx context.Context, cfg config, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(quotaScanInterval)
	defer ticker.Stop()
	for {
		var retry <-chan time.Time
		if w.quotaCycle(ctx, cfg, time.Now()) {
			retry = time.After(accountLoadRetry)
		}
		select {
		case <-ctx.Done():
			return
		case <-retry:
		case <-ticker.C:
		case <-w.quotaWake:
		}
	}
}

// 仅在启动阶段尚有账号未出现时请求快速复查。已加载账号仍按各自的 NextCheck 执行。
func (w *warmer) quotaCycle(ctx context.Context, cfg config, now time.Time) bool {
	if ctx.Err() != nil || !cfg.Enabled || !cfg.QuotaGuardEnabled || len(cfg.QuotaGuardAccounts) == 0 {
		return false
	}
	w.mu.Lock()
	if w.quotaHold != nil {
		w.mu.Unlock()
		return false
	}
	ctx, cancel := context.WithCancel(ctx)
	generation := w.connectionVersion
	w.quotaCycleCancel = cancel
	w.mu.Unlock()
	defer cancel()

	connection, connectionErr := readConnection(cfg.StateFile)
	var listed struct {
		Files []authEntry `json:"files"`
	}
	listErr := w.host("host.auth.list", struct{}{}, &listed)
	byID := map[string]authEntry{}
	for _, auth := range listed.Files {
		if strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
			byID[auth.ID] = auth
		}
	}
	ids := make([]string, 0, len(cfg.QuotaGuardAccounts))
	waiting := false
	w.mu.Lock()
	verifyConnection := true
	for _, verified := range w.quotaVerified {
		if verified {
			verifyConnection = false
			break
		}
	}
	for id := range cfg.QuotaGuardAccounts {
		next := w.history.QuotaGuard[id].NextCheck
		_, attempted := w.quotaVerified[id]
		if _, exists := byID[id]; !exists && !attempted && listErr == nil && connectionErr == nil && now.Before(w.startupUntil) {
			// 未核实的账号保持阻断，不写失败记录，也不清除已有告警。
			waiting = true
			continue
		}
		if !attempted || !next.After(now) {
			ids = append(ids, id)
		}
	}
	w.mu.Unlock()
	sort.Strings(ids)
	check := func(id string) {
		if ctx.Err() != nil {
			return
		}
		auth, exists := byID[id]
		var five, weekly *quotaWindow
		var err error
		switch {
		case listErr == nil && auth.isAPIKey():
			err = &quotaFetchError{Kind: "api_key", Message: "API Key 不支持 OAuth 额度查询，已保持保护，可取消该条规则"}
		case connectionErr != nil:
			err = connectionErr
		case listErr != nil:
			err = fmt.Errorf("读取 CPA 账号列表失败")
		case !exists:
			err = fmt.Errorf("CPA 中暂未发现该 Codex 账号")
		case auth.Disabled:
			err = &quotaFetchError{Kind: "disabled", Message: "账号已在 CPA 停用，额度保护不会启用它"}
		default:
			five, weekly, err = w.fetchQuota(ctx, connection, auth, time.Now())
		}
		var failure *quotaFetchError
		if err != nil {
			if !errors.As(err, &failure) {
				failure = &quotaFetchError{Message: err.Error(), Kind: "quota_query"}
			} else if failure.Kind == "" {
				failure.Kind = "quota_query"
			}
		}
		w.mu.Lock()
		if ctx.Err() != nil || generation != w.connectionVersion || w.quotaHold != nil {
			w.mu.Unlock()
			return
		}
		if failure != nil && failure.Hold {
			w.quotaHold = failure
		}
		entry, storageError := w.storeQuotaLocked(id, five, weekly, time.Now(), failure, err == nil)
		w.mu.Unlock()
		if failure != nil && failure.Hold {
			cancel()
		}
		if entry != nil {
			w.emitLog(*entry, storageError)
		}
	}
	if len(ids) == 0 {
		return waiting
	}
	// 首次查询或重连后先确认管理认证，避免错误密钥并发耗尽失败次数。
	if verifyConnection {
		// 首个规则可能已停用或已删除，不能用纯本地检查代替管理接口验证。
		for i, id := range ids {
			if auth := byID[id]; !auth.Disabled && !auth.isAPIKey() && auth.AuthIndex != "" {
				ids[0], ids[i] = ids[i], ids[0]
				break
			}
		}
		check(ids[0])
		ids = ids[1:]
		if len(ids) == 0 || ctx.Err() != nil {
			return waiting
		}
	}
	// 剩余账号最多分三批；连同首次查询，20 秒超时下仍留有读数有效期余量。
	jobs := make(chan string)
	var workers sync.WaitGroup
	for range min(len(ids), (len(cfg.QuotaGuardAccounts)+2)/3) {
		workers.Go(func() {
			for id := range jobs {
				check(id)
			}
		})
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		select {
		case jobs <- id:
		case <-ctx.Done():
		}
	}
	close(jobs)
	workers.Wait()
	return waiting
}

func (w *warmer) observeQuotaUsage(raw []byte) error {
	var usage struct {
		Provider, AuthID string
		RequestedAt      time.Time
		ResponseHeaders  http.Header
	}
	if json.Unmarshal(raw, &usage) != nil {
		return fmt.Errorf("额度用量记录格式无效")
	}
	if usage.Provider != "codex" || usage.AuthID == "" || usage.RequestedAt.IsZero() {
		return nil
	}
	headers := http.Header{}
	for key, values := range usage.ResponseHeaders {
		for _, value := range values {
			headers.Add(key, value)
		}
	}
	var five, weekly *quotaWindow
	for _, name := range []string{"primary", "secondary"} {
		prefix := "X-Codex-" + name
		used, err := strconv.ParseFloat(headers.Get(prefix+"-Used-Percent"), 64)
		if err != nil || math.IsNaN(used) || math.IsInf(used, 0) || used < 0 || used > 100 {
			continue
		}
		minutes, _ := strconv.Atoi(headers.Get(prefix + "-Window-Minutes"))
		reset, err := strconv.ParseInt(headers.Get(prefix+"-Reset-At"), 10, 64)
		if err != nil || reset <= 0 {
			after, afterErr := strconv.ParseFloat(headers.Get(prefix+"-Reset-After-Seconds"), 64)
			if afterErr != nil || math.IsNaN(after) || math.IsInf(after, 0) || after <= 0 || after > 8*24*3600 {
				continue
			}
			reset = usage.RequestedAt.Add(time.Duration(after * float64(time.Second))).Unix()
		}
		window := &quotaWindow{Remaining: 100 - used, ResetAt: time.Unix(reset, 0).UTC(), ObservedAt: usage.RequestedAt}
		switch minutes {
		case 300:
			five = window
		case 10080:
			weekly = window
		}
	}
	if five != nil || weekly != nil {
		w.storeQuota(usage.AuthID, five, weekly, time.Time{}, "", false)
	}
	return nil
}
