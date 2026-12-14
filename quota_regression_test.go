package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type testRoundTrip func(*http.Request) (*http.Response, error)

func (f testRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func mockQuotaClient(t *testing.T, f testRoundTrip) {
	t.Helper()
	previous := tokenRefreshClient
	tokenRefreshClient = &http.Client{Transport: f}
	t.Cleanup(func() { tokenRefreshClient = previous })
}
func mockQuotaResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}
func healthyQuotaResponse(now time.Time) string {
	body := fmt.Sprintf(`{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_at":%d},"secondary_window":{"used_percent":0,"limit_window_seconds":604800,"reset_at":%d}}}`, now.Add(5*time.Hour).Unix(), now.Add(7*24*time.Hour).Unix())
	raw, _ := json.Marshal(map[string]any{"status_code": 200, "body": body})
	return string(raw)
}
func mockQuotaAccounts(w *warmer, auths []authEntry) {
	w.host = func(method string, _ any, response any) error {
		switch method {
		case "host.auth.list":
			raw, _ := json.Marshal(map[string]any{"files": auths})
			return json.Unmarshal(raw, response)
		case "host.auth.get":
			return json.Unmarshal([]byte(`{"json":{"account_id":"mock-account"}}`), response)
		}
		return nil
	}
}
func cacheMockQuotaConnection(t *testing.T, cfg config, key string) {
	t.Helper()
	if err := writePrivateJSON(connectionCachePath(cfg.StateFile), managementConnection{URL: "http://mock-cpa", Key: key}); err != nil {
		t.Fatal(err)
	}
}

func TestQuotaHTTPErrorReportsOnlyActualStatus(t *testing.T) {
	for _, tc := range []struct {
		outer, upstream int
		kind, detail    string
	}{
		{200, 504, "quota_query", "超时"},
		{200, 502, "quota_query", "上游"},
		{200, 429, "quota_query", "限流"},
		{200, 401, "authorization", "令牌"},
		{200, 403, "authorization", "权限"},
		{504, 0, "quota_query", "超时"},
		{429, 0, "quota_query", "限流"},
		{403, 0, "management_auth", "管理"},
		{404, 0, "quota_query", "管理"},
	} {
		t.Run(fmt.Sprintf("%d-%d", tc.outer, tc.upstream), func(t *testing.T) {
			w, cfg := quotaFixture(t)
			mockQuotaAccounts(w, []authEntry{{ID: "a", Provider: "codex", AuthIndex: "a"}})
			cacheMockQuotaConnection(t, cfg, "mock-key")
			mockQuotaClient(t, func(*http.Request) (*http.Response, error) {
				return mockQuotaResponse(tc.outer, fmt.Sprintf(`{"status_code":%d,"body":"private-canary"}`, tc.upstream)), nil
			})
			w.quotaCycle(context.Background(), cfg, time.Now())
			s := w.Status()
			a := s.QuotaGuard.Accounts[0]
			want := tc.upstream
			if want == 0 {
				want = tc.outer
			}
			if !a.Paused || a.StatusCode != want || a.ErrorKind != tc.kind || !strings.Contains(a.Reason, fmt.Sprintf("HTTP %d", want)) || !strings.Contains(a.Reason, tc.detail) {
				t.Errorf("错误分类或状态码不正确: %+v", a)
			}
			if want != 401 && (strings.Contains(a.Reason, "401") || strings.Contains(a.Reason, "令牌刷新")) || strings.Contains(a.Reason, "private-canary") {
				t.Errorf("提示混入无关信息: %s", a.Reason)
			}
			if len(s.History.Logs) == 0 || s.History.Logs[len(s.History.Logs)-1].Fields["status_code"] != want {
				t.Error("运行日志应保留实际 HTTP 状态码")
			}
		})
	}
}

func TestQuotaSlowScanKeepsHealthyAccountsFresh(t *testing.T) {
	for _, count := range []int{13, 200} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, cfg := quotaFixture(t)
				cfg.QuotaGuardAccounts = map[string]quotaRule{}
				auths := []authEntry{}
				for i := 0; i < count; i++ {
					id := fmt.Sprintf("a%03d", i)
					cfg.QuotaGuardAccounts[id] = quotaRule{FiveHourMin: 20, WeeklyMin: 10}
					auths = append(auths, authEntry{ID: id, Provider: "codex", AuthIndex: id})
				}
				w.cfg = cfg
				mockQuotaAccounts(w, auths)
				cacheMockQuotaConnection(t, cfg, "mock-key")
				var active, peak atomic.Int32
				mockQuotaClient(t, func(r *http.Request) (*http.Response, error) {
					current := active.Add(1)
					defer active.Add(-1)
					for old := peak.Load(); current > old && !peak.CompareAndSwap(old, current); old = peak.Load() {
					}
					select {
					case <-r.Context().Done():
						return nil, r.Context().Err()
					case <-time.After(19 * time.Second):
					}
					return mockQuotaResponse(200, healthyQuotaResponse(time.Now())), nil
				})
				began := time.Now()
				w.quotaCycle(context.Background(), cfg, began)
				for _, a := range auths {
					if reason := w.quotaReason(a.ID, time.Now()); reason != "" {
						t.Errorf("%s: %s", a.ID, reason)
						break
					}
				}
				if peak.Load() < 2 || peak.Load() > 67 {
					t.Errorf("unexpected concurrency: %d", peak.Load())
				}
				if time.Since(began) >= quotaMaxAge {
					t.Errorf("scan exceeded reading lifetime: %s", time.Since(began))
				}
				t.Logf("%d accounts, %s scan, peak %d requests", count, time.Since(began), peak.Load())
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go w.quotaLoop(ctx, cfg, done)
				defer func() { cancel(); <-done }()
				for range 6 {
					time.Sleep(time.Minute)
					synctest.Wait()
					for _, a := range auths {
						if reason := w.quotaReason(a.ID, time.Now()); reason != "" {
							t.Fatalf("持续复查后 %s 读数失效：%s", a.ID, reason)
						}
					}
				}
			})
		})
	}
}

