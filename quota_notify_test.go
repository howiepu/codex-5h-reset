package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// 额度接口及通知都停在内存传输层，不发真实请求。虚拟时间覆盖相邻两轮巡检。
func quotaNoticeFixture(t *testing.T, ids ...string) (*warmer, config, *[]map[string]string) {
	t.Helper()
	w, cfg := quotaFixture(t)
	cfg.QuotaGuardAccounts = map[string]quotaRule{}
	var auths []authEntry
	for _, id := range ids {
		cfg.QuotaGuardAccounts[id] = quotaRule{WeeklyMin: 10}
		auths = append(auths, authEntry{ID: id, Provider: "codex", AuthIndex: id})
	}
	cfg.NotifyWebhookURL = "https://notify.invalid/private-canary"
	w.cfg = cfg
	mockQuotaAccounts(w, auths)
	cacheMockQuotaConnection(t, cfg, "mock-key")
	var notices []map[string]string
	old := http.DefaultTransport
	http.DefaultTransport = testRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "notify.invalid" {
			t.Errorf("unexpected destination")
			return mockQuotaResponse(400, ""), nil
		}
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		notices = append(notices, payload)
		return mockQuotaResponse(204, ""), nil
	})
	t.Cleanup(func() { http.DefaultTransport = old })
	return w, cfg, &notices
}

func TestQuotaNoticeAfterWarmup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, cfg, notices := quotaNoticeFixture(t, "a", "b")
		previous := w.host
		w.host = func(method string, request, response any) error {
			if method == "host.model.execute" {
				response.(*modelResponse).StatusCode = 200
				return nil
			}
			return previous(method, request, response)
		}
		now := time.Now()
		for i, id := range []string{"a", "b"} {
			checked := now.Add(-time.Minute + time.Duration(15*i)*time.Second)
			w.storeQuota(id, nil, quotaReading([]float64{54, 5}[i], checked), checked, "", true)
		}
		if rows, err := w.Run("schedule:test"); err != nil || len(*notices) != 0 || !rows[0].Success || rows[1].Status != "skipped" {
			t.Fatal("正常保护不通知", err)
		}
		code := 401
		mockQuotaClient(t, func(*http.Request) (*http.Response, error) {
			if code == 200 {
				return mockQuotaResponse(200, healthyQuotaResponse(time.Now())), nil
			}
			return mockQuotaResponse(200, fmt.Sprintf(`{"status_code":%d,"body":"raw-canary"}`, code)), nil
		})
		poll := func() { w.quotaCycle(context.Background(), cfg, time.Now()) }
		poll()
		time.Sleep(15 * time.Second)
		poll()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if len(*notices) != 1 {
			t.Fatalf("预热结束后的两次 401 应合并成一条主动通知，实际 %d 条", len(*notices))
		}
		first := (*notices)[0]
		if first["source"] != "quota_guard" || !strings.Contains(first["body"], "a：") || !strings.Contains(first["body"], "b：") || !strings.Contains(first["body"], "HTTP 401") || strings.Contains(fmt.Sprint(first), "canary") {
			t.Fatal("未正确列出两个账号和认证原因", first)
		}
		time.Sleep(75 * time.Second)
		poll()
		if _, err := w.Run("schedule:test"); err != nil || w.Status().History.LastProgress.Failed != 2 {
			t.Fatal("预热仍应计入失败", err)
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if len(*notices) != 1 {
			t.Fatal("持续错误或预热重复告警", *notices)
		}
		code = 200
		time.Sleep(time.Minute)
		poll()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if len(*notices) != 2 || !strings.Contains((*notices)[1]["body"], "恢复") {
			t.Fatal("未收到恢复通知", *notices)
		}
		code = 403
		time.Sleep(time.Minute)
		poll()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if len(*notices) != 3 || !strings.Contains((*notices)[2]["body"], "HTTP 403") {
			t.Fatal("新一轮权限异常未告警", *notices)
		}
	})
}

func TestQuotaNoticeTransientFailuresAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, cfg, notices := quotaNoticeFixture(t, "a")
		code := 504
		mockQuotaClient(t, func(*http.Request) (*http.Response, error) {
			if code == 200 {
				return mockQuotaResponse(200, strings.Replace(healthyQuotaResponse(time.Now()), `secondary_window\":{\"used_percent\":0`, `secondary_window\":{\"used_percent\":95`, 1)), nil
			}
			return mockQuotaResponse(200, fmt.Sprintf(`{"status_code":%d}`, code)), nil
		})
		poll := func(codeToReturn int) {
			code = codeToReturn
			w.quotaCycle(context.Background(), cfg, time.Now())
		}
		wait := func(d time.Duration) { time.Sleep(d); synctest.Wait() }
		poll(504)
		a := w.Status().QuotaGuard.Accounts[0]
		if !a.Paused || a.NextCheck.Sub(a.CheckedAt) != 15*time.Second || len(excludedBy(t, w, "")) != 1 {
			t.Fatal("首次超时也必须阻断并安排短间隔复查", a)
		}
		wait(15 * time.Second)
		poll(200)
		wait(time.Minute)
		if len(*notices) > 0 {
			t.Fatal("偶发超时自行恢复不应推送", *notices)
		}
		poll(504)
		wait(15 * time.Second)
		poll(502)
		wait(30 * time.Second)
		if len(*notices) > 0 {
			t.Fatal("连续 2 次失败不能推送", *notices)
		}
		poll(504)
		wait(25 * time.Second)
		if len(*notices) != 1 || !strings.Contains((*notices)[0]["body"], "连续 3 次") || !strings.Contains((*notices)[0]["body"], "HTTP 504") || strings.Contains((*notices)[0]["body"], "401") {
			t.Fatal("连续 3 次网关错误应告警一次", *notices)
		}
		wait(time.Minute)
		poll(401)
		wait(25 * time.Second)
		if len(*notices) != 2 || !strings.Contains((*notices)[1]["body"], "401") {
			t.Fatal("网关故障后的认证错误仍须告警", *notices)
		}
		// 被动响应头不能清除主动检查失败。
		w.storeQuota("a", quotaReading(100, time.Now()), nil, time.Time{}, "", false)
		wait(time.Minute)
		if len(*notices) != 2 || w.Status().QuotaGuard.Accounts[0].ErrorKind != "authorization" {
			t.Fatal("被动读数不能证明已恢复")
		}
		poll(200)
		wait(25 * time.Second)
		if len(*notices) != 3 || !strings.Contains((*notices)[2]["body"], "仍受保护") || !w.Status().QuotaGuard.Accounts[0].Paused {
			t.Fatal("查询已恢复但周额度低，不能误报放行", *notices)
		}
	})
}

func TestQuotaNoticeManagementHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, cfg, notices := quotaNoticeFixture(t, "a", "b")
		deny := true
		mockQuotaClient(t, func(*http.Request) (*http.Response, error) {
			if deny {
				return mockQuotaResponse(401, "not-a-user-token"), nil
			}
			return mockQuotaResponse(200, healthyQuotaResponse(time.Now())), nil
		})
		poll := func() {
			w.quotaCycle(context.Background(), cfg, time.Now())
			time.Sleep(25 * time.Second)
			synctest.Wait()
		}
		poll()
		if len(*notices) != 1 || !strings.Contains((*notices)[0]["body"], "管理认证失败") || strings.Contains((*notices)[0]["body"], "令牌") {
			t.Fatal("管理认证应全局告警，不归因于账号令牌", *notices)
		}
		if _, err := w.Run("schedule:test"); err != nil || len(*notices) != 1 || w.Status().History.LastProgress.Failed != 2 {
			t.Fatal("管理暂停应阻断预热且不重复推送")
		}
		if err := w.cacheConnection(managementRequest{Body: []byte(`{"url":"http://mock-cpa"}`), Headers: http.Header{"Authorization": {"Bearer new-mock-key"}}}); err != nil {
			t.Fatal(err)
		}
		if w.Status().QuotaGuard.Accounts[0].ErrorKind != "" {
			t.Fatal("重连后不能把上次认证错误当成新连接的结果")
		}
		deny = false
		poll()
		if len(*notices) != 2 || !strings.Contains((*notices)[1]["body"], "管理接口已恢复") {
			t.Fatal("管理连接复查通过只恢复一次", *notices)
		}
	})
}

