package testsupport

import (
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"sync/atomic"
	"testing"
)

// OSSCallbackSigner 冒充 OSS：按它的规则给回调请求签名，并作为 RoundTripper 提供公钥。
type OSSCallbackSigner struct {
	n, d *big.Int
	pem  []byte
	// Fetches 是公钥被取了几次，LastURL 是最后一次的地址。
	Fetches atomic.Int64
	LastURL atomic.Value
	// OnFetch 在给出公钥时调用，用来在验签之后、登记之前插入事件。
	OnFetch func()
}

// OSSPubKeyURL 是真 OSS 回调里的公钥地址。
const OSSPubKeyURL = "https://gosspublic.alicdn.com/callback_pub_key_v1.pem"

// NewOSSCallbackSigner 造一把 512 位密钥，与真 OSS 的公钥同样长——标准库既生成不了也验不了这么短的。
func NewOSSCallbackSigner(t testing.TB) *OSSCallbackSigner {
	t.Helper()
	e := big.NewInt(65537)
	for {
		p, err1 := rand.Prime(rand.Reader, 256)
		q, err2 := rand.Prime(rand.Reader, 256)
		if err1 != nil || err2 != nil {
			t.Fatal(err1, err2)
		}
		one := big.NewInt(1)
		n := new(big.Int).Mul(p, q)
		phi := new(big.Int).Mul(new(big.Int).Sub(p, one), new(big.Int).Sub(q, one))
		d := new(big.Int).ModInverse(e, phi)
		if d == nil || n.BitLen() != 512 {
			continue
		}
		der, err := x509.MarshalPKIXPublicKey(&rsa.PublicKey{N: n, E: 65537})
		if err != nil {
			t.Fatal(err)
		}
		return &OSSCallbackSigner{n: n, d: d, pem: pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})}
	}
}

// RoundTrip 对任何地址都给公钥：域名限制要靠被测代码自己守住。
func (s *OSSCallbackSigner) RoundTrip(r *http.Request) (*http.Response, error) {
	s.Fetches.Add(1)
	s.LastURL.Store(r.URL.String())
	if s.OnFetch != nil {
		s.OnFetch()
	}
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(s.pem)), Request: r}, nil
}

// Sign 给 r 加上签名头。pathQuery 是待签的 url_decode(path)[?query]。
func (s *OSSCallbackSigner) Sign(r *http.Request, pathQuery string, body []byte) {
	sum := md5.Sum(append([]byte(pathQuery+"\n"), body...))
	em := append([]byte{0, 1}, bytes.Repeat([]byte{0xff}, 64-3-34)...)
	em = append(em, 0, 0x30, 0x20, 0x30, 0x0c, 0x06, 0x08, 0x2a, 0x86, 0x48, 0x86, 0xf7, 0x0d, 0x02, 0x05, 0x05, 0x00, 0x04, 0x10)
	em = append(em, sum[:]...)
	sig := new(big.Int).Exp(new(big.Int).SetBytes(em), s.d, s.n).FillBytes(make([]byte, 64))
	r.Header.Set("Authorization", base64.StdEncoding.EncodeToString(sig))
	r.Header.Set("x-oss-pub-key-url", base64.StdEncoding.EncodeToString([]byte(OSSPubKeyURL)))
}
