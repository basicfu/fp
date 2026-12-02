package accountapi_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/basicfu/fp/internal/service"
	"github.com/basicfu/fp/sdk/resp"
)

type ticket struct {
	ID        string            `json:"id"`
	URL       string            `json:"url"`
	Fields    map[string]string `json:"fields"`
	MaxBytes  int64             `json:"max_bytes"`
	ExpiresAt int64             `json:"expires_at"`
}

func signBody(size int, typ string) string { return fmt.Sprintf(`{"size":%d,"type":%q}`, size, typ) }

func (e *env) signAvatar(t *testing.T, tok string, size int, typ string) ticket {
	t.Helper()
	w := e.do(t, "POST", "/avatar/sign", signBody(size, typ), withToken(tok))
	wantOK(t, w)
	var tk ticket
	if err := json.Unmarshal(w.Body.Bytes(), &tk); err != nil {
		t.Fatal(err)
	}
	return tk
}

const callbackURLPath = "/api/account/avatar/callback"

// ossVars 是 OSS 填进 callbackBody 的值，默认是一次正常上传。
type ossVars struct {
	bucket, object, size, mime, w, h, fmt string
}

func okVars(tk ticket, size int) ossVars {
	return ossVars{bucket: "memory", object: tk.Fields["key"], size: strconv.Itoa(size), mime: tk.Fields["x-oss-content-type"], w: "64", h: "64", fmt: "png"}
}

