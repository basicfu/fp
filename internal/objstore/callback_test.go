package objstore_test

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/basicfu/fp/internal/objstore"
	"github.com/basicfu/fp/internal/testsupport"
)

func TestCallbackVerify(t *testing.T) {
	s := testsupport.NewOSSCallbackSigner(t)
	v := objstore.NewCallbackVerifier(s)
	ctx := context.Background()
	body := []byte("id=1&size=5&object=avatar%2Ftmp%2Fx")
	req := func(target, toSign string) *http.Request {
		r := httptest.NewRequest("POST", target, nil)
		s.Sign(r, toSign, body)
		return r
	}
	for target, toSign := range map[string]string{
		"/api/account/avatar/callback":       "/api/account/avatar/callback",
		"/a%20b/cb?x=%31&y":                  "/a b/cb?x=%31&y", // 路径解码、查询串原样
		"https://api.x.com/%E4%B8%AD?k=a%2B": "/中?k=a%2B",
	} {
		if u, err := v.Verify(ctx, req(target, toSign), body); err != nil || u != testsupport.OSSPubKeyURL {
			t.Errorf("%s: %s %v", target, u, err)
		}
	}
	if n := s.Fetches.Load(); n != 1 {
		t.Errorf("公钥应缓存，取了 %d 次", n)
	}

	if _, err := v.Verify(ctx, req("/cb", "/cb"), []byte("id=2&size=5")); err == nil {
		t.Error("篡改 body 应被拒")
	}
	if _, err := v.Verify(ctx, req("/cb2", "/cb"), body); err == nil {
		t.Error("换路径应被拒")
	}
	// 别人的密钥签的。
	r := httptest.NewRequest("POST", "/cb", nil)
	testsupport.NewOSSCallbackSigner(t).Sign(r, "/cb", body)
	if _, err := v.Verify(ctx, r, body); err == nil {
		t.Error("别的密钥签的应被拒")
	}
	for _, sig := range []string{"", "!!", base64.StdEncoding.EncodeToString([]byte("short")), base64.StdEncoding.EncodeToString([]byte(strings.Repeat("\xff", 64)))} {
		r := req("/cb", "/cb")
		r.Header.Set("Authorization", sig)
		if _, err := v.Verify(ctx, r, body); err == nil {
			t.Errorf("签名 %q 应被拒", sig)
		}
	}
}

// 公钥地址由请求方填：不在白名单的一个都不许去取，否则攻击者给自己的公钥就能通过。
func TestCallbackRejectsForeignPubKeyURL(t *testing.T) {
	s := testsupport.NewOSSCallbackSigner(t)
	v := objstore.NewCallbackVerifier(s)
	body := []byte("id=1")
	for _, u := range []string{
		"", "https://evil.com/k.pem", "http://gosspublic.alicdn.com.evil.com/k.pem", "https://gosspublic.alicdn.com@evil.com/k.pem",
		"https://evil@gosspublic.alicdn.com/k.pem", "https://gosspublic.alicdn.com:8443/k.pem", "ftp://gosspublic.alicdn.com/k.pem",
		"https://evil.com/?https://gosspublic.alicdn.com/", "https://gosspublic.alicdn.com", "https://gosspublic.alicdn.com/k.pem?x=1",
	} {
		r := httptest.NewRequest("POST", "/cb", nil)
		s.Sign(r, "/cb", body)
		r.Header.Set("x-oss-pub-key-url", base64.StdEncoding.EncodeToString([]byte(u)))
		if _, err := v.Verify(context.Background(), r, body); err == nil {
			t.Errorf("%q 应被拒", u)
		}
	}
	if n := s.Fetches.Load(); n != 0 {
		t.Fatalf("不该外连，连了 %d 次", n)
	}
	// http 的也认，但改走 https 取。
	r := httptest.NewRequest("POST", "/cb", nil)
	s.Sign(r, "/cb", body)
	r.Header.Set("x-oss-pub-key-url", base64.StdEncoding.EncodeToString([]byte("http://gosspublic.alicdn.com/callback_pub_key_v1.pem")))
	if _, err := v.Verify(context.Background(), r, body); err != nil || s.LastURL.Load() != testsupport.OSSPubKeyURL {
		t.Fatalf("http 公钥地址: %v %v", err, s.LastURL.Load())
	}
}

func TestCallbackPubKeyLimits(t *testing.T) {
	s := testsupport.NewOSSCallbackSigner(t)
	for name, resp := range map[string]func() *http.Response{
		"过大":     func() *http.Response { return httpResp(200, strings.Repeat("a", 100<<10)) },
		"404":    func() *http.Response { return httpResp(404, "x") },
		"跳转":     func() *http.Response { r := httpResp(302, ""); r.Header.Set("Location", "https://evil.com/"); return r },
		"不是 PEM": func() *http.Response { return httpResp(200, "nope") },
	} {
		n := 0
		v := objstore.NewCallbackVerifier(rt(func(r *http.Request) (*http.Response, error) { n++; o := resp(); o.Request = r; return o, nil }))
		r := httptest.NewRequest("POST", "/cb", nil)
		s.Sign(r, "/cb", nil)
		if _, err := v.Verify(context.Background(), r, nil); err == nil || n != 1 {
			t.Errorf("%s: err=%v 请求 %d 次", name, err, n)
		}
	}
}

type rt func(*http.Request) (*http.Response, error)

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func httpResp(status int, body string) *http.Response {
	w := httptest.NewRecorder()
	w.WriteHeader(status)
	_, _ = w.WriteString(body)
	return w.Result()
}
