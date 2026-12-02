package accountapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/basicfu/fp/internal/domain"
	"github.com/basicfu/fp/internal/service"
)

const (
	// avatarCallbackPath 是回调对外的完整路径，前缀同 httpapi.AccountPrefix。
	avatarCallbackPath = "/api/account/avatar/callback"
	// avatarCallbackWait：OSS 只等 5 秒，到点先回非 200，登记在后台接着做完。
	avatarCallbackWait    = 4 * time.Second
	maxAvatarCallbackBody = 8 << 10
)

type avatarSignReq struct {
	Size int64  `json:"size"`
	Type string `json:"type"`
}

type avatarSignResp struct {
	ID        string            `json:"id"`
	URL       string            `json:"url"`
	Fields    map[string]string `json:"fields"`
	MaxBytes  int64             `json:"max_bytes"`
	ExpiresAt int64             `json:"expires_at"`
	Token     string            `json:"token,omitempty"`
}

func (h *handler) handleAvatarSign(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	c, authed := h.requireUser(w, r)
	if !authed {
		return
	}
	if h.d.Avatars == nil {
		h.writeErr(w, "unavailable", msgServiceUnavailable)
		return
	}
	var req avatarSignReq
	if !decodeBody(w, r, &req, maxBody) {
		h.writeErr(w, "bad_request", "")
		return
	}
	// 客户端刚用这个域名调通了签名接口，OSS 回调它必然可达，回来时也靠它认应用。
	callback := "https://" + strings.ToLower(r.Host) + avatarCallbackPath
	t, err := h.d.Avatars.Sign(r.Context(), appOf(r), c.UserID, req.Size, req.Type, callback)
	if err != nil {
		h.usersErr(w, "avatar-sign", err)
		return
	}
	ok(w, avatarSignResp{ID: t.ID, URL: t.URL, Fields: t.Fields, MaxBytes: t.MaxBytes, ExpiresAt: t.ExpiresAt, Token: c.Rotated})
}

// callbackCodes 是确定不通过时回给客户端的码(OSS 把响应体原样转给它)。
var callbackCodes = map[string]string{
	domain.CodeAvatarTooLarge:  "avatar_too_large",
	domain.CodeAvatarInvalid:   "avatar_invalid",
	domain.CodeInvalidArgument: "bad_request",
	domain.CodeUserNotFound:    "not_found",
}

// handleAvatarCallback 是 OSS 的上传回调，没有登录态。验签只说明"是某个阿里云用户的 OSS 发的"，
// 所以还要按登记核对桶、key、大小、格式（见 service.AvatarUploads.Complete）。
//
// 确定的结论回 200（ok:true / ok:false）；验签不过、登记不存在、故障、没来得及处理完回非 200，
// OSS 会告诉客户端回调失败（203），客户端按失败提示、重新申请。
func (h *handler) handleAvatarCallback(w http.ResponseWriter, r *http.Request) {
	deadline := time.NewTimer(avatarCallbackWait)
	defer deadline.Stop()
	app := appOf(r)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAvatarCallbackBody))
	if err != nil {
		h.callbackFail(w, http.StatusBadRequest, "bad_request", "")
		return
	}
	form, _ := url.ParseQuery(string(body))
	num := func(k string) int64 { n, _ := strconv.ParseInt(form.Get(k), 10, 64); return n }
	cb := service.AvatarCallback{ID: form.Get("id"), Bucket: form.Get("bucket"), Object: form.Get("object"),
		Mime: form.Get("mime"), Format: strings.ToLower(form.Get("fmt")), Size: num("size"), Width: num("w"), Height: num("h")}
	log := slog.With("app", app.AppID, "id", cb.ID, "kind", form.Get("kind"), "bucket", cb.Bucket, "object", cb.Object,
		"size", form.Get("size"), "mime", cb.Mime, "w", form.Get("w"), "h", form.Get("h"), "fmt", form.Get("fmt"))
	if h.d.Avatars == nil || form.Get("kind") != "avatar" || !validHash(cb.ID) {
		log.Warn("accountapi: 头像回调没有有效的 id")
		h.callbackFail(w, http.StatusNotFound, "not_found", "上传登记不存在")
		return
	}
	// 先查登记再验签：验签可能要外连取公钥，不让不知道 id 的人随意触发。
	exists, err := h.d.Avatars.Exists(r.Context(), app.ID, cb.ID)
	switch {
	case err != nil:
		log.Error("accountapi: 头像回调查登记失败", "err", err)
		h.callbackFail(w, http.StatusServiceUnavailable, "unavailable", "")
		return
	case !exists:
		log.Warn("accountapi: 头像回调的登记不存在")
		h.callbackFail(w, http.StatusNotFound, "not_found", "上传登记不存在")
		return
	}
	keyURL, err := h.verifier.Verify(r.Context(), r, body)
	if err != nil {
		log.Warn("accountapi: 头像回调验签失败", "pubKeyUrl", keyURL, "path", r.URL.Path, "ip", ipOf(r), "err", err)
		h.callbackFail(w, http.StatusForbidden, "forbidden", "验签失败")
		return
	}
	log.Info("accountapi: 头像回调验签通过", "pubKeyUrl", keyURL)

	type outcome struct {
		url string
		err error
	}
	done := make(chan outcome, 1)
	// OSS 到点会断开，登记不能跟着取消。
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
	go func() {
		defer cancel()
		u, err := h.d.Avatars.Complete(ctx, app.ID, cb)
		done <- outcome{u, err}
	}()
	var res outcome
	select {
	case res = <-done:
	case <-deadline.C:
		log.Warn("accountapi: 头像回调没能及时处理完，后台继续")
		h.callbackFail(w, http.StatusServiceUnavailable, "unavailable", "")
		return
	}
	code, msg, de := asDomain(res.err)
	switch {
	case res.err == nil:
		writeCallback(w, http.StatusOK, map[string]any{"ok": true, "result": map[string]string{"avatar": res.url}})
	case errors.Is(res.err, service.ErrUploadNotFound):
		h.callbackFail(w, http.StatusNotFound, "not_found", "上传登记不存在")
	case de != nil && callbackCodes[code] != "":
		h.callbackFail(w, http.StatusOK, callbackCodes[code], msg)
	default:
		log.Error("accountapi: 头像回调登记失败", "err", res.err)
		h.callbackFail(w, http.StatusServiceUnavailable, "unavailable", "")
	}
}

func (h *handler) callbackFail(w http.ResponseWriter, status int, code, msg string) {
	if msg == "" {
		msg = errTable[code].msg
	}
	writeCallback(w, status, map[string]any{"ok": false, "code": code, "msg": msg})
}

// writeCallback 不走 writeJSON：OSS 把响应体原样转给客户端，格式固定；而且 OSS 要求带 Content-Length。
func writeCallback(w http.ResponseWriter, status int, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// avatarTooLarge 按当前上限回 avatar_too_large。
func (h *handler) avatarTooLarge(w http.ResponseWriter) {
	h.writeErr(w, "avatar_too_large", domain.AvatarTooLargeMsg(h.d.Users.AvatarMaxBytes()))
}

func isTooLarge(err error) bool {
	var e *http.MaxBytesError
	return errors.As(err, &e)
}
