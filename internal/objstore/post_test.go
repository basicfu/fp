package objstore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/signer"

	"github.com/basicfu/fp/internal/config"
)

// 用 SDK 的 V4 签名器签一个普通请求，拿它的待签串与签名对照我们的派生链：表单直传只是待签串不同。
func TestSignV4MatchesSDK(t *testing.T) {
	now := time.Date(2026, 12, 1, 23, 59, 58, 0, time.UTC)
	req, _ := http.NewRequest("PUT", "https://b.oss-cn-shanghai.aliyuncs.com/k", nil)
	sc := &signer.SigningContext{Product: oss.Ptr("oss"), Region: oss.Ptr("cn-shanghai"), Bucket: oss.Ptr("b"), Key: oss.Ptr("k"),
		Request: req, Credentials: &credentials.Credentials{AccessKeyID: "ak", AccessKeySecret: "s3cret"}, Time: now}
	if err := (&signer.SignerV4{}).Sign(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	_, want, _ := strings.Cut(req.Header.Get("Authorization"), "Signature=")
	if got := signV4("s3cret", "20261201", "cn-shanghai", sc.StringToSign); want == "" || got != want {
		t.Fatalf("signV4 = %s, SDK = %s", got, want)
	}
}

func TestSignPostForm(t *testing.T) {
	st, err := New(config.OSS{AccessKeyID: "AK", AccessKeySecret: "SK", Bucket: "kk", Endpoint: "https://oss-cn-shanghai-internal.aliyuncs.com/", FileURL: "https://cdn/"})
	if err != nil {
		t.Fatal(err)
	}
	// 用东八区的时钟：日期必须按 UTC 算。
	now := time.Date(2026, 12, 2, 7, 30, 0, 0, time.FixedZone("CST", 8*3600))
	f := st.SignPost(PostRequest{Key: "avatar/x.png", ContentType: "image/png", MaxBytes: 1 << 20, Now: now, Expires: now.Add(15 * time.Minute),
		Callback: Callback{URL: "https://api.x.com/cb", Body: "id=1&bucket=${bucket}"}})

	// 内网 endpoint、CDN 域名都不能出现在给客户端的表单地址里。
	if f.URL != "https://kk.oss-cn-shanghai.aliyuncs.com/" {
		t.Fatalf("URL = %s", f.URL)
	}
	cbRaw, _ := base64.StdEncoding.DecodeString(f.Fields["callback"])
	var cb map[string]any
	if err := json.Unmarshal(cbRaw, &cb); err != nil || cb["callbackUrl"] != "https://api.x.com/cb" || cb["callbackBody"] != "id=1&bucket=${bucket}" ||
		cb["callbackBodyType"] != "application/x-www-form-urlencoded" || cb["callbackSNI"] != true || strings.Contains(string(cbRaw), `\u`) {
		t.Fatalf("callback = %s %v", cbRaw, err)
	}
	const cred = "AK/20261201/cn-shanghai/oss/aliyun_v4_request"
	want := map[string]string{"key": "avatar/x.png", "callback": f.Fields["callback"], "success_action_status": "200",
		"x-oss-content-type": "image/png", "x-oss-object-acl": "default", "x-oss-forbid-overwrite": "true", "x-oss-signature-version": "OSS4-HMAC-SHA256",
		"x-oss-credential": cred, "x-oss-date": "20261201T233000Z", "policy": f.Fields["policy"],
		"x-oss-signature": signV4("SK", "20261201", "cn-shanghai", f.Fields["policy"])}
	if !reflect.DeepEqual(f.Fields, want) {
		t.Fatalf("fields = %v\nwant %v", f.Fields, want)
	}
	raw, _ := base64.StdEncoding.DecodeString(f.Fields["policy"])
	var p struct {
		Expiration string `json:"expiration"`
		Conditions []any  `json:"conditions"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	eq := func(k, v string) any { return []any{"eq", "$" + k, v} }
	wantConds := []any{map[string]any{"bucket": "kk"}, []any{"content-length-range", float64(1), float64(1 << 20)},
		eq("key", "avatar/x.png"), eq("callback", f.Fields["callback"]), eq("success_action_status", "200"),
		eq("x-oss-content-type", "image/png"), eq("x-oss-object-acl", "default"), eq("x-oss-signature-version", "OSS4-HMAC-SHA256"),
		eq("x-oss-credential", cred), eq("x-oss-date", "20261201T233000Z")}
	if p.Expiration != "2026-12-01T23:45:00.000Z" || !reflect.DeepEqual(p.Conditions, wantConds) {
		t.Fatalf("policy = %s", raw)
	}
}
