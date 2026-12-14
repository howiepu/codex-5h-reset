package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// 覆盖相邻的两个 15 秒巡检批次；新错误不延后第一条的发送时间。
const quotaNoticeWindow = 20 * time.Second
const quotaFailureThreshold = 3

// 按凭证区分故障，空 ID 专用于会暂停整个队列的 CPA 管理错误。
// 持久化计数和各渠道的投递结果，不保存地址、请求体或原始响应。
type quotaIncident struct {
	Kind     string          `json:"kind"`
	Failures int             `json:"failures"`
	Channels map[string]bool `json:"channels,omitempty"`
	pending  string
	sending  bool
}

// 只由主动额度检查调用。被动用量响应头既不累计失败，也不能证明认证恢复。
func (w *warmer) recordQuotaCheckLocked(id string, failure *quotaFetchError, reason string) int {
	if failure == nil || failure.upstream {
		// 即便账号自身 401，拿到上游响应也说明管理接口已经恢复。
		w.resolveQuotaLocked("", "CPA 额度管理接口已恢复")
	}
	if failure == nil {
		msg := "额度查询已恢复"
		if reason != "" {
			msg += "，仍受保护：" + reason
		}
		w.resolveQuotaLocked(id, msg)
		return 0
	}
	if failure.Hold {
		id = ""
	}
	if failure.Kind == "disabled" || failure.Kind == "api_key" {
		delete(w.history.QuotaIncidents, id)
		return 0
	}
	if w.history.QuotaIncidents == nil {
		w.history.QuotaIncidents = map[string]*quotaIncident{}
	}
	issue := w.history.QuotaIncidents[id]
	// 连续网关异常后出现认证错误时仍要告警，反过来不能因一次超时忘记认证问题。
	if issue == nil || issue.Failures == 0 || (failure.Kind == "authorization" && issue.Kind != "authorization") {
		issue = &quotaIncident{Kind: failure.Kind}
		w.history.QuotaIncidents[id] = issue
	}
	issue.Failures++
	eligible := failure.Hold || failure.Kind == "authorization" || issue.Failures >= quotaFailureThreshold
	if eligible && w.cfg.notificationsEnabled() && len(issue.Channels) == 0 && !issue.sending && issue.pending == "" {
		issue.pending = failure.Message
		if issue.Failures >= quotaFailureThreshold {
			issue.pending = fmt.Sprintf("连续 %d 次失败：%s", issue.Failures, issue.pending)
		}
		w.scheduleQuotaNoticeLocked()
	}
	return issue.Failures
}

func (w *warmer) resolveQuotaLocked(id, message string) {
	issue := w.history.QuotaIncidents[id]
	if issue == nil || (issue.Failures == 0 && issue.pending != "") {
		return
	}
	if !w.cfg.notificationsEnabled() {
		delete(w.history.QuotaIncidents, id)
		return
	}
	if !issue.sending && len(issue.Channels) == 0 {
		if issue.pending == "" { // 短暂异常未达到告警门槛，不报恢复。
			delete(w.history.QuotaIncidents, id)
			return
		}
		message = issue.pending + "；" + message
	}
	issue.Failures, issue.pending = 0, message
	w.scheduleQuotaNoticeLocked()
}

func (w *warmer) scheduleQuotaNoticeLocked() {
	if w.quotaNotifyTimer != nil || !w.accepting {
		return
	}
	w.runs.Add(1)
	w.quotaNotifyTimer = time.AfterFunc(quotaNoticeWindow, func() {
		defer w.runs.Done()
		w.flushQuotaNotices()
	})
}

// 预热汇总与后台批次竞争同一事件时只由一方投递。
func (issue *quotaIncident) claimLocked() bool {
	if issue.pending == "" || issue.Failures == 0 || issue.sending || len(issue.Channels) != 0 {
		return false
	}
	issue.sending = true
	issue.pending = ""
	return true
}

type quotaNotice struct {
	id, message string
	recovery    bool
	urgent      bool
	channels    map[string]bool
}

func (w *warmer) flushQuotaNotices() {
	w.mu.Lock()
	w.quotaNotifyTimer = nil
	cfg := w.cfg
	if !w.accepting {
		w.mu.Unlock()
		return
	}
	var batch []quotaNotice
	var claims []*quotaIncident
	for id, issue := range w.history.QuotaIncidents {
		if issue.pending == "" {
			continue
		}
		if issue.sending {
			w.scheduleQuotaNoticeLocked()
			continue
		}
		item := quotaNotice{id: id, message: issue.pending, recovery: issue.Failures == 0, urgent: id == "" || issue.Kind == "authorization", channels: issue.Channels}
		if item.recovery {
			delete(w.history.QuotaIncidents, id)
		} else if issue.claimLocked() {
			claims = append(claims, issue)
		} else {
			continue
		}
		batch = append(batch, item)
	}
	w.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	// 摘要最多显示五项，优先保留需要处理的认证或管理错误。
	sort.Slice(batch, func(i, j int) bool {
		a, b := batch[i], batch[j]
		if a.recovery != b.recovery {
			return !a.recovery
		}
		if a.urgent != b.urgent {
			return a.urgent
		}
		return a.id < b.id
	})
	deliveries := deliverNotifications(cfg, func(channel string) []byte {
		return quotaNoticePayload(batch, channel)
	})
	w.finishQuotaNotices(claims, deliveries)
	w.logNotifications(deliveries, "quota_guard", "", "额度通知")
}

func quotaNoticePayload(batch []quotaNotice, channel string) []byte {
	lines := []string{}
	failed, recovered := 0, 0
	for _, item := range batch {
		if item.recovery {
			if len(item.channels) > 0 && !item.channels[channel] {
				continue
			}
			recovered++
		} else {
			failed++
		}
		label := item.id
		if label == "" {
			label = "CPA 管理接口"
		}
		if len(lines) < 5 {
			lines = append(lines, label+"："+item.message)
		}
	}
	if len(lines) == 0 {
		return nil
	}
	title := "额度查询异常"
	if failed == 0 {
		title = "额度查询恢复"
	} else if recovered != 0 {
		title = "额度查询状态变化"
	}
	body := fmt.Sprintf("%s：%d 项异常，%d 项恢复。\n%s", title, failed, recovered, strings.Join(lines, "\n"))
	if more := failed + recovered - len(lines); more > 0 {
		body += fmt.Sprintf("\n另有 %d 项，请查看运行日志。", more)
	}
	raw, _ := json.Marshal(map[string]string{"title": pluginName + " " + title, "body": body, "source": "quota_guard", "group": pluginID, "run_id": ""})
	return raw
}

func (w *warmer) finishQuotaNotices(claims []*quotaIncident, deliveries []notificationResult) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, issue := range claims {
		issue.sending = false
		issue.Channels = map[string]bool{}
		for _, delivery := range deliveries {
			issue.Channels[delivery.Channel] = delivery.Success
		}
	}
	w.persistLocked()
}
