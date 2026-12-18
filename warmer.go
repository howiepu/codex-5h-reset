package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	errBusy     = errors.New("预热正在运行，请稍后重试")
	errDisabled = errors.New("插件已停用")
)

type hostFunc func(method string, request, response any) error

type authEntry struct {
	ID          string   `json:"id"`
	Provider    string   `json:"provider"`
	AccountType string   `json:"account_type,omitempty"`
	AuthKind    string   `json:"auth_kind,omitempty"`
	Label       string   `json:"label"`
	Disabled    bool     `json:"disabled"`
	Unavailable bool     `json:"unavailable"`
	Status      string   `json:"status"`
	Models      []string `json:"models"`
	AuthIndex   string   `json:"auth_index,omitempty"`
	Name        string   `json:"name,omitempty"`
	RuntimeOnly bool     `json:"runtime_only,omitempty"`
}

// 优先使用宿主判定的 account_type（含 SIWC）。旧宿主未声明类型时沿用原行为。
func (a authEntry) isAPIKey() bool {
	kind := strings.TrimSpace(a.AccountType)
	if kind == "" {
		kind = strings.TrimSpace(a.AuthKind)
	}
	switch strings.ToLower(kind) {
	case "api_key", "apikey", "api-key":
		return true
	}
	return false
}

type modelRequest struct {
	EntryProtocol  string      `json:"entry_protocol"`
	ExitProtocol   string      `json:"exit_protocol"`
	Model          string      `json:"model"`
	Stream         bool        `json:"stream"`
	Body           []byte      `json:"body"`
	Headers        http.Header `json:"headers"`
	ForcedProvider string      `json:"forced_provider"`
	AuthID         string      `json:"auth_id"`
	CallerScope    string      `json:"caller_scope,omitempty"`
}

type modelResponse struct {
	StatusCode int `json:"status_code"`
}

