package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestStartupChecksOnlyLoadedAccounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig(t)
		cfg.QuotaGuardEnabled = true
		cfg.QuotaGuardAccounts = map[string]quotaRule{"a": {WeeklyMin: 10}, "b": {WeeklyMin: 10}}
		cacheMockQuotaConnection(t, cfg, "test")
		start := time.Now()
		w := newWarmer(func(method string, _ any, response any) error {
			switch method {
			case "host.auth.list":
				files := []authEntry{}
				if time.Since(start) >= 2*time.Second {
					files = append(files, authEntry{ID: "a", Provider: "codex", AuthIndex: "a"})
				}
				if time.Since(start) >= 76*time.Second {
					files = append(files, authEntry{ID: "b", Provider: "codex", AuthIndex: "b"})
				}
				raw, _ := json.Marshal(map[string]any{"files": files})
				return json.Unmarshal(raw, response)
			case "host.auth.get":
				return json.Unmarshal([]byte(`{"json":{"account_id":"test"}}`), response)
			}
			return nil
		})
		var queries []string
		mockQuotaClient(t, func(r *http.Request) (*http.Response, error) {
			var body struct {
				ID string `json:"auth_index"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			queries = append(queries, body.ID)
			return mockQuotaResponse(200, healthyQuotaResponse(time.Now())), nil
		})
		w.Configure(cfg)
		defer w.Stop()
		synctest.Wait()
		if len(queries) != 0 || !strings.Contains(w.quotaReason("a", time.Now()), "加载") {
			t.Fatal("凭证未出现前应保持阻断，不能发请求")
		}
		time.Sleep(accountLoadRetry)
		synctest.Wait()
		if strings.Join(queries, "") != "a" || w.quotaReason("a", time.Now()) != "" || w.quotaReason("b", time.Now()) == "" {
			t.Fatal("已加载账号应立即复查，其余账号仍需保护", queries)
		}
		time.Sleep(76 * time.Second)
		synctest.Wait()
		if strings.Join(queries, "") != "aab" || w.quotaReason("b", time.Now()) != "" {
			t.Fatal("快速扫描不得反复查询已确认账号", queries)
		}
		for _, log := range w.Status().History.Logs {
			if log.Event == "quota_guard.retrying" || log.Event == "quota_guard.query_failed" {
				t.Fatal("启动等待不应产生失败事件", log)
			}
		}
	})
}

func TestStartupGraceEndsAndKeepsRefreshHistory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, cfg, notices := quotaNoticeFixture(t, "a")
		mockQuotaAccounts(w, nil)
		w.startupUntil = time.Now().Add(accountLoadGrace)
		journal := w.refreshJournalLocked()
		journal.Records["a"] = refreshRecord{Permanent: true}
		journal.Observed["a"] = refreshObservation{Version: "existing"}
		w.tokenRefreshCycle(t.Context(), cfg, time.Now())
		if !journal.Records["a"].Permanent || journal.Observed["a"].Version != "existing" {
			t.Fatal("启动时不能清空刷新记录和观察基线")
		}
		if !w.quotaCycle(t.Context(), cfg, time.Now()) || len(w.history.QuotaIncidents) != 0 {
			t.Fatal("未就绪时应短间隔复查，不累计失败")
		}
		time.Sleep(accountLoadGrace)
		w.tokenRefreshCycle(t.Context(), cfg, time.Now())
		if len(journal.Records)+len(journal.Observed) != 0 {
			t.Fatal("等待结束后应清理已删除账号")
		}
		for i := 1; i <= quotaFailureThreshold; i++ {
			if w.quotaCycle(t.Context(), cfg, time.Now()) || w.Status().QuotaGuard.Accounts[0].Failures != i {
				t.Fatal("超过等待期限后应恢复正常错误处理", i)
			}
			time.Sleep(time.Duration(i) * quotaScanInterval)
		}
		synctest.Wait()
		if len(*notices) != 1 || !strings.Contains((*notices)[0]["body"], "未发现") {
			t.Fatal("持续缺失仍要通知", *notices)
		}
	})
}

func TestStartupDoesNotMaskRealErrors(t *testing.T) {
	w, cfg := quotaFixture(t)
	cacheMockQuotaConnection(t, cfg, "test")
	w.startupUntil = time.Now().Add(accountLoadGrace)
	w.host = func(method string, _, _ any) error {
		if method == "host.auth.list" {
			return errors.New("list failed")
		}
		return nil
	}
	if w.quotaCycle(t.Context(), cfg, time.Now()) || w.Status().QuotaGuard.Accounts[0].Failures != 1 {
		t.Fatal("列表读取异常不应进入启动等待")
	}
	mockQuotaAccounts(w, []authEntry{{ID: "a", Provider: "codex", AuthIndex: "a"}})
	mockQuotaClient(t, func(*http.Request) (*http.Response, error) {
		return mockQuotaResponse(200, `{"status_code":401}`), nil
	})
	w.quotaCycle(t.Context(), cfg, time.Now().Add(quotaPollInterval))
	if row := w.Status().QuotaGuard.Accounts[0]; row.StatusCode != 401 || row.ErrorKind != "authorization" {
		t.Fatal("启动期间实际的认证错误应立即记录", row)
	}
}

func TestAPIKeysDoNotUseOAuthOrWarmup(t *testing.T) {
	for _, entry := range []authEntry{{AccountType: " API_KEY "}, {AuthKind: "apikey"}, {AccountType: "API-Key"}} {
		if !entry.isAPIKey() {
			t.Fatal("未识别 API Key", entry)
		}
	}
	if (authEntry{AccountType: "oauth", AuthKind: "apikey"}).isAPIKey() {
		t.Fatal("应优先采用宿主解析的类型")
	}
	w, cfg := quotaFixture(t)
	cfg.QuotaGuardAccounts = map[string]quotaRule{"key": {WeeklyMin: 10}}
	w.cfg = cfg
	cacheMockQuotaConnection(t, cfg, "test")
	mockQuotaAccounts(w, []authEntry{
		{ID: "key", Provider: "codex", AuthIndex: "key", Name: "key.json", AuthKind: "apikey"},
		{ID: "old", Provider: "codex"},
		{ID: "oauth", Provider: "codex", AccountType: "oauth"},
	})
	original := w.host
	var models []string
	w.host = func(method string, request, response any) error {
		switch method {
		case "host.auth.get":
			t.Error("API Key 不应读取账号文件")
			return errors.New("unexpected read")
		case "host.model.execute":
			models = append(models, request.(modelRequest).AuthID)
			response.(*modelResponse).StatusCode = 200
			return nil
		}
		return original(method, request, response)
	}
	mockQuotaClient(t, func(*http.Request) (*http.Response, error) {
		t.Error("API Key 不应发起额度查询或刷新")
		return mockQuotaResponse(500, ""), nil
	})
	accounts, err := w.Accounts()
	if err != nil || len(accounts) != 3 || accounts[0].AccountType != "api_key" {
		t.Fatal("账号列表应标注 API Key", err)
	}
	plan, _ := w.tokenRefreshPlan(cfg, time.Now())
	if len(plan.Accounts) != 3 || plan.Accounts[0].State != "skipped" || !strings.Contains(plan.Accounts[0].Message, "API Key") {
		t.Fatal("API Key 必须跳过令牌刷新", plan)
	}
	w.quotaCycle(context.Background(), cfg, time.Now())
	row := w.Status().QuotaGuard.Accounts[0]
	if !row.Paused || row.ErrorKind != "api_key" || row.Failures != 0 || len(w.history.QuotaIncidents) != 0 {
		t.Fatal("原有规则应继续保护且不触发告警", row)
	}
	if _, err := w.Run("schedule:test"); err != nil || strings.Join(models, ",") != "oauth,old" {
		t.Fatal("应只预热 OAuth 和未声明类型的旧账号", err, models)
	}
	job, _, err := w.startRun("manual", runRequest{AuthIDs: []string{"key"}})
	if err != nil {
		t.Fatal(err)
	}
	<-job.done
	if !errors.Is(job.err, errInvalidRun) || len(models) != 2 {
		t.Fatal("指定 API Key 不能绕过账号筛选", job.err)
	}
}
