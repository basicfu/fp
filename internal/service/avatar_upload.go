package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/basicfu/fp/internal/domain"
	"github.com/basicfu/fp/internal/objstore"
	"github.com/basicfu/fp/internal/ratelimit"
)

// avatarTicketTTL 是表单的有效期。
const avatarTicketTTL = 15 * time.Minute

const (
	uploadPending  = "pending"
	uploadDone     = "done"
	uploadRejected = "rejected"
)

// AvatarUploads 是头像的客户端直传：签表单直传到正式 key，OSS 回调时核对、登记。
//
// 不下载、不读文件头：超限由 OSS 按 policy 拒，类型以回调里 OSS 自己识别的 imageInfo.format 为准。
// 回调失败留下的对象只记录状态（pending 且已过期），不自动删。
type AvatarUploads struct {
	users  *UserService
	limits *Limits
}

// NewAvatarUploads 构造 AvatarUploads。limits 为 nil 表示不限频。
func NewAvatarUploads(users *UserService, limits *Limits) *AvatarUploads {
	return &AvatarUploads{users: users, limits: limits}
}

// AvatarTicket 是一张上传票据。Fields 含签名与 policy，不能写日志。
type AvatarTicket struct {
	ID        string
	URL       string
	Fields    map[string]string
	MaxBytes  int64
	ExpiresAt int64 // 毫秒
}

// AvatarCallback 是 OSS 回调体里的值。只有 id 是签名时写死的，其余由 OSS 填。
type AvatarCallback struct {
	ID, Bucket, Object, Mime, Format string
	Size, Width, Height              int64
}

var avatarExts = map[string]string{"image/jpeg": "jpg", "image/png": "png", "image/webp": "webp"}

// avatarFormats 是 OSS imageInfo.format 到 Content-Type。
var avatarFormats = map[string]string{"jpg": "image/jpeg", "jpeg": "image/jpeg", "png": "image/png", "webp": "image/webp"}

const nanoAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// nanoID 是 21 位 [0-9A-Za-z]。拒绝采样：直接取模 62 会让前 8 个字符略多。
func nanoID() string {
	out := make([]byte, 0, 21)
	var buf [32]byte
	for len(out) < 21 {
		_, _ = rand.Read(buf[:])
		for _, b := range buf {
			if b < 248 && len(out) < 21 { // 248 = 62*4
				out = append(out, nanoAlphabet[b%62])
			}
		}
	}
	return string(out)
}

func randomHex() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func errAvatarType() error {
	return domain.Fail(domain.ErrInvalidArgument, domain.CodeAvatarInvalid, "只支持 JPEG、PNG、WebP 图片")
}

// Sign 按申请的大小与类型签一张直传表单。callbackURL 是上传完成后 OSS 要回调的地址。
func (s *AvatarUploads) Sign(ctx context.Context, app *domain.Application, userID uuid.UUID, size int64, contentType, callbackURL string) (*AvatarTicket, error) {
	maxBytes := s.users.avatarMax
	reject := func(reason string, err error) (*AvatarTicket, error) {
		slog.Info("service: 拒绝头像上传申请", "app", app.AppID, "userId", userID, "size", size, "type", contentType, "max", maxBytes, "reason", reason)
		return nil, err
	}
	ext, ok := avatarExts[contentType]
	switch {
	case !ok:
		return reject("type", errAvatarType())
	case size < 1:
		return reject("size", domain.Fail(domain.ErrInvalidArgument, domain.CodeInvalidArgument, "请求参数不正确"))
	case size > maxBytes:
		return reject("too_large", domain.Fail(domain.ErrInvalidArgument, domain.CodeAvatarTooLarge, domain.AvatarTooLargeMsg(maxBytes)))
	case s.users.objects == nil:
		return nil, domain.Fail(domain.ErrInternal, domain.CodeObjectStoreUnavailable, "头像存储未配置")
	}
	if err := s.limits.admit(ctx, app.ID, userItem(ratelimit.AvatarUploadUser, userID)); err != nil {
		return reject("rate_limited", err)
	}

	id, key := randomHex(), "avatar/"+nanoID()+"."+ext
	now := time.Now()
	expires := now.Add(avatarTicketTTL)
	if _, err := s.users.pool.Exec(ctx, `
		INSERT INTO avatar_upload (id, application_id, user_id, object_key, content_type, claim_size, max_bytes, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, id, app.ID, userID, key, contentType, size, maxBytes, expires); err != nil {
		return nil, fmt.Errorf("service: 登记头像上传: %w", err)
	}
	form := s.users.objects.SignPost(objstore.PostRequest{
		Key: key, ContentType: contentType, MaxBytes: maxBytes, Now: now, Expires: expires,
		Callback: objstore.Callback{URL: callbackURL, Body: "kind=avatar&id=" + id +
			"&bucket=${bucket}&object=${object}&size=${size}&mime=${mimeType}" +
			"&w=${imageInfo.width}&h=${imageInfo.height}&fmt=${imageInfo.format}"},
	})
	slog.Info("service: 头像上传申请", "id", id, "app", app.AppID, "userId", userID, "size", size, "type", contentType,
		"max", maxBytes, "key", key, "callback", callbackURL)
	return &AvatarTicket{ID: id, URL: form.URL, Fields: form.Fields, MaxBytes: maxBytes, ExpiresAt: expires.UnixMilli()}, nil
}

// ErrUploadNotFound 是回调的 id 没有登记（或不属于这个应用）。
var ErrUploadNotFound = errors.New("service: 没有这张头像上传票据")

// Exists 报告本应用有没有这张票据，回调验签前先查，免得任何人都能触发外连取公钥。
func (s *AvatarUploads) Exists(ctx context.Context, appID uuid.UUID, id string) (bool, error) {
	var ok bool
	err := s.users.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM avatar_upload WHERE id = $1 AND application_id = $2)`, id, appID).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("service: 查头像上传登记: %w", err)
	}
	return ok, nil
}