type result struct {
	AuthID     string     `json:"auth_id"`
	Label      string     `json:"label,omitempty"`
	Model      string     `json:"model"`
	StatusCode int        `json:"status_code,omitempty"`
	Success    bool       `json:"success"`
	Error      string     `json:"error,omitempty"`
	Status     string     `json:"status,omitempty"`
	ErrorKind  string     `json:"error_kind,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	DurationMS int64      `json:"duration_ms,omitempty"`
	// 只有预热前的额度错误关联后台事件，模型自身的 401 仍须独立报告。
	incident *quotaIncident
}

type logEntry struct {
	Time    time.Time      `json:"time"`
	Level   string         `json:"level"`
	Event   string         `json:"event"`
	Message string         `json:"message"`
	Fields  map[string]any `json:"fields,omitempty"`
}

type status struct {
	Plugin        string          `json:"plugin"`
	Version       string          `json:"version"`
	Running       bool            `json:"running"`
	Configuration config          `json:"configuration"`
	Schedules     []plannedRun    `json:"schedules"`
	History       history         `json:"history"`
	StateError    string          `json:"state_error,omitempty"`
	ArchiveError  string          `json:"archive_error,omitempty"`
	Connection    connectionState `json:"connection"`
	QuotaGuard    quotaStatus     `json:"quota_guard"`
}

type warmer struct {
	lifecycle         sync.Mutex
	mu                sync.Mutex
	host              hostFunc
	cfg               config
	initialized       bool
	startupUntil      time.Time
	accepting         bool
	running           bool
	stop              chan struct{}
	done              chan struct{}
	runs              sync.WaitGroup
	history           history
	stateError        string
	stateLocked       bool
	active            *runJob
	receipts          []*runJob
	archiveError      string
	archiveDay        string
	refreshCancel     context.CancelFunc
	refreshDone       chan struct{}
	refreshActive     string
	refreshWake       chan struct{}
	quotaCancel       context.CancelFunc
	quotaDone         chan struct{}
	quotaWake         chan struct{}
	quotaHold         *quotaFetchError
	quotaNotifyTimer  *time.Timer
	quotaCycleCancel  context.CancelFunc
	connectionVersion uint64
	quotaVerified     map[string]bool
	warmupScopes      map[string]string
	modelTests        map[string]bool
}

func newWarmer(host hostFunc) *warmer {
	return &warmer{host: host, cfg: defaultConfig(), history: history{SchemaVersion: 1}, refreshWake: make(chan struct{}, 1), quotaWake: make(chan struct{}, 1), quotaVerified: map[string]bool{}, warmupScopes: map[string]string{}}
}

func (w *warmer) Configure(cfg config) {
	w.lifecycle.Lock()
	defer w.lifecycle.Unlock()
	w.mu.Lock()
	unchanged := w.initialized && reflect.DeepEqual(w.cfg, cfg) && w.accepting == cfg.Enabled && !w.stateLocked
	w.mu.Unlock()
	if unchanged {
		return
	}
	w.stopLocked()
	w.mu.Lock()
	if !w.initialized || w.cfg.StateFile != cfg.StateFile || w.stateLocked {
		loaded, err := loadHistory(cfg.StateFile)
		w.history, w.stateError, w.stateLocked = loaded, "", err != nil
		if err != nil {
			w.stateError = "历史文件读取失败，已保留原件；请检查 state_file"
		}
	}
	if w.initialized && !w.cfg.TokenRefreshEnabled && cfg.TokenRefreshEnabled && w.history.TokenRefresh != nil {
		w.history.TokenRefresh.Hold = ""
	}
	if !w.initialized {
		w.startupUntil = time.Now().Add(accountLoadGrace)
	}
	w.cfg, w.initialized, w.accepting = cfg, true, cfg.Enabled
	w.quotaVerified = map[string]bool{}
	w.quotaHold = nil
	for id, incident := range w.history.QuotaIncidents {
		_, monitored := cfg.QuotaGuardAccounts[id]
		if incident == nil || !cfg.QuotaGuardEnabled || (id != "" && !monitored) {
			delete(w.history.QuotaIncidents, id)
			continue
		}
		// 重新加载后先核实，不能将旧连接的待发内容发往新渠道。
		incident.pending = ""
	}
	w.archiveDay = ""
	w.trimLogsLocked()
	if cfg.Enabled {
		w.stop, w.done = make(chan struct{}), make(chan struct{})
	}
	stop, done := w.stop, w.done
	var refreshCtx context.Context
	if cfg.Enabled {
		refreshCtx, w.refreshCancel = context.WithCancel(context.Background())
		w.refreshDone = make(chan struct{})
	}
	refreshDone := w.refreshDone
	var quotaCtx context.Context
	if cfg.Enabled && cfg.QuotaGuardEnabled {
		quotaCtx, w.quotaCancel = context.WithCancel(context.Background())
		w.quotaDone = make(chan struct{})
	}
	quotaDone := w.quotaDone
	w.mu.Unlock()
	w.log("info", "configuration.updated", "插件配置已加载", nil)
	if cfg.Enabled {
		go w.scheduleLoop(cfg, stop, done)
	}
	if refreshCtx != nil {
		go w.tokenRefreshLoop(refreshCtx, cfg, refreshDone)
	}
	if quotaCtx != nil {
		go w.quotaLoop(quotaCtx, cfg, quotaDone)
	}
}

func (w *warmer) Stop() {
	w.lifecycle.Lock()
	defer w.lifecycle.Unlock()
	w.stopLocked()
}

func (w *warmer) stopLocked() {
	w.mu.Lock()
	w.accepting = false
	if w.quotaNotifyTimer != nil && w.quotaNotifyTimer.Stop() {
		w.quotaNotifyTimer = nil
		w.runs.Done()
	}
	if w.active != nil {
		w.active.progress.StopRequested = true
	}
	stop, done := w.stop, w.done
	cancelRefresh, refreshDone := w.refreshCancel, w.refreshDone
	cancelQuota, quotaDone := w.quotaCancel, w.quotaDone
	w.quotaCancel, w.quotaDone = nil, nil
	w.refreshCancel, w.refreshDone = nil, nil
	w.stop, w.done = nil, nil
	w.mu.Unlock()
	if cancelRefresh != nil {
		cancelRefresh()
	}
	if cancelQuota != nil {
		cancelQuota()
	}
	if stop != nil {
		close(stop)
	}
	if done != nil {
		<-done
	}
	if refreshDone != nil {
		<-refreshDone
	}
	if quotaDone != nil {
		<-quotaDone
	}
	w.runs.Wait()
}

func (w *warmer) scheduleLoop(cfg config, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	for {
		runs := nextRuns(cfg, time.Now())
		if len(runs) == 0 {
			return
		}
		next := runs[0]
		w.log("info", "schedule.planned", "已安排下一次预热", map[string]any{"schedule_id": next.ID, "scheduled_at": next.Time.Format(time.RFC3339)})
		timer := time.NewTimer(time.Until(next.Time))
		select {
		case <-stop:
			timer.Stop()
			return
		case <-timer.C:
			w.log("info", "schedule.triggered", "定时预热已触发", map[string]any{"schedule_id": next.ID})
			if _, err := w.Run("schedule:" + next.ID); err != nil {
				w.log("warn", "schedule.skipped", "本次定时预热未执行", map[string]any{"reason": err.Error()})
			}
		}
	}
}

func selectAuths(entries []authEntry) []authEntry {
	selected := make([]authEntry, 0)
	for _, entry := range entries {
		if strings.EqualFold(strings.TrimSpace(entry.Provider), "codex") && !entry.Disabled && !entry.isAPIKey() && strings.TrimSpace(entry.ID) != "" {
			selected = append(selected, entry)
		}
	}
	sort.Slice(selected, func(i, j int) bool { return strings.ToLower(selected[i].ID) < strings.ToLower(selected[j].ID) })
	return selected
}

func randomArithmeticPrompt() string {
	const operators = "+-*/"
	operator := operators[rand.IntN(len(operators))]
	left, right := rand.IntN(9)+1, rand.IntN(9)+1
	if operator == '/' {
		left = right * (rand.IntN(9/right) + 1)
	}
	if rand.IntN(2) == 0 {
		return fmt.Sprintf("%d%c%d", left, operator, right)
	}
	return fmt.Sprintf("%d %c %d", left, operator, right)
}

func (w *warmer) warmOne(cfg config, auth authEntry) (r result) {
	started := time.Now().UTC()
	r = result{AuthID: auth.ID, Label: auth.Label, Model: cfg.Model, StartedAt: &started, Status: "failed"}
	defer func() {
		finished := time.Now().UTC()
		r.FinishedAt, r.DurationMS = &finished, finished.Sub(started).Milliseconds()
	}()
	if cfg.WarmupQuotaCheck {
		if reason, failure := w.quotaPreflight(auth.ID, started); reason != "" {
			r.Status, r.ErrorKind, r.Error = "skipped", "quota_guard", reason
			if failure != nil {
				r.Status, r.ErrorKind, r.StatusCode = "failed", failure.Kind, failure.StatusCode
				r.incident = failure.incident
			}
			return r
		}
	}
	protocol := "openai"
	headers := http.Header{"Content-Type": {"application/json"}}
	payload := map[string]any{
		"model": cfg.Model, "messages": []map[string]string{{"role": "user", "content": cfg.Prompt}}, "stream": false,
	}
	if cfg.RandomArithmetic {
		protocol = "openai-response"
		payload = map[string]any{
			"model": cfg.Model, "input": randomArithmeticPrompt(), "stream": false, "store": false, "instructions": "",
			"reasoning": map[string]string{"effort": "low", "context": "all_turns"},
			"text":      map[string]string{"verbosity": "low"}, "tools": []any{}, "tool_choice": "none",
		}
		headers.Set("Accept", "application/json")
		headers.Set("X-OpenAI-Internal-Codex-Responses-Lite", "true")
		headers.Set("X-CLIProxyAPI-Account-Warmup", "true")
	}
	body, _ := json.Marshal(payload)
	request := modelRequest{
		EntryProtocol: protocol, ExitProtocol: protocol, Model: cfg.Model, Stream: false,
		Body: body, Headers: headers, ForcedProvider: "codex", AuthID: auth.ID,
	}
	if !cfg.WarmupQuotaCheck {
		request.CallerScope = w.allowWarmup(auth.ID)
		defer w.finishWarmup(request.CallerScope)
	}
	var response modelResponse
	if err := w.host("host.model.execute", request, &response); err != nil {
		var callbackErr *hostError
		if errors.As(err, &callbackErr) {
			r.StatusCode = callbackErr.HTTPStatus
		}
		r.ErrorKind, r.Error = failureForStatus(r.StatusCode)
		return r
	}
	r.StatusCode = response.StatusCode
	// 与 Warmer 保持一致：2xx 只表示请求成功，不验证生成内容或额度窗口。
	r.Success = response.StatusCode >= 200 && response.StatusCode < 300
	if r.Success {
		r.Status = "success"
	} else {
		r.ErrorKind, r.Error = failureForStatus(r.StatusCode)
	}
	return r
}

func (w *warmer) Status() status {
	w.mu.Lock()
	defer w.mu.Unlock()
	cfg := w.cfg
	cfg.NotifyWebhookURL, cfg.NotifyBarkURL = "", ""
	cfg.NotifyWebhookUsername, cfg.NotifyWebhookPassword = "", ""
	cfg.NotifyWebhookHeaders, cfg.NotifyWebhookBody = nil, ""
	cfg.TokenRefreshKey, cfg.TokenRefreshURL = "", ""
	cfg.Schedules = append([]schedule{}, cfg.Schedules...)
	h := w.history
	h.TokenRefresh = nil
	h.QuotaGuard = nil
	h.QuotaIncidents = nil
	h.LastResults = append([]result{}, h.LastResults...)
	h.Logs = append([]logEntry{}, h.Logs...)
	if h.LastProgress != nil {
		p := *h.LastProgress
		h.LastProgress = &p
	}
	return status{Plugin: pluginID, Version: version, Running: w.running, Configuration: cfg, Schedules: nextRuns(cfg, time.Now()), History: h, StateError: w.stateError, ArchiveError: w.archiveError, Connection: cachedConnectionState(cfg.StateFile), QuotaGuard: w.quotaStatusLocked(time.Now())}
}

func (w *warmer) log(level, event, message string, fields map[string]any) {
	entry := logEntry{Time: time.Now().UTC(), Level: level, Event: event, Message: message, Fields: fields}
	w.mu.Lock()
	storageError := w.logLocked(entry)
	w.mu.Unlock()
	w.emitLog(entry, storageError)
}

// 调用方持锁，将观察基线与对应日志保存于同一份历史快照。
func (w *warmer) logLocked(entry logEntry) string {
	previousError := w.stateError + w.archiveError
	w.history.Logs = append(w.history.Logs, entry)
	w.trimLogsLocked()
	w.persistLocked()
	day := entry.Time.Format("2006-01-02")
	if err := appendArchive(w.cfg, entry, w.archiveDay != day); err != nil {
		w.archiveError = "日志归档失败，请检查历史目录的权限、空间或旧归档格式"
	} else {
		w.archiveError, w.archiveDay = "", day
	}
	storageError := w.stateError + w.archiveError
	if storageError != previousError {
		return storageError
	}
	return ""
}

func (w *warmer) emitLog(entry logEntry, storageError string) {
	hostFields := map[string]any{"plugin_id": pluginID, "event": entry.Event}
	for key, value := range entry.Fields {
		hostFields[key] = value
	}
	_ = w.host("host.log", map[string]any{"level": entry.Level, "message": entry.Message, "fields": hostFields}, &struct{}{})
	if storageError != "" {
		_ = w.host("host.log", map[string]any{"level": "error", "message": storageError, "fields": map[string]any{"plugin_id": pluginID, "event": "history.storage_failed"}}, &struct{}{})
	}
}

func (w *warmer) trimLogsLocked() {
	if n := len(w.history.Logs) - w.cfg.MaxLogEntries; n > 0 {
		w.history.Logs = append([]logEntry{}, w.history.Logs[n:]...)
	}
}

func (w *warmer) persistLocked() {
	if w.stateLocked {
		return
	}
	if err := saveHistory(w.cfg.StateFile, w.history); err != nil {
		w.stateError = "历史文件写入失败，请检查 state_file 的权限和空间"
	} else {
		w.stateError = ""
	}
}