func TestQuotaReconnectDiscardsPreviousConnectionResult(t *testing.T) {
	for _, status := range []int{200, 401} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			w, cfg := quotaFixture(t)
			mockQuotaAccounts(w, []authEntry{{ID: "a", Provider: "codex", AuthIndex: "a"}})
			cacheMockQuotaConnection(t, cfg, "old-mock-key")
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			mockQuotaClient(t, func(r *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					close(started)
					<-release
					return mockQuotaResponse(status, healthyQuotaResponse(time.Now())), nil
				}
				if r.Header.Get("Authorization") != "Bearer new-mock-key" {
					t.Error("new connection not used")
				}
				return mockQuotaResponse(200, healthyQuotaResponse(time.Now())), nil
			})
			go func() { w.quotaCycle(context.Background(), cfg, time.Now()); close(done) }()
			<-started
			err := w.cacheConnection(managementRequest{Body: []byte(`{"url":"http://mock-cpa"}`), Headers: http.Header{"Authorization": {"Bearer new-mock-key"}}})
			close(release)
			<-done
			if err != nil {
				t.Fatal(err)
			}
			if w.quotaVerified["a"] || w.Status().QuotaGuard.Error != "" {
				t.Fatal("stale response changed new connection state")
			}
			w.quotaCycle(context.Background(), cfg, time.Now())
			if calls.Load() != 2 || w.quotaReason("a", time.Now()) != "" {
				t.Fatal("reconnected queue did not recover", calls.Load(), w.quotaReason("a", time.Now()))
			}
		})
	}
}

func TestQuotaQueryFailuresNotifyInsteadOfProtectionSkip(t *testing.T) {
	for _, kind := range []string{"account_401", "management_401", "network_failure", "low_quota", "model_401"} {
		t.Run(kind, func(t *testing.T) {
			w, cfg := quotaFixture(t)
			var notices, models atomic.Int32
			var noticeBody string
			sink := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				var payload map[string]string
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
				}
				noticeBody = payload["body"]
				notices.Add(1)
				rw.WriteHeader(204)
			}))
			defer sink.Close()
			cfg.NotifyWebhookURL = sink.URL
			w.cfg = cfg
			mockQuotaAccounts(w, []authEntry{{ID: "a", Provider: "codex", AuthIndex: "a"}})
			originalHost := w.host
			w.host = func(method string, request, response any) error {
				if method == "host.model.execute" {
					models.Add(1)
					return &hostError{Code: "mock_auth_failure", HTTPStatus: 401}
				}
				return originalHost(method, request, response)
			}
			cacheMockQuotaConnection(t, cfg, "mock-key")
			if kind == "low_quota" {
				now := time.Now()
				w.storeQuota("a", quotaReading(10, now), quotaReading(80, now), now, "", true)
			} else if kind == "model_401" {
				now := time.Now()
				w.storeQuota("a", quotaReading(80, now), quotaReading(80, now), now, "", true)
			} else {
				mockQuotaClient(t, func(*http.Request) (*http.Response, error) {
					switch kind {
					case "management_401":
						return mockQuotaResponse(401, `{"error":"mock auth rejected"}`), nil
					case "network_failure":
						return nil, fmt.Errorf("mock-secret-network-error")
					default:
						return mockQuotaResponse(200, `{"status_code":401,"body":"mock-secret-body"}`), nil
					}
				})
				w.quotaCycle(context.Background(), cfg, time.Now())
				if kind == "network_failure" {
					for i := 1; i < 3; i++ {
						rows, err := w.Run("schedule:test")
						if err != nil || len(rows) != 1 || rows[0].Status != "failed" || notices.Load() != 0 {
							t.Fatal("查询失败仍计入预热失败，前两次不应绕过重试门槛推送", rows, err, notices.Load())
						}
						w.quotaCycle(context.Background(), cfg, time.Now().Add(time.Duration(i)*time.Minute))
					}
				}
			}
			rows, err := w.Run("schedule:test")
			if err != nil || len(rows) != 1 {
				t.Fatal(rows, err)
			}
			p := w.Status().History.LastProgress
			if kind == "low_quota" {
				if rows[0].Status != "skipped" || p.Failed != 0 || p.Skipped != 1 || notices.Load() != 0 {
					t.Fatal("normal protection must stay quiet", rows, p, notices.Load())
				}
				return
			}
			if rows[0].Status != "failed" || p.Failed != 1 || p.Skipped != 0 || notices.Load() != 1 {
				t.Fatal("query failure was swallowed as protection", rows, p, notices.Load())
			}
			if strings.Contains(rows[0].Error, "mock-secret") {
				t.Fatal("upstream details leaked")
			}
			if !strings.Contains(noticeBody, rows[0].Error) || !strings.Contains(noticeBody, "a：") {
				t.Fatal("通知应包含失败账号和实际原因", noticeBody)
			}
			if kind != "model_401" && models.Load() != 0 {
				t.Fatal("must not spend quota when preflight fails")
			}
			if kind == "account_401" || kind == "model_401" {
				if rows[0].StatusCode != 401 || rows[0].ErrorKind != "authorization" {
					t.Fatal("account authentication not identified", rows)
				}
			}
			if kind == "management_401" && rows[0].ErrorKind != "management_auth" {
				t.Fatal("management authentication not distinguished", rows)
			}
		})
	}
}
