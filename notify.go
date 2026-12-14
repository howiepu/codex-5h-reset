package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

type notificationResult struct {
	Channel string `json:"channel"`
	Success bool   `json:"success"`
	Error   string `json:"error,omitempty"`
}

func (cfg config) notificationsEnabled() bool {
	return cfg.NotifyWebhookURL != "" || cfg.NotifyBarkURL != ""
}

func (w *warmer) notifyFailure(cfg config, job *runJob) {
	if !cfg.notificationsEnabled() {
		return
	}
	w.mu.Lock()
	p := job.progress
	var failures []result
	var claims []*quotaIncident
	for _, r := range job.results {
		if r.Status != "failed" {
			continue
		}
		if r.incident != nil {
			if !r.incident.claimLocked() {
				continue
			}
			claims = append(claims, r.incident)
		}
		failures = append(failures, r)
	}
	w.mu.Unlock()
	if len(failures) == 0 && p.Error == "" {
		return
	}
	body := fmt.Sprintf("本轮 %d 成功、%d 失败、%d 未发送。", p.Succeeded, p.Failed, p.Skipped)
	if p.Error != "" {
		body += p.Error
	}
	reported := 0
	for _, r := range failures {
		label := r.Label
		if label == "" {
			label = r.AuthID
		}
		body += fmt.Sprintf("\n%s：%s", label, r.Error)
		reported++
		if reported == 5 {
			break
		}
	}
	if len(failures) > reported {
		body += fmt.Sprintf("\n另有 %d 个失败账号，请查看运行日志。", len(failures)-reported)
	}
	if p.Failed > len(failures) {
		body += fmt.Sprintf("\n另有 %d 个额度异常正在复查或已合并通知。", p.Failed-len(failures))
	}
	payload, _ := json.Marshal(map[string]any{"title": pluginName + " 预热异常", "body": body, "group": pluginID, "run_id": p.ID, "source": p.Source})
	deliveries := sendNotifications(cfg, payload)
	if len(claims) > 0 {
		w.finishQuotaNotices(claims, deliveries)
	}
	w.logNotifications(deliveries, p.Source, p.ID, "预热异常汇总")
}

func (w *warmer) logNotifications(deliveries []notificationResult, source, runID, subject string) {
	for _, delivery := range deliveries {
		level, event, message := "info", "notification.sent", delivery.Channel+" "+subject+"已发送"
		if !delivery.Success {
			level, event, message = "warn", "notification.failed", delivery.Channel+" "+subject+"发送失败："+delivery.Error
		}
		w.log(level, event, message, map[string]any{"run_id": runID, "source": source, "channel": delivery.Channel})
	}
}

func sendNotifications(cfg config, payload []byte) []notificationResult {
	return deliverNotifications(cfg, func(string) []byte { return payload })
}

func deliverNotifications(cfg config, payloadFor func(string) []byte) []notificationResult {
	results := []notificationResult{}
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, channel := range []struct{ name, url string }{{"Webhook", cfg.NotifyWebhookURL}, {"Bark", cfg.NotifyBarkURL}} {
		if channel.url == "" {
			continue
		}
		payload := payloadFor(channel.name)
		if payload == nil {
			continue
		}
		delivery := notificationResult{Channel: channel.name}
		var req *http.Request
		var err error
		if channel.name == "Webhook" {
			req, err = webhookRequest(cfg, payload)
		} else {
			req, err = http.NewRequest(http.MethodPost, channel.url, bytes.NewReader(payload))
			if err == nil {
				req.Header.Set("Content-Type", "application/json")
			}
		}
		if err == nil {
			var response *http.Response
			response, err = client.Do(req)
			if response != nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
				response.Body.Close()
				if response.StatusCode < 200 || response.StatusCode >= 300 {
					delivery.Error = fmt.Sprintf("接收端返回 HTTP %d", response.StatusCode)
				}
			}
		}
		if err != nil {
			delivery.Error = "发送失败，请检查通知地址、认证信息或网络"
		}
		// URL 可能包含通知密钥，网络错误和响应正文不向外返回。
		delivery.Success = delivery.Error == ""
		results = append(results, delivery)
	}
	return results
}
