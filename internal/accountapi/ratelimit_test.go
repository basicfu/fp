package accountapi_test

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

const badLogin = `{"type":"password","account":"nobody","password":"wrong123"}`

// 超限响应:老格式 429 + detail 放等待毫秒数;新格式 400 + data.retry_after_ms。文案是渲染好的。
func TestRateLimitedResponse(t *testing.T) {
	e := newLimitedEnv(t)
	for i := range 5 {
		if w := e.do(t, "POST", "/login", badLogin); w.Code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次: %d %s", i+1, w.Code, w.Body)
		}
	}
	const msg = "连续登录失败超过 5 次，请 15 分钟后重试"
	w := e.do(t, "POST", "/login", badLogin)
	m := decode(t, w)
	ms, _ := strconv.ParseInt(m["detail"].(string), 10, 64)
	if w.Code != http.StatusTooManyRequests || m["code"] != "rate_limited" || m["msg"] != msg || ms <= 0 {
		t.Fatalf("老格式: %d %v", w.Code, m)
	}
	code, v2 := doV2(t, e, "POST", "/login", withBody(badLogin))
	d, _ := v2["data"].(map[string]any)
	if code != http.StatusBadRequest || v2["code"] != "rate_limited" || v2["msg"] != msg {
		t.Fatalf("新格式: %d %v", code, v2)
	}
	if n, _ := d["retry_after_ms"].(float64); n <= 0 {
		t.Fatalf("retry_after_ms: %v", v2)
	}
}

// 滑块没过的请求不能烧掉受害号码的额度。
func TestCaptchaFailureDoesNotConsumeSendQuota(t *testing.T) {
	e := newLimitedEnv(t)
	phone := newPhone()
	for range 3 {
		wantErr(t, e.do(t, "POST", "/code", smsBody(phone, "bad")), 400, "captcha_failed", "")
	}
	wantOK(t, e.do(t, "POST", "/code", smsBody(phone, "ok")))
	wantErr(t, e.do(t, "POST", "/code", smsBody(phone, "ok")), 429, "rate_limited", "")
}

func TestDeleteAndQRAreLimited(t *testing.T) {
	e := newLimitedEnv(t)
	_, _, tok := e.loggedIn(t)
	for i := range 10 {
		if w := e.do(t, "GET", "/notify/qr", "", withToken(tok)); w.Code != http.StatusOK {
			t.Fatalf("第 %d 次: %d %s", i+1, w.Code, w.Body)
		}
	}
	wantErr(t, e.do(t, "GET", "/notify/qr", "", withToken(tok)), 429, "rate_limited", "")
}

func withBody(body string) reqOpt {
	return func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader(body)) }
}
