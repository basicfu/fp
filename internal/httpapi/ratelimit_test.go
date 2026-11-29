package httpapi_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type rateTier struct {
	Window string `json:"window"`
	Limit  int64  `json:"limit"`
}
type rateRules struct {
	Seq   int64 `json:"seq"`
	Rules []struct {
		Key      string     `json:"key"`
		Executor string     `json:"executor"`
		Defaults []rateTier `json:"defaults"`
		Tiers    []rateTier `json:"tiers"`
	} `json:"rules"`
}

func (r rateRules) find(key string) (tiers []rateTier, ok bool) {
	for _, x := range r.Rules {
		if x.Key == key {
			return x.Tiers, true
		}
	}
	return nil, false
}

func TestRateLimitsRoundTrip(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	appID := createTestApp(t, deps)
	url := "/admin/api/applications/" + appID + "/rate-limits"
	get := func() (out rateRules) {
		rec := do(t, h, token, http.MethodGet, url, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %d %s", rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), `"tiers":null`) {
			t.Fatal("tiers 不能是 null")
		}
		decode(t, rec, &out)
		return out
	}
	// 原文里别的键、注释、不认识的规则都要原样留下。
	const raw = "# 头注\nfee: 1 # 费率\nrate_limits:\n  custom_rule: [{window: 1h, limit: 9}] # 自定义\n\n# 尾键\nz: 2\n"
	id := uuid.MustParse(appID)
	if _, err := deps.Configs.Save(context.Background(), id, "DEFAULT", raw, false); err != nil {
		t.Fatal(err)
	}
	cur := get()
	if _, ok := cur.find("pwd_fail.account"); !ok || cur.Seq != 1 {
		t.Fatalf("%+v", cur)
	}
	if _, ok := cur.find("call.account"); ok {
		t.Fatal("非 kkdesk 应用不该显示 kkdesk 的规则")
	}

	put := func(body string) (int, string) {
		rec := do(t, h, token, http.MethodPut, url, body)
		return rec.Code, rec.Body.String()
	}
	if code, body := put(`{"seq":1,"rules":{"sms_send.ip":[{"window":"1h","limit":30},{"window":"1d","limit":90}]}}`); code != http.StatusOK {
		t.Fatalf("PUT %d %s", code, body)
	}
	got := get()
	if ts, _ := got.find("sms_send.ip"); len(ts) != 2 || ts[0] != (rateTier{"1h", 30}) || got.Seq != 2 {
		t.Fatalf("%+v", got)
	}
	cfg, _ := deps.Configs.Current(context.Background(), id, "DEFAULT")
	for _, want := range []string{"# 头注\nfee: 1 # 费率\n", "custom_rule: [{window: 1h, limit: 9}] # 自定义", "\n# 尾键\nz: 2\n"} {
		if !strings.Contains(cfg.Value, want) {
			t.Fatalf("丢了 %q:\n%s", want, cfg.Value)
		}
	}

	if code, _ := put(`{"seq":1,"rules":{"sms_send.ip":[]}}`); code != http.StatusConflict {
		t.Fatalf("旧版本号应冲突, got %d", code)
	}
	for name, body := range map[string]string{
		"未知规则":  `{"seq":2,"rules":{"nope":[{"window":"1h","limit":1}]}}`,
		"窗口不递增": `{"seq":2,"rules":{"sms_send.ip":[{"window":"1d","limit":1},{"window":"1h","limit":2}]}}`,
		"次数不递增": `{"seq":2,"rules":{"sms_send.ip":[{"window":"1h","limit":5},{"window":"1d","limit":5}]}}`,
		"次数为零":  `{"seq":2,"rules":{"sms_send.ip":[{"window":"1h","limit":0}]}}`,
		"四档":    `{"seq":2,"rules":{"sms_send.ip":[{"window":"1s","limit":1},{"window":"2s","limit":2},{"window":"3s","limit":3},{"window":"4s","limit":4}]}}`,
	} {
		if code, b := put(body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, b)
		}
	}
	// 恢复默认。
	if code, b := put(`{"seq":2,"rules":{"sms_send.ip":[]}}`); code != http.StatusOK {
		t.Fatalf("%d %s", code, b)
	}
	if ts, _ := get().find("sms_send.ip"); len(ts) != 0 {
		t.Fatalf("%v", ts)
	}
}

// 已经在用 kkdesk 规则的应用能看到并编辑它们。
func TestRateLimitsShowsKKDeskCatalog(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	appID := createTestApp(t, deps)
	if _, err := deps.Configs.Save(context.Background(), uuid.MustParse(appID), "DEFAULT",
		"rate_limits: {log_report_user: [{window: 1d, limit: 10}]}\n", false); err != nil {
		t.Fatal(err)
	}
	rec := do(t, h, token, http.MethodGet, "/admin/api/applications/"+appID+"/rate-limits", "")
	var got rateRules
	decode(t, rec, &got)
	if ts, ok := got.find("remote_cmd.host"); !ok || len(ts) != 0 {
		t.Fatal("应显示被控端本地规则")
	}
	if ts, _ := got.find("log_report_user"); len(ts) != 1 {
		t.Fatalf("%v", ts)
	}
}

func TestConfigSaveOptimisticLock(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	url := "/admin/api/applications/" + createTestApp(t, deps) + "/config"
	for _, c := range []struct {
		body string
		code int
	}{
		{`{"type":"DEFAULT","push":false,"value":"a: 1\n","seq":0}`, 200},
		{`{"type":"DEFAULT","push":false,"value":"a: 2\n","seq":0}`, 409},
		{`{"type":"DEFAULT","push":false,"value":"a: 3\n"}`, 200},
		{`{"type":"DEFAULT","push":false,"value":"a: 4\n","seq":2}`, 200},
	} {
		if rec := do(t, h, token, http.MethodPut, url, c.body); rec.Code != c.code {
			t.Fatalf("%s: %d %s", c.body, rec.Code, rec.Body)
		}
	}
}