type uploadRow struct {
	userID           uuid.UUID
	key, contentType string
	claimSize, max   int64
	status, result   string
	errCode, errMsg  string
}

// Complete 处理 OSS 回调：核对与登记一致就把它登记为用户的头像，返回新头像地址。
// 同一 id 再来返回同一结论。返回 *domain.Error 是确定的不通过，ErrUploadNotFound 是没有登记，其余是故障。
func (s *AvatarUploads) Complete(ctx context.Context, appID uuid.UUID, cb AvatarCallback) (string, error) {
	tx, err := s.users.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("service: 开启事务: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// 行锁让同一 id 的重复回调排队，后来的看到的是先来的结论。
	var r uploadRow
	err = tx.QueryRow(ctx, `
		SELECT user_id, object_key, content_type, claim_size, max_bytes, status, result, error_code, error_msg
		FROM avatar_upload WHERE id = $1 AND application_id = $2 FOR UPDATE`, cb.ID, appID).
		Scan(&r.userID, &r.key, &r.contentType, &r.claimSize, &r.max, &r.status, &r.result, &r.errCode, &r.errMsg)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrUploadNotFound
	}
	if err != nil {
		return "", fmt.Errorf("service: 读头像上传登记: %w", err)
	}
	log := slog.With("id", cb.ID, "userId", r.userID, "key", r.key, "claimSize", r.claimSize, "claimType", r.contentType, "max", r.max,
		"bucket", cb.Bucket, "object", cb.Object, "size", cb.Size, "mime", cb.Mime, "w", cb.Width, "h", cb.Height, "fmt", cb.Format)
	switch r.status {
	case uploadDone:
		log.Info("service: 头像回调重复到达，返回已登记的结果")
		return r.result, nil
	case uploadRejected:
		log.Info("service: 头像回调重复到达，返回已有的不通过结论", "code", r.errCode)
		return "", domain.Fail(domain.ErrInvalidArgument, r.errCode, r.errMsg)
	}

	// 不是这张票据传的: 不落结论, 真正的那次回调还能来。
	if cb.Bucket != s.users.objects.Bucket() || cb.Object != r.key {
		log.Error("service: 头像回调的桶或 key 与登记不符")
		return "", ErrUploadNotFound
	}
	contentType, known := avatarFormats[cb.Format]
	var code, msg, reason string
	switch {
	case cb.Size > r.max:
		code, msg, reason = domain.CodeAvatarTooLarge, domain.AvatarTooLargeMsg(r.max), "大小超限"
	case cb.Size < 1:
		code, msg, reason = domain.CodeAvatarInvalid, "文件是空的，请重新选择", "空文件"
	case !known:
		code, msg, reason = domain.CodeAvatarInvalid, "只支持 JPEG、PNG、WebP 图片", "不是允许的图片格式"
	}
	if code != "" {
		log.Warn("service: 头像回调与登记不符", "code", code, "reason", reason)
		if _, err := tx.Exec(ctx, `UPDATE avatar_upload SET status = $2, size = $3, error_code = $4, error_msg = $5, updated_at = now()
			WHERE id = $1`, cb.ID, uploadRejected, cb.Size, code, msg); err != nil {
			return "", fmt.Errorf("service: 记头像上传不通过: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return "", fmt.Errorf("service: 提交事务: %w", err)
		}
		return "", domain.Fail(domain.ErrInvalidArgument, code, msg)
	}
	if contentType != r.contentType {
		log.Warn("service: 头像实际格式与申请不同，按实际格式登记")
	}

	// 哈希只用来让老客户端的 /avatar/{hash} 定位到这张图：内容没下载，算不了内容哈希。
	hash := randomHex()
	if err := storeAvatarTx(ctx, tx, r.userID, hash, contentType, r.key, false); err != nil {
		log.Warn("service: 登记直传头像失败", "err", err)
		return "", err
	}
	url := s.users.objects.URL(r.key)
	if _, err := tx.Exec(ctx, `UPDATE avatar_upload SET status = $2, size = $3, result = $4, updated_at = now() WHERE id = $1`,
		cb.ID, uploadDone, cb.Size, url); err != nil {
		return "", fmt.Errorf("service: 记头像上传完成: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("service: 提交事务: %w", err)
	}
	s.users.profileChanged(ctx, r.userID)
	log.Info("service: 直传头像已登记", "avatarHash", hash, "contentType", contentType)
	return url, nil
}
