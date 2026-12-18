package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func modelTestCall(w *warmer, body string) managementResponse {
	return w.handleManagement(managementRequest{Method: "POST", Path: managementBase + "/test-model", Body: []byte(body)})
}

func TestModelTestPinsAccountAndProtectsQuota(t *testing.T) {
	w, cfg := quotaFixture(t)
	w.cfg.WarmupQuotaCheck = false
	mockQuotaAccounts(w, []authEntry{
		{ID: "a", AuthIndex: "index-a", Name: "same.json", Provider: "codex", Unavailable: true},
		{ID: "b", AuthIndex: "index-b", Name: "same.json", Provider: "codex"},
		{ID: "off", Provider: "codex", Disabled: true},
		{ID: "other", Provider: "claude"},
	})
	cacheMockQuotaConnection(t, cfg, "test-model-management")
	calls := 0
	mockQuotaClient(t, func(req *http.Request) (*http.Response, error) {
		calls++
		var data map[string]string
		if req.Method != "POST" || req.URL.String() != "http://mock-cpa/v8/management/credentials/verify" ||
			req.Header.Get("Authorization") != "Bearer test-model-management" || json.NewDecoder(req.Body).Decode(&data) != nil ||
			len(data) != 3 || data["name"] != "a" || data["auth_index"] != "index-a" || data["model"] != "custom/alias" {
			t.Error("验证应锁定实时账号 ID、索引和临时模型")
		}
		return mockQuotaResponse(200, `{"status":"ok","verified":true,"credential":{"id":"a","auth_index":"index-a","token":"secret-canary"}}`), nil
	})
	for _, body := range []string{
		`{}`, `null`, `{"auth_id":"b","model":" "}`, `{"auth_id":"a","model":"x","url":"other"}`,
		`{"auth_ids":["a"],"model":"x"}`, `{"auth_id":"b","model":"x"} {}`,
		`{"auth_id":"a","auth_index":"index-b","model":"x","confirm_quota":true}`,
		`{"auth_id":"off","model":"x"}`, `{"auth_id":"other","model":"x"}`, `{"auth_id":"missing","model":"x"}`,
	} {
		if got := modelTestCall(w, body); got.StatusCode != 400 && got.StatusCode != 409 {
			t.Errorf("未拒绝无效请求 %q", body)
		}
	}
	noConfirm := `{"auth_id":"a","auth_index":"index-a","model":"custom/alias"}`
	if resp := modelTestCall(w, noConfirm); resp.StatusCode != 409 || !strings.Contains(string(resp.Body), "quota_confirmation_required") || calls != 0 {
		t.Fatal("额度未确认时应要求明确确认，即使预热设置跳过保护")
	}
	resp := modelTestCall(w, `{"auth_id":"a","auth_index":"index-a","model":" custom/alias ","confirm_quota":true}`)
	var r result
	if resp.StatusCode != 200 || json.Unmarshal(resp.Body, &r) != nil || !r.Success || r.StatusCode != 200 || calls != 1 {
		t.Fatalf("单次验证失败：%s", resp.Body)
	}
	if modelTestCall(w, noConfirm).StatusCode != 409 || calls != 1 {
		t.Fatal("确认只能用于当次请求")
	}
	h := w.Status().History
	if h.LastProgress != nil || len(h.LastResults) != 0 || w.cfg.Model != cfg.Model || len(h.Logs) != 1 || h.Logs[0].Event != "model.test" {
		t.Fatal("模型测试仅应添加独立日志")
	}
	history, _ := json.Marshal(h)
	for _, sensitive := range []string{"secret-canary", "test-model-management"} {
		if strings.Contains(string(resp.Body)+string(history), sensitive) {
			t.Fatal("凭证不应出现在响应或历史中")
		}
	}
}

func TestModelVerificationReceipts(t *testing.T) {
	conn := managementConnection{URL: "http://mock-cpa", Key: "mock"}
	auth := authEntry{ID: "b", AuthIndex: "index-b"}
	for _, tc := range []struct {
		status    int
		raw, kind string
	}{
		{200, `{"status":"ok","verified":true}`, ""},
		{200, `{"status":"ok","verified":false}`, "uncertain"},
		{200, `{"verified":true}`, "uncertain"},
		{200, `{"status":"ok","verified":true,"credential":{"id":"a"}}`, "uncertain"},
		{200, `{"status":"ok","verified":true,"credential":{"auth_index":"index-a"}}`, "uncertain"},
		{200, "not json", "uncertain"},
		{401, `{"error":"secret-canary"}`, "management_auth"},
		{401, `{"status":"error","verified":false,"error":"secret-canary"}`, "authorization"},
		{403, `{"status":"error","verified":false}`, "forbidden"},
		{404, `{"error":"auth file not found"}`, "account_missing"},
		{404, "404 page not found", "unsupported"},
		{404, `{"status":"error","verified":false,"error":"model not found"}`, "model"},
		{502, `{"status":"error","verified":false,"error":"proxy CONNECT returned status 503 secret-canary"}`, "proxy"},
		{409, `{"status":"error","verified":false,"error":"credential requires sign-in"}`, "authorization"},
		{429, `{"status":"error","verified":false,"error":"secret-canary"}`, "rate_limit"},
		{504, "", "uncertain"},
		{0, "", "uncertain"},
	} {
		calls := 0
		mockQuotaClient(t, func(req *http.Request) (*http.Response, error) {
			calls++
			if tc.status == 0 {
				return nil, errors.New("secret-canary")
			}
			return mockQuotaResponse(tc.status, tc.raw), nil
		})
		r := verifyModel(conn, auth, "manual-model")
		if calls != 1 || r.StatusCode != tc.status || r.Success != (tc.kind == "") || r.ErrorKind != tc.kind || (r.Error == "") != r.Success || strings.Contains(r.Error, "secret-canary") {
			t.Errorf("HTTP %d，期望 %q，得到 %+v", tc.status, tc.kind, r)
		}
	}
}

func TestModelTestBlocksDuplicateAndRequiresConnection(t *testing.T) {
	w, cfg := quotaFixture(t)
	mockQuotaAccounts(w, []authEntry{{ID: "b", Provider: "codex"}})
	const body = `{"auth_id":"b","model":"test"}`
	if modelTestCall(w, body).StatusCode != 409 {
		t.Fatal("缺少缓存连接时不能发送")
	}
	cacheMockQuotaConnection(t, cfg, "mock")
	started, release := make(chan struct{}), make(chan struct{})
	mockQuotaClient(t, func(*http.Request) (*http.Response, error) {
		close(started)
		<-release
		return mockQuotaResponse(200, `{"status":"ok","verified":true}`), nil
	})
	done := make(chan managementResponse, 1)
	go func() { done <- modelTestCall(w, body) }()
	select {
	case <-started:
	case resp := <-done:
		t.Fatalf("未发起验证：%s", resp.Body)
	}
	duplicate := modelTestCall(w, body)
	close(release)
	if duplicate.StatusCode != 409 || (<-done).StatusCode != 200 {
		t.Fatal("同一账号仅允许一个在途测试")
	}
	w.Stop()
	if modelTestCall(w, body).StatusCode != 409 {
		t.Fatal("停用后不得再执行测试")
	}
}