// callback 冒充 OSS 回调：把票据里 callbackBody 的占位符填上再签名。
func (e *env) callback(t *testing.T, tk ticket, v ossVars, mods ...func(r *http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := base64.StdEncoding.DecodeString(tk.Fields["callback"])
	var cb struct{ CallbackURL, CallbackBody string }
	if err := json.Unmarshal(raw, &cb); err != nil {
		t.Fatal(err)
	}
	if cb.CallbackURL != "https://"+testHost+callbackURLPath {
		t.Fatalf("callbackUrl = %s", cb.CallbackURL)
	}
	q := url.QueryEscape
	body := strings.NewReplacer("${bucket}", q(v.bucket), "${object}", q(v.object), "${size}", v.size, "${mimeType}", q(v.mime),
		"${imageInfo.width}", v.w, "${imageInfo.height}", v.h, "${imageInfo.format}", v.fmt).Replace(cb.CallbackBody)
	return e.rawCallback(t, body, mods...)
}

func (e *env) rawCallback(t *testing.T, body string, mods ...func(r *http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("POST", callbackURLPath, strings.NewReader(body))
	r.Host = testHost
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	e.oss.Sign(r, callbackURLPath, []byte(body))
	for _, m := range mods {
		m(r)
	}
	// 同 httpapi 的装法：验签要用完整路径，挂载去掉前缀、响应外面那层中间件都不能影响它。
	mux := chi.NewRouter()
	mux.Mount("/api/account", e.h)
	w := httptest.NewRecorder()
	resp.Middleware(mux, resp.Options{}).ServeHTTP(w, r)
	if cl := w.Header().Get("Content-Length"); r.Host == testHost && cl != strconv.Itoa(w.Body.Len()) {
		t.Fatalf("Content-Length = %q, 响应 %d 字节", cl, w.Body.Len())
	}
	return w
}

func (e *env) avatarOf(t *testing.T, id uuid.UUID) (url, hash string) {
	t.Helper()
	p, err := e.users.GetProfile(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return p.AvatarURL, p.User.AvatarHash
}

func (e *env) uploadStatus(t *testing.T, id string) string {
	t.Helper()
	var st string
	if err := e.pool.QueryRow(context.Background(), `SELECT status FROM avatar_upload WHERE id = $1`, id).Scan(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

func wantCallback(t *testing.T, w *httptest.ResponseRecorder, status int, want string) {
	t.Helper()
	if w.Code != status || w.Body.String() != want {
		t.Fatalf("回调: %d %s, want %d %s", w.Code, w.Body, status, want)
	}
}

var nanoKeyRe = regexp.MustCompile(`^avatar/[0-9A-Za-z]{21}\.(jpg|png|webp)$`)

func TestAvatarSign(t *testing.T) {
	e := newEnv(t)
	_, _, tok := e.loggedIn(t)
	tk := e.signAvatar(t, tok, 1<<20, "image/jpeg")
	if len(tk.ID) != 32 || tk.MaxBytes != 1<<20 || !nanoKeyRe.MatchString(tk.Fields["key"]) || !strings.HasSuffix(tk.Fields["key"], ".jpg") ||
		tk.Fields["x-oss-content-type"] != "image/jpeg" || tk.Fields["x-oss-object-acl"] != "default" ||
		tk.Fields["x-oss-forbid-overwrite"] != "true" || tk.Fields["x-oss-signature"] == "" {
		t.Fatalf("票据: %+v", tk)
	}
	if left := time.Until(time.UnixMilli(tk.ExpiresAt)); left < 14*time.Minute || left > 15*time.Minute {
		t.Fatalf("有效期 %s", left)
	}
	raw, _ := base64.StdEncoding.DecodeString(tk.Fields["callback"])
	if !strings.Contains(string(raw), `"callbackBody":"kind=avatar&id=`+tk.ID+`&bucket=${bucket}&object=${object}&size=${size}&mime=${mimeType}&w=${imageInfo.width}&h=${imageInfo.height}&fmt=${imageInfo.format}"`) {
		t.Fatalf("callback = %s", raw)
	}
	if st := e.uploadStatus(t, tk.ID); st != "pending" {
		t.Fatalf("登记状态 %s", st)
	}
	// 直传到正式 key，不再预登记待删。
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM object_gc`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("object_gc 有 %d 行 %v", n, err)
	}
	for typ, ext := range map[string]string{"image/png": ".png", "image/webp": ".webp"} {
		if k := e.signAvatar(t, tok, 10, typ).Fields["key"]; !nanoKeyRe.MatchString(k) || !strings.HasSuffix(k, ext) {
			t.Fatalf("%s: %s", typ, k)
		}
	}

	wantErr(t, e.do(t, "POST", "/avatar/sign", signBody(1<<20+1, "image/png"), withToken(tok)), 413, "avatar_too_large", "最大上传图片 1M")
	wantErr(t, e.do(t, "POST", "/avatar/sign", signBody(0, "image/png"), withToken(tok)), 400, "bad_request", "")
	wantErr(t, e.do(t, "POST", "/avatar/sign", signBody(-1, "image/png"), withToken(tok)), 400, "bad_request", "")
	for _, typ := range []string{"image/gif", "image/svg+xml", "", "IMAGE/PNG"} {
		wantErr(t, e.do(t, "POST", "/avatar/sign", signBody(10, typ), withToken(tok)), 400, "avatar_invalid", "只支持 JPEG、PNG、WebP 图片")
	}
	wantErr(t, e.do(t, "POST", "/avatar/sign", `{"size":"x"}`, withToken(tok)), 400, "bad_request", "")
	wantErr(t, e.do(t, "POST", "/avatar/sign", signBody(10, "image/png")), 401, "unauthorized", "")
	wantErr(t, e.do(t, "POST", "/avatar/sign", signBody(10, "image/png"), withToken(tok), noDevice()), 400, "version_too_low", "")
}

// key 的随机部分只出自 62 个字符、各字符都出现、分布大致均匀（拒绝采样没有偏向前几个字符）。
func TestAvatarKeyCharset(t *testing.T) {
	e := newEnv(t)
	_, _, tok := e.loggedIn(t)
	count := map[rune]int{}
	seen := map[string]bool{}
	for range 25 {
		k := e.signAvatar(t, tok, 10, "image/png").Fields["key"]
		if !nanoKeyRe.MatchString(k) || seen[k] {
			t.Fatalf("key %s", k)
		}
		seen[k] = true
		for _, c := range strings.TrimSuffix(strings.TrimPrefix(k, "avatar/"), ".png") {
			count[c]++
		}
	}
	if len(count) < 50 {
		t.Fatalf("525 个字符只出现了 %d 种", len(count))
	}
}

func TestAvatarCallback(t *testing.T) {
	e := newEnv(t)
	id, _, tok := e.loggedIn(t)
	old := e.signAvatar(t, tok, 100, "image/png")
	wantCallback(t, e.callback(t, old, okVars(old, 100)), 200, `{"ok":true,"result":{"avatar":"https://memory.test/`+old.Fields["key"]+`"}}`)
	avatar, hash := e.avatarOf(t, id)
	if avatar != "https://memory.test/"+old.Fields["key"] || len(hash) != 32 || !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(hash) {
		t.Fatalf("头像 %s %s", avatar, hash)
	}
	// 老客户端按 hash 取：302 到新地址。
	if w := e.do(t, "GET", "/avatar/"+hash, "", legacy(), noDevice()); w.Code != http.StatusFound || w.Header().Get("Location") != avatar {
		t.Fatalf("老路径: %d %v", w.Code, w.Header())
	}
	// 实际格式与申请不同：按 OSS 识别的格式登记。
	tk := e.signAvatar(t, tok, 100, "image/png")
	v := okVars(tk, 100)
	v.fmt = "JPEG"
	wantCallback(t, e.callback(t, tk, v), 200, `{"ok":true,"result":{"avatar":"https://memory.test/`+tk.Fields["key"]+`"}}`)
	var ct string
	if err := e.pool.QueryRow(context.Background(), `SELECT content_type FROM user_avatar WHERE user_id = $1`, id).Scan(&ct); err != nil || ct != "image/jpeg" {
		t.Fatalf("content_type %s %v", ct, err)
	}
	// 换下来的旧头像照原逻辑待删。
	var gc []string
	rows, _ := e.pool.Query(context.Background(), `SELECT key FROM object_gc`)
	for rows.Next() {
		var k string
		_ = rows.Scan(&k)
		gc = append(gc, k)
	}
	rows.Close()
	if len(gc) != 1 || gc[0] != old.Fields["key"] {
		t.Fatalf("object_gc = %v", gc)
	}
	if st := e.uploadStatus(t, tk.ID); st != "done" {
		t.Fatalf("状态 %s", st)
	}
}

// 同一 id 再回调：同一结果，不再登记一次（哈希不变、没有新的待删）。
func TestAvatarCallbackRepeated(t *testing.T) {
	e := newEnv(t)
	id, _, tok := e.loggedIn(t)
	tk := e.signAvatar(t, tok, 100, "image/png")
	want := `{"ok":true,"result":{"avatar":"https://memory.test/` + tk.Fields["key"] + `"}}`
	var wg sync.WaitGroup
	bodies := make([]string, 8)
	for i := range bodies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			bodies[i] = e.callback(t, tk, okVars(tk, 100)).Body.String()
		}()
	}
	wg.Wait()
	_, hash := e.avatarOf(t, id)
	for i, b := range bodies {
		if b != want {
			t.Fatalf("第 %d 个: %s", i, b)
		}
	}
	wantCallback(t, e.callback(t, tk, okVars(tk, 100)), 200, want)
	if _, h := e.avatarOf(t, id); h != hash {
		t.Fatal("重复回调又登记了一次")
	}
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM object_gc`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("重复登记会把自己换下来待删: %d %v", n, err)
	}
}

// 大小、格式不符：不登记，结论固定下来。
func TestAvatarCallbackMismatch(t *testing.T) {
	for _, c := range []struct {
		name string
		mod  func(*ossVars)
		want string
	}{
		{"超限", func(v *ossVars) { v.size = strconv.Itoa(1<<20 + 1) }, `{"code":"avatar_too_large","msg":"最大上传图片 1M","ok":false}`},
		{"空文件", func(v *ossVars) { v.size = "0" }, `{"code":"avatar_invalid","msg":"文件是空的，请重新选择","ok":false}`},
		{"GIF", func(v *ossVars) { v.fmt = "gif" }, `{"code":"avatar_invalid","msg":"只支持 JPEG、PNG、WebP 图片","ok":false}`},
		{"不是图片", func(v *ossVars) { v.fmt = "" }, `{"code":"avatar_invalid","msg":"只支持 JPEG、PNG、WebP 图片","ok":false}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			id, _, tok := e.loggedIn(t)
			tk := e.signAvatar(t, tok, 100, "image/png")
			v := okVars(tk, 100)
			c.mod(&v)
			wantCallback(t, e.callback(t, tk, v), 200, c.want)
			// 之后哪怕来一个正常的，结论也不变。
			wantCallback(t, e.callback(t, tk, okVars(tk, 100)), 200, c.want)
			if a, _ := e.avatarOf(t, id); a != "" || e.uploadStatus(t, tk.ID) != "rejected" {
				t.Fatalf("不该登记: %s", a)
			}
		})
	}
}

// 桶或 key 对不上：不是这张票据传的，回非 200、不落结论，真正的那次回调照常成功。
func TestAvatarCallbackOtherObject(t *testing.T) {
	for name, mod := range map[string]func(*ossVars){
		"别的桶":    func(v *ossVars) { v.bucket = "evil" },
		"别的 key": func(v *ossVars) { v.object = "avatar/other.png" },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id, _, tok := e.loggedIn(t)
			tk := e.signAvatar(t, tok, 100, "image/png")
			v := okVars(tk, 100)
			mod(&v)
			if w := e.callback(t, tk, v); w.Code != 404 {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			if a, _ := e.avatarOf(t, id); a != "" || e.uploadStatus(t, tk.ID) != "pending" {
				t.Fatal("不该落结论")
			}
			if w := e.callback(t, tk, okVars(tk, 100)); w.Code != 200 {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
		})
	}
}

// 验签不过、登记不在、别的应用：非 200，什么都不登记。
func TestAvatarCallbackRejected(t *testing.T) {
	e := newEnv(t)
	id, _, tok := e.loggedIn(t)
	tk := e.signAvatar(t, tok, 100, "image/png")
	v := okVars(tk, 100)
	for name, mod := range map[string]func(*http.Request){
		"没签名": func(r *http.Request) { r.Header.Del("Authorization") },
		"假公钥地址": func(r *http.Request) {
			r.Header.Set("x-oss-pub-key-url", base64.StdEncoding.EncodeToString([]byte("https://evil.com/k.pem")))
		},
		"篡改 body": func(r *http.Request) {
			r.Body = httptest.NewRequest("POST", "/", strings.NewReader("kind=avatar&id="+tk.ID+"&size=2")).Body
		},
	} {
		if w := e.callback(t, tk, v, mod); w.Code != 403 {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	n := e.oss.Fetches.Load()
	for _, body := range []string{"", "kind=avatar&id=abc", "kind=avatar&id=" + strings.Repeat("0", 32), "kind=forum&id=" + tk.ID} {
		if w := e.rawCallback(t, body); w.Code != 404 {
			t.Fatalf("%q: %d %s", body, w.Code, w.Body)
		}
	}
	if w := e.rawCallback(t, "kind=avatar&id="+tk.ID+"&x="+strings.Repeat("a", 9<<10)); w.Code != 400 {
		t.Fatalf("过大的 body: %d", w.Code)
	}
	if e.oss.Fetches.Load() != n {
		t.Fatal("登记不在时不该去取公钥")
	}
	if w := e.callback(t, tk, v, func(r *http.Request) { r.Host = "other.test.local" }); w.Code != 404 {
		t.Fatalf("没登记的域名: %d", w.Code)
	}
	ups := service.NewAvatarUploads(e.users, nil)
	if _, err := ups.Complete(context.Background(), uuid.New(), service.AvatarCallback{ID: tk.ID}); err != service.ErrUploadNotFound {
		t.Fatalf("别的应用: %v", err)
	}
	if a, _ := e.avatarOf(t, id); a != "" || e.uploadStatus(t, tk.ID) != "pending" {
		t.Fatal("没通过验签的回调不该改任何东西")
	}
	// 之后真回调照常成功。
	if w := e.callback(t, tk, v); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

// OSS 断开（请求 ctx 已取消）不影响登记。
func TestAvatarCallbackSurvivesDisconnect(t *testing.T) {
	e := newEnv(t)
	id, _, tok := e.loggedIn(t)
	tk := e.signAvatar(t, tok, 100, "image/png")
	ctx, cancel := context.WithCancel(context.Background())
	e.oss.OnFetch = cancel // 验签取公钥时断开，之后的登记还在请求的 ctx 上就会失败
	wantCallback(t, e.callback(t, tk, okVars(tk, 100), func(r *http.Request) { *r = *r.WithContext(ctx) }), 200,
		`{"ok":true,"result":{"avatar":"https://memory.test/`+tk.Fields["key"]+`"}}`)
	if a, _ := e.avatarOf(t, id); a == "" || ctx.Err() == nil {
		t.Fatal("断开后应照常登记")
	}
}

func TestAvatarLimitFollowsConfig(t *testing.T) {
	e := newEnvWith(t, false, service.WithAvatarMaxBytes(2<<20))
	_, _, tok := e.loggedIn(t)
	if tk := e.signAvatar(t, tok, 2<<20, "image/png"); tk.MaxBytes != 2<<20 {
		t.Fatalf("max_bytes = %d", tk.MaxBytes)
	}
	wantErr(t, e.do(t, "POST", "/avatar/sign", signBody(2<<20+1, "image/png"), withToken(tok)), 413, "avatar_too_large", "最大上传图片 2M")
	img := make([]byte, 2<<20+1)
	copy(img, pngHeader)
	for _, opts := range [][]reqOpt{{withToken(tok)}, {withToken(tok), legacy()}} {
		wantOK(t, e.doBytes(t, "PUT", "/avatar", img[:2<<20], opts...))
		wantErr(t, e.doBytes(t, "PUT", "/avatar", img, opts...), 413, "avatar_too_large", "最大上传图片 2M")
	}
}

func TestAvatarSignIsLimited(t *testing.T) {
	e := newLimitedEnv(t)
	_, _, tok := e.loggedIn(t)
	// 预检不过的不占额度。
	wantErr(t, e.do(t, "POST", "/avatar/sign", signBody(1<<30, "image/png"), withToken(tok)), 413, "avatar_too_large", "")
	for range 30 {
		e.signAvatar(t, tok, 10, "image/png")
	}
	wantErr(t, e.do(t, "POST", "/avatar/sign", signBody(10, "image/png"), withToken(tok)), 429, "rate_limited", "")
}