func TestQuotaNoticeRestartAndWarmupDedup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, cfg, notices := quotaNoticeFixture(t, "a")
		mockQuotaClient(t, func(*http.Request) (*http.Response, error) { return mockQuotaResponse(200, `{"status_code":401}`), nil })
		w.quotaCycle(context.Background(), cfg, time.Now())
		if _, err := w.Run("schedule:test"); err != nil || len(*notices) != 1 {
			t.Fatal("预热汇总先发送", err)
		}
		time.Sleep(25 * time.Second)
		synctest.Wait()
		if len(*notices) != 1 {
			t.Fatal("汇总后后台不重复推送")
		}
		w.Stop()
		restarted := newWarmer(w.host)
		defer restarted.Stop()
		restarted.cfg, restarted.accepting = cfg, true
		h, err := loadHistory(cfg.StateFile)
		if err != nil {
			t.Fatal(err)
		}
		restarted.history = h
		restarted.quotaCycle(context.Background(), cfg, time.Now())
		time.Sleep(25 * time.Second)
		synctest.Wait()
		if len(*notices) != 1 {
			t.Fatal("重启后同一异常不得重复通知", *notices)
		}
		raw, _ := json.Marshal(restarted.Status())
		if strings.Contains(string(raw), "private-canary") || strings.Contains(string(raw), "quota_incidents") {
			t.Fatal("状态不应包含渠道或内部通知记录")
		}
	})
}

func TestQuotaNoticeStopCancelsBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, cfg, notices := quotaNoticeFixture(t, "a")
		mockQuotaClient(t, func(*http.Request) (*http.Response, error) { return mockQuotaResponse(200, `{"status_code":403}`), nil })
		w.quotaCycle(context.Background(), cfg, time.Now())
		w.Stop()
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(*notices) != 0 {
			t.Fatal("停止后不得补发旧批次")
		}
	})
}

func TestQuotaNoticeOnlyRecoverDeliveredChannel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, cfg, notices := quotaNoticeFixture(t, "a")
		cfg.NotifyBarkURL = "https://notify.invalid/bark"
		w.cfg = cfg
		webhook := http.DefaultTransport
		barkAttempts := 0
		http.DefaultTransport = testRoundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/bark" {
				barkAttempts++
				return mockQuotaResponse(503, "hidden-canary"), nil
			}
			return webhook.RoundTrip(r)
		})
		fail := true
		mockQuotaClient(t, func(*http.Request) (*http.Response, error) {
			if fail {
				return mockQuotaResponse(200, `{"status_code":401}`), nil
			}
			return mockQuotaResponse(200, healthyQuotaResponse(time.Now())), nil
		})
		for i := range 3 {
			fail = i < 2
			w.quotaCycle(context.Background(), cfg, time.Now())
			time.Sleep(time.Minute)
			synctest.Wait()
		}
		if len(*notices) != 2 || barkAttempts != 1 {
			t.Fatal("只给收到过告警的渠道发送恢复通知", *notices, barkAttempts)
		}
		raw, _ := json.Marshal(w.Status())
		if !strings.Contains(string(raw), "notification.failed") || !strings.Contains(string(raw), "HTTP 503") || strings.Contains(string(raw), "canary") {
			t.Fatal("通知失败应记录状态码但不保存响应或地址")
		}
	})
}

func TestQuotaNoticeRateLimitAndDisabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, cfg, notices := quotaNoticeFixture(t, "a", "b")
		mockQuotaAccounts(w, []authEntry{{ID: "a", AuthIndex: "a", Provider: "codex"}, {ID: "b", AuthIndex: "b", Provider: "codex", Disabled: true}})
		calls := 0
		mockQuotaClient(t, func(*http.Request) (*http.Response, error) {
			calls++
			return mockQuotaResponse(200, `{"status_code":503,"header":{"retry-after":["600"]}}`), nil
		})
		for range 4 {
			w.quotaCycle(context.Background(), cfg, time.Now())
			time.Sleep(time.Minute)
			synctest.Wait()
		}
		if calls != 1 || len(*notices) != 0 || w.Status().QuotaGuard.Accounts[1].ErrorKind != "disabled" {
			t.Fatal("不能绕过服务端退避、查询或告警主动停用的凭证", calls, *notices)
		}
	})
}
