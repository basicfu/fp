package objstore

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rsa"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const (
	pubKeyHost    = "gosspublic.alicdn.com"
	pubKeyTimeout = 2 * time.Second // 回调总共只有 5 秒
	pubKeyMaxSize = 8 << 10
	pubKeyTTL     = 24 * time.Hour
	// pubKeyCacheMax：路径由请求方填，不设上限就能被用来撑内存。
	pubKeyCacheMax = 16
)

// CallbackVerifier 校验 OSS 上传回调的签名。
//
// 验签通过只说明"这是某个阿里云用户的 OSS 发的"：任何人都能在自己的桶上配同样的回调地址与内容，
// 签名一样合法。所以回调里的大小、桶、对象名一律不能当证据。
type CallbackVerifier struct {
	client *http.Client

	mu   sync.Mutex
	keys map[string]cachedKey
}

type cachedKey struct {
	pub *rsa.PublicKey
	exp time.Time
}

// NewCallbackVerifier 构造 CallbackVerifier。rt 为 nil 用默认传输，测试里换成假的公钥服务。
func NewCallbackVerifier(rt http.RoundTripper) *CallbackVerifier {
	return &CallbackVerifier{
		client: &http.Client{Transport: rt, Timeout: pubKeyTimeout,
			// 跳转会绕过域名限制。
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		keys: map[string]cachedKey{},
	}
}

// Verify 校验 r 的回调签名，body 是已读出的请求体。返回公钥地址供日志。
func (v *CallbackVerifier) Verify(ctx context.Context, r *http.Request, body []byte) (keyURL string, err error) {
	raw, err := base64.StdEncoding.DecodeString(r.Header.Get("x-oss-pub-key-url"))
	if err != nil || len(raw) == 0 {
		return "", errors.New("没有 x-oss-pub-key-url 或不是 base64")
	}
	keyURL = string(raw)
	u, err := checkPubKeyURL(keyURL)
	if err != nil {
		return keyURL, err
	}
	sig, err := base64.StdEncoding.DecodeString(r.Header.Get("Authorization"))
	if err != nil || len(sig) == 0 {
		return keyURL, errors.New("没有 Authorization 或不是 base64")
	}
	pub, err := v.key(ctx, u)
	if err != nil {
		return keyURL, fmt.Errorf("取公钥: %w", err)
	}
	toSign := r.URL.Path // 已经是 url_decode 之后的
	if r.URL.RawQuery != "" {
		toSign += "?" + r.URL.RawQuery
	}
	sum := md5.Sum(append([]byte(toSign+"\n"), body...))
	if !verifyPKCS1v15MD5(pub, sum[:], sig) {
		return keyURL, errors.New("签名不符")
	}
	return keyURL, nil
}

// checkPubKeyURL 除了域名还拒掉端口、用户名、查询串：它们都能让同一把公钥变出无数个地址，绕过缓存反复外连。
func checkPubKeyURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host != pubKeyHost ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || len(u.Path) < 2 {
		return nil, errors.New("公钥地址不在 " + pubKeyHost)
	}
	// 一律走 https：OSS 给的可能是 http 地址，明文取公钥等于谁在路上谁就能签。
	u.Scheme = "https"
	return u, nil
}

func (v *CallbackVerifier) key(ctx context.Context, u *url.URL) (*rsa.PublicKey, error) {
	addr, now := u.String(), time.Now()
	v.mu.Lock()
	c, ok := v.keys[addr]
	v.mu.Unlock()
	if ok && now.Before(c.exp) {
		return c.pub, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return nil, err
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, pubKeyMaxSize+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > pubKeyMaxSize {
		return nil, errors.New("公钥文件过大")
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("公钥不是 PEM")
	}
	k, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	pub, ok := k.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("公钥不是 RSA")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.keys) >= pubKeyCacheMax {
		clear(v.keys)
	}
	v.keys[addr] = cachedKey{pub: pub, exp: now.Add(pubKeyTTL)}
	return pub, nil
}

// md5Prefix 是 DigestInfo 里 MD5 的 ASN.1 前缀（RFC 8017 9.2）。
var md5Prefix = []byte{0x30, 0x20, 0x30, 0x0c, 0x06, 0x08, 0x2a, 0x86, 0x48, 0x86, 0xf7, 0x0d, 0x02, 0x05, 0x05, 0x00, 0x04, 0x10}

// verifyPKCS1v15MD5 不用 rsa.VerifyPKCS1v15：OSS 的回调公钥是 512 位，Go 1.24 起标准库拒绝 1024 位以下的密钥；
// 放开要动 GODEBUG，会连累整个进程。这里只是公钥运算，拼出唯一合法的填充整段比对，不解析填充。
func verifyPKCS1v15MD5(pub *rsa.PublicKey, sum, sig []byte) bool {
	k := (pub.N.BitLen() + 7) / 8
	digest := append(bytes.Clone(md5Prefix), sum...)
	s := new(big.Int).SetBytes(sig)
	if len(sig) != k || k < len(digest)+11 || pub.E < 3 || s.Cmp(pub.N) >= 0 {
		return false
	}
	want := make([]byte, 2, k)
	want[1] = 1
	want = append(want, bytes.Repeat([]byte{0xff}, k-len(digest)-3)...)
	want = append(append(want, 0), digest...)
	got := new(big.Int).Exp(s, big.NewInt(int64(pub.E)), pub.N).FillBytes(make([]byte, k))
	return subtle.ConstantTimeCompare(got, want) == 1
}
