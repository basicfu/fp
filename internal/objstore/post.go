package objstore

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/basicfu/fp/internal/config"
)

const (
	algorithmV4 = "OSS4-HMAC-SHA256"
	requestV4   = "aliyun_v4_request"
)

// PostRequest 是一次表单直传的约束，全部写进 policy，客户端改一项签名就对不上。
type PostRequest struct {
	Key         string
	ContentType string
	MaxBytes    int64
	// Callback 是上传完成后 OSS 要回调的地址与内容。
	Callback Callback
	Now      time.Time
	Expires  time.Time
}

// PostForm 是签好的表单：客户端对 URL 发 multipart POST，Fields 原样带上、file 放最后。
// Fields 里有签名与 policy，不能写日志。
type PostForm struct {
	URL    string
	Fields map[string]string
}

// Callback 是 OSS 上传回调的参数。Body 里可以用 ${bucket}、${object}、${size} 等占位符。
type Callback struct {
	URL  string
	Body string
}

func (c Callback) encode() string {
	return base64.StdEncoding.EncodeToString(marshal(map[string]any{
		"callbackUrl":      c.URL,
		"callbackBody":     c.Body,
		"callbackBodyType": "application/x-www-form-urlencoded",
		// OSS 默认不发 SNI，https 回调地址在按域名分证书的网关上会握手失败。
		"callbackSNI": true,
	}))
}

// marshal 不转义 & < >：callbackBody 里全是 &，转成 & 虽合法，但不值得赌 OSS 的解析器。
func marshal(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v) // 只有字符串、数字与切片，不会失败
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// publicEndpoint 去掉 endpoint 里的 -internal：服务端走内网，但表单是给客户端的，内网域名它连不上。
func publicEndpoint(endpoint string) string {
	return strings.Replace(bareEndpoint(endpoint), "-internal.aliyuncs.com", ".aliyuncs.com", 1)
}

func signPost(cfg config.OSS, region string, req PostRequest) PostForm {
	now := req.Now.UTC()
	date, datetime := now.Format("20060102"), now.Format("20060102T150405Z")
	credential := strings.Join([]string{cfg.AccessKeyID, date, region, "oss", requestV4}, "/")
	fields := map[string]string{
		"key":                   req.Key,
		"callback":              req.Callback.encode(),
		"success_action_status": "200",
		"x-oss-content-type":    req.ContentType,
		// 锁成跟随桶：policy 没锁的表单域 OSS 照收（实测），不锁就能把自己的对象设成公共读写。
		"x-oss-object-acl":        "default",
		"x-oss-signature-version": algorithmV4,
		"x-oss-credential":        credential,
		"x-oss-date":              datetime,
		// 只放表单域、不进 policy：去掉它 OSS 照收（实测），代价只是覆盖自己这张票据的 key。
		"x-oss-forbid-overwrite": "true",
	}
	conds := []any{map[string]string{"bucket": cfg.Bucket}, []any{"content-length-range", 1, req.MaxBytes}}
	for _, k := range []string{"key", "callback", "success_action_status", "x-oss-content-type", "x-oss-object-acl",
		"x-oss-signature-version", "x-oss-credential", "x-oss-date"} {
		conds = append(conds, []any{"eq", "$" + k, fields[k]})
	}
	policy := base64.StdEncoding.EncodeToString(marshal(map[string]any{
		"expiration": req.Expires.UTC().Format("2006-01-02T15:04:05.000Z"),
		"conditions": conds,
	}))
	fields["policy"] = policy
	fields["x-oss-signature"] = signV4(cfg.AccessKeySecret, date, region, policy)
	return PostForm{URL: "https://" + cfg.Bucket + "." + publicEndpoint(cfg.Endpoint) + "/", Fields: fields}
}

// signV4 是 V4 的密钥派生链加最后一次签名。表单直传的待签串就是 base64 之后的 policy。
func signV4(secret, date, region, toSign string) string {
	key := []byte("aliyun_v4" + secret)
	for _, part := range []string{date, region, "oss", requestV4, toSign} {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(part))
		key = h.Sum(nil)
	}
	return hex.EncodeToString(key)
}
