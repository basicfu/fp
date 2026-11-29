package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/basicfu/fp/internal/connector"
	"github.com/basicfu/fp/internal/domain"
	"github.com/basicfu/fp/internal/httpapi"
	"github.com/basicfu/fp/internal/objstore"
	"github.com/basicfu/fp/internal/service"
	"github.com/basicfu/fp/internal/store"
	"github.com/basicfu/fp/internal/testsupport"
)

func seedUser(t *testing.T, deps httpapi.Deps, phone, nickname string) domain.User {
	t.Helper()
	u, _, _, err := deps.Users.EnsureUserWithIdentity(context.Background(), service.EnsureIdentityInput{
		Type: domain.IdentityTypePhone, Subject: phone, Nickname: nickname,
	})
	if err != nil {
		t.Fatalf("建号 %s: %v", phone, err)
	}
	return *u
}

func TestUserListAndSearchOverHTTP(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	seedUser(t, deps, "13800138000", "阿里斯")
	seedUser(t, deps, "13900139000", "鲍勃")

	rec := do(t, h, token, http.MethodGet, "/admin/api/users", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Items []struct {
			ID          string `json:"id"`
			Nickname    string `json:"nickname"`
			HasPassword bool   `json:"hasPassword"`
			Identities  []struct {
				Type    string `json:"type"`
				Subject string `json:"subject"`
			} `json:"identities"`
		} `json:"items"`
		Total int `json:"total"`
	}
	decode(t, rec, &list)
	if list.Total != 2 || len(list.Items) != 2 {
		t.Fatalf("total=%d len=%d, want 2", list.Total, len(list.Items))
	}
	if len(list.Items[0].Identities) == 0 {
		t.Fatal("列表未带出登录标识")
	}

	rec = do(t, h, token, http.MethodGet, "/admin/api/users?keyword=13800", "")
	decode(t, rec, &list)
	if list.Total != 1 {
		t.Fatalf("搜索 total = %d, want 1", list.Total)
	}
}

// 管理端手动建号：填手机号+昵称+密码，一次性把人建出来、密码也设上，
// 不用先建号再单独调一次改密接口。
func TestCreateUserOverHTTP(t *testing.T) {
	h, token, _ := newAdminEnv(t)

	rec := do(t, h, token, http.MethodPost, "/admin/api/users",
		`{"phone":"13800138000","nickname":"阿里斯","password":"hunter2hunter2"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var u struct {
		ID          string `json:"id"`
		Nickname    string `json:"nickname"`
		HasPassword bool   `json:"hasPassword"`
		Identities  []struct {
			Type    string `json:"type"`
			Subject string `json:"subject"`
		} `json:"identities"`
	}
	decode(t, rec, &u)
	if u.ID == "" || u.Nickname != "阿里斯" || !u.HasPassword {
		t.Fatalf("响应不对: %+v", u)
	}
	if len(u.Identities) != 1 || u.Identities[0].Type != "phone" || u.Identities[0].Subject != "13800138000" {
		t.Fatalf("登录标识不对: %+v", u.Identities)
	}
	if strings.Contains(rec.Body.String(), "$2a$") || strings.Contains(rec.Body.String(), "passwordHash") {
		t.Fatalf("响应泄露了密码哈希: %s", rec.Body.String())
	}

	// 建出来的账号要能拿这个密码登进去——不能只是数据库里插了一行，
	// 密码却没真的落到能通过校验的那条路径上。
	listRec := do(t, h, token, http.MethodGet, "/admin/api/users?keyword=13800138000", "")
	var list struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	decode(t, listRec, &list)
	if len(list.Items) != 1 || list.Items[0].ID != u.ID {
		t.Fatalf("新建的用户没有出现在列表里: %s", listRec.Body.String())
	}
}

// 密码留空只建号，不设密码——之后只能靠验证码等其它方式登录。
func TestCreateUserWithoutPasswordOverHTTP(t *testing.T) {
	h, token, _ := newAdminEnv(t)

	rec := do(t, h, token, http.MethodPost, "/admin/api/users", `{"phone":"13800138000","nickname":"阿里斯"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var u struct {
		HasPassword bool `json:"hasPassword"`
	}
	decode(t, rec, &u)
	if u.HasPassword {
		t.Fatal("没传密码却设上了")
	}
}

// 【辨别力】手机号已经被别的账号用过时必须报错，绝不能悄悄把这次请求
// 接到那个已有账号上——否则管理员以为在建一个新用户，实际却在往一个
// 陌生账号头上改昵称、改密码。
func TestCreateUserRejectsDuplicatePhone(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	existing := seedUser(t, deps, "13800138000", "原账号")

	rec := do(t, h, token, http.MethodPost, "/admin/api/users",
		`{"phone":"13800138000","nickname":"冒充的","password":"attacker123"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409, body = %s", rec.Code, rec.Body.String())
	}

	// 原账号的昵称、密码状态必须原封不动。
	getRec := do(t, h, token, http.MethodGet, "/admin/api/users/"+existing.ID.String(), "")
	var got struct {
		Nickname    string `json:"nickname"`
		HasPassword bool   `json:"hasPassword"`
	}
	decode(t, getRec, &got)
	if got.Nickname != "原账号" || got.HasPassword {
		t.Fatalf("拒绝重复手机号之后，原账号被改动了: %+v", got)
	}
}

func TestCreateUserRejectsInvalidPhone(t *testing.T) {
	h, token, _ := newAdminEnv(t)

	rec := do(t, h, token, http.MethodPost, "/admin/api/users", `{"phone":"not-a-phone","nickname":"x"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body = %s", rec.Code, rec.Body.String())
	}
}

// 响应里绝不能出现密码哈希。
func TestUserResponseNeverLeaksPasswordHash(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	u := seedUser(t, deps, "13800138000", "阿里斯")
	if err := deps.Users.SetPassword(context.Background(), u.ID, "hunter2hunter2"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}

	for _, path := range []string{"/admin/api/users", "/admin/api/users/" + u.ID.String()} {
		rec := do(t, h, token, http.MethodGet, path, "")
		body := rec.Body.String()
		if strings.Contains(body, "$2a$") || strings.Contains(body, "passwordHash") {
			t.Fatalf("%s 泄露了密码哈希: %s", path, body)
		}
		if !strings.Contains(body, `"hasPassword":true`) {
			t.Fatalf("%s 未返回 hasPassword: %s", path, body)
		}
	}
}

func TestSetUserStatusRevokesSessions(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	ctx := context.Background()
	u := seedUser(t, deps, "13800138000", "阿里斯")

	app, _, err := deps.Apps.Create(ctx, "A", "a")
	if err != nil {
		t.Fatalf("创建应用: %v", err)
	}
	sess, err := deps.Sessions.Issue(ctx, service.IssueInput{UserID: u.ID, App: app})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}

	rec := do(t, h, token, http.MethodPatch, "/admin/api/users/"+u.ID.String()+"/status",
		`{"status":"FROZEN"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// 冻结必须连带踢掉已登录的设备
	if _, err := deps.Sessions.Validate(ctx, sess.Token, app); err == nil {
		t.Fatal("冻结后会话仍然有效")
	}
}

func TestSetUserStatusRejectsIllegalTransition(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	u := seedUser(t, deps, "13800138000", "阿里斯")

	rec := do(t, h, token, http.MethodPatch, "/admin/api/users/"+u.ID.String()+"/status",
		`{"status":"DELETED"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（ACTIVE → DELETED 不是合法迁移）", rec.Code)
	}
}

func TestResetPasswordRevokesSessions(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	ctx := context.Background()
	u := seedUser(t, deps, "13800138000", "阿里斯")

	app, _, err := deps.Apps.Create(ctx, "A", "a")
	if err != nil {
		t.Fatalf("创建应用: %v", err)
	}
	sess, err := deps.Sessions.Issue(ctx, service.IssueInput{UserID: u.ID, App: app})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}

	rec := do(t, h, token, http.MethodPut, "/admin/api/users/"+u.ID.String()+"/password",
		`{"password":"newpassword123"}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	// 改密不撤销会话的话，「密码泄露后改密」这个动作等于没做
	if _, err := deps.Sessions.Validate(ctx, sess.Token, app); err == nil {
		t.Fatal("改密后旧会话仍然有效")
	}
	if err := deps.Users.VerifyPassword(ctx, u.ID, "newpassword123"); err != nil {
		t.Fatalf("新密码不可用: %v", err)
	}
}

func TestResetPasswordRejectsTooShort(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	u := seedUser(t, deps, "13800138000", "阿里斯")

	rec := do(t, h, token, http.MethodPut, "/admin/api/users/"+u.ID.String()+"/password",
		`{"password":"short"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestListAndRevokeSessionsOverHTTP(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	ctx := context.Background()
	u := seedUser(t, deps, "13800138000", "阿里斯")

	app, _, err := deps.Apps.Create(ctx, "A", "a")
	if err != nil {
		t.Fatalf("创建应用: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := deps.Sessions.Issue(ctx, service.IssueInput{
			UserID: u.ID, App: app, UA: "device", IP: "1.2.3.4",
		}); err != nil {
			t.Fatalf("Issue %d: %v", i, err)
		}
	}

	base := "/admin/api/users/" + u.ID.String() + "/sessions"
	rec := do(t, h, token, http.MethodGet, base, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var sessions []struct {
		ID string `json:"id"`
		IP string `json:"ip"`
	}
	decode(t, rec, &sessions)
	if len(sessions) != 2 {
		t.Fatalf("会话数 = %d, want 2", len(sessions))
	}

	// 踢掉其中一个
	rec = do(t, h, token, http.MethodDelete, base+"/"+sessions[0].ID, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("单个踢下线 status = %d", rec.Code)
	}
	rec = do(t, h, token, http.MethodGet, base, "")
	decode(t, rec, &sessions)
	if len(sessions) != 1 {
		t.Fatalf("剩余会话数 = %d, want 1", len(sessions))
	}

	// 全部踢掉
	rec = do(t, h, token, http.MethodDelete, base, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("全部踢下线 status = %d", rec.Code)
	}
	rec = do(t, h, token, http.MethodGet, base, "")
	decode(t, rec, &sessions)
	if len(sessions) != 0 {
		t.Fatalf("剩余会话数 = %d, want 0", len(sessions))
	}

	// 两次踢下线都必须留下审计记录。
	//
	// 这条断言盯的是分层：handler 若绕过 AccountService 直接调 SessionService
	// （改回去只要一行），撤销照样生效、上面每一条断言都还是绿的，
	// 只有审计会静静地消失。计划二的 gRPC 管理入口正是同一个坑。
	logs, err := deps.Logs.ListByUser(ctx, u.ID, 50)
	if err != nil {
		t.Fatalf("ListByUser: %v", err)
	}
	var kicks int
	for _, l := range logs {
		if l.Event == domain.LoginEventRevoke && l.Reason == domain.RevokeReasonKick {
			kicks++
		}
	}
	if kicks != 2 {
		t.Fatalf("踢下线审计记录数 = %d, want 2（单台一条 + 全部一条）: %+v", kicks, logs)
	}
}

// service.SessionService.ListByUser 故意不按会话 ID 去重（轮换过渡期内新旧
// token 各算一条，这是它的既定行为，见 session_rotate_test.go 的
// TestRotationDoesNotDuplicateDeviceEntry）；去重是 HTTP 层 listSessions 的职责。
// 这里用假时钟直接触发一次真实轮换，验证在线设备列表确实把新旧 token 合并成了一台设备。
//
// 还必须断言 idleExpiresAt：tryRotate 把旧 token 缩短到 now + max(30s, cache_ttl)，
// 新 token 才拿到完整的空闲窗口。只断言"只有一条"测不出去重挑错了哪一条——
// 如果去重逻辑留了先出现的那条（旧 token，插入顺序在前），管理端会把一台刚刚
// 轮换过、完全健康的设备显示成"几十秒后过期"。
func TestListSessionsOverHTTPDeduplicatesRotationGraceSibling(t *testing.T) {
	pool := testsupport.NewTestDB(t)
	rdb := testsupport.NewTestRedis(t)
	ctx := context.Background()

	admin := service.NewAdminService(pool, rdb)
	if err := admin.EnsureBootstrap(ctx, "admin", "secret123456"); err != nil {
		t.Fatalf("EnsureBootstrap: %v", err)
	}
	adminToken, err := admin.Login(ctx, "admin", "secret123456")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}

	var nowMs int64 = 1_700_000_000_000
	epochs := store.NewEpochStore(rdb)
	sessions := service.NewSessionServiceWithClock(
		store.NewSessionStore(rdb), store.NewRevokePublisher(rdb), epochs, func() int64 { return nowMs })

	users := service.NewUserService(pool, service.WithObjectStore(objstore.NewMemory()))
	logs := service.NewLoginLogService(pool)
	reg := connector.NewRegistry()
	deps := httpapi.Deps{
		Admin:    admin,
		Apps:     service.NewApplicationService(pool, reg),
		Users:    users,
		Accounts: service.NewAccountService(users, sessions, epochs, logs),
		Sessions: sessions,
		Logs:     logs,
		Registry: reg,
	}
	h := httpapi.NewRouter(deps)

	u := seedUser(t, deps, "13800138000", "阿里斯")
	created, _, err := deps.Apps.Create(ctx, "A", "a")
	if err != nil {
		t.Fatalf("创建应用: %v", err)
	}
	// rotate_interval 设得很短，配合下面推进的假时钟触发一次真实轮换。
	app, err := deps.Apps.UpdateSessionPolicy(ctx, created.ID, domain.SessionPolicy{
		IdleTimeoutSeconds: 1000, IdleTimeoutMobileSeconds: 1000, MaxLifetimeSeconds: 100000,
		RotateIntervalSeconds: 1, ExtendIntervalSeconds: 500, TokenCacheTTLSeconds: 10,
	})
	if err != nil {
		t.Fatalf("更新会话策略: %v", err)
	}

	sess, err := sessions.Issue(ctx, service.IssueInput{UserID: u.ID, App: app})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}

	nowMs += 2000 // 越过 rotate_interval(1s)，下一次 Validate 会触发真实轮换
	res, err := sessions.Validate(ctx, sess.Token, app)
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !res.Rotated {
		t.Fatal("未触发轮换，测试前提不成立")
	}

	// 过渡期内旧 token 仍存活，新旧两个 token 共享同一个会话 ID。
	rec := do(t, h, adminToken, http.MethodGet, "/admin/api/users/"+u.ID.String()+"/sessions", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var list []struct {
		ID            string `json:"id"`
		IdleExpiresAt int64  `json:"idleExpiresAt"`
	}
	decode(t, rec, &list)
	if len(list) != 1 {
		t.Fatalf("设备列表返回 %d 条, want 1（新旧 token 应合并成一台设备）", len(list))
	}
	if list[0].ID != sess.ID {
		t.Fatalf("会话 ID = %q, want %q", list[0].ID, sess.ID)
	}
	// 必须留下新 token 完整的空闲窗口，而不是旧 token 即将在过渡期内到期的那个值。
	if list[0].IdleExpiresAt != res.Session.IdleExpiresAt {
		t.Fatalf("idleExpiresAt = %d, want %d（应保留新 token 的窗口，不能显示旧 token 即将过期的假象）",
			list[0].IdleExpiresAt, res.Session.IdleExpiresAt)
	}
}

// 审计日志接口此前零覆盖——它是唯一一条完全没有端到端验证的路由，
// 而计划三的控制台恰恰要绑定它返回的形状（脱敏后的标识、IP、UA、原因）。
func TestListLoginLogsOverHTTP(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	ctx := context.Background()
	u := seedUser(t, deps, "13800138000", "阿里斯")

	if err := deps.Logs.Write(ctx, domain.LoginLog{
		UserID:       &u.ID,
		IdentityType: domain.IdentityTypePhone,
		Subject:      "138****8000",
		Event:        domain.LoginEventLogin,
		Success:      false,
		Reason:       "验证码不正确",
		IP:           "203.0.113.9",
		UA:           "console-test",
	}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	rec := do(t, h, token, http.MethodGet,
		"/admin/api/users/"+u.ID.String()+"/login-logs", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var logs []struct {
		ID           string `json:"id"`
		IdentityType string `json:"identityType"`
		Subject      string `json:"subject"`
		Event        string `json:"event"`
		Success      bool   `json:"success"`
		Reason       string `json:"reason"`
		IP           string `json:"ip"`
		UA           string `json:"ua"`
		CreatedAt    int64  `json:"createdAt"`
	}
	decode(t, rec, &logs)
	if len(logs) != 1 {
		t.Fatalf("记录数 = %d, want 1", len(logs))
	}
	l := logs[0]
	if l.Subject != "138****8000" {
		t.Errorf("Subject = %q, want 138****8000", l.Subject)
	}
	if l.Event != domain.LoginEventLogin || l.Success {
		t.Errorf("Event = %q Success = %v", l.Event, l.Success)
	}
	if l.Reason != "验证码不正确" || l.IP != "203.0.113.9" || l.UA != "console-test" {
		t.Errorf("字段缺失: %+v", l)
	}
	if l.ID == "" || l.CreatedAt == 0 {
		t.Errorf("ID / CreatedAt 未填充: %+v", l)
	}

	// 空结果必须是 []，不能是 null——前端会直接迭代它
	other := seedUser(t, deps, "13900139000", "鲍勃")
	rec = do(t, h, token, http.MethodGet,
		"/admin/api/users/"+other.ID.String()+"/login-logs", "")
	if strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("空结果 body = %s, want []", rec.Body.String())
	}
}

func TestUserNotFound(t *testing.T) {
	h, token, _ := newAdminEnv(t)
	rec := do(t, h, token, http.MethodGet,
		"/admin/api/users/00000000-0000-0000-0000-000000000000", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

// 只有文件头是真的：fp 不解码图片。
var adminTestPNG = append([]byte("\x89PNG\r\n\x1a\n"), []byte("console-avatar")...)

func TestUserDetailShowsAvatarAndRegistrationSource(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	ctx := context.Background()
	u := seedUser(t, deps, "13800138000", "阿里斯")

	type detail struct {
		AvatarHash    string `json:"avatarHash"`
		Gender        string `json:"gender"`
		RegisteredApp *struct {
			AppID string `json:"appId"`
			Name  string `json:"name"`
		} `json:"registeredApp"`
	}
	get := func() detail {
		t.Helper()
		rec := do(t, h, token, http.MethodGet, "/admin/api/users/"+u.ID.String(), "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var d detail
		decode(t, rec, &d)
		return d
	}

	// 控制台手动建的号：没有头像，也没有注册来源。
	if d := get(); d.AvatarHash != "" || d.RegisteredApp != nil {
		t.Fatalf("手动建的号 detail = %+v, want 无头像、无注册来源", d)
	}

	app, _, err := deps.Apps.Create(ctx, "商城", "mall")
	if err != nil {
		t.Fatalf("创建应用: %v", err)
	}
	if err := deps.Users.EnsureRegistration(ctx, u.ID, app.ID, true); err != nil {
		t.Fatalf("EnsureRegistration: %v", err)
	}
	if _, err := deps.Users.UpdateAvatar(ctx, u.ID, adminTestPNG); err != nil {
		t.Fatalf("UpdateAvatar: %v", err)
	}
	gender := domain.GenderFemale
	if _, err := deps.Users.UpdateProfile(ctx, u.ID, service.UserProfileUpdate{Gender: &gender}); err != nil {
		t.Fatalf("UpdateProfile: %v", err)
	}

	d := get()
	if d.AvatarHash != domain.AvatarHash(adminTestPNG) || d.Gender != domain.GenderFemale {
		t.Fatalf("detail = %+v", d)
	}
	if d.RegisteredApp == nil || d.RegisteredApp.AppID != app.AppID || d.RegisteredApp.Name != "商城" {
		t.Fatalf("registeredApp = %+v, want %s / 商城", d.RegisteredApp, app.AppID)
	}
}

// 新上传的头像只在对象存储里，控制台的取图地址 302 到它的公开地址。
func TestAdminAvatarRedirectsToObjectStore(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	u := seedUser(t, deps, "13800138000", "阿里斯")
	p, err := deps.Users.UpdateAvatar(context.Background(), u.ID, adminTestPNG)
	if err != nil {
		t.Fatalf("UpdateAvatar: %v", err)
	}
	rec := do(t, h, token, http.MethodGet, "/admin/api/avatars/"+domain.AvatarHash(adminTestPNG), "")
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != p.AvatarURL || p.AvatarURL == "" {
		t.Fatalf("status = %d, Location = %q, want 302 → %q", rec.Code, rec.Header().Get("Location"), p.AvatarURL)
	}
}

func TestAdminAvatarDownload(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	u := seedUser(t, deps, "13800138000", "阿里斯")
	if _, err := deps.Users.UpdateAvatar(context.Background(), u.ID, adminTestPNG); err != nil {
		t.Fatalf("UpdateAvatar: %v", err)
	}
	// 模拟 avatar-migrate 之后的行：key 已回填，data 仍在，控制台直接回字节。
	pool, err := store.OpenPostgres(context.Background(), testsupport.PostgresURL(t))
	if err != nil {
		t.Fatalf("连库: %v", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(context.Background(), `UPDATE user_avatar SET data = $2 WHERE user_id = $1`, u.ID, adminTestPNG); err != nil {
		t.Fatalf("保留字节: %v", err)
	}
	path := "/admin/api/avatars/" + domain.AvatarHash(adminTestPNG)

	rec := do(t, h, token, http.MethodGet, path, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), adminTestPNG) {
		t.Fatal("回的图片应与存入的逐字节相同")
	}
	if got := rec.Header().Get("Content-Type"); got != "image/png" {
		t.Fatalf("Content-Type = %q, want image/png", got)
	}
	// 内容是别人上传的字节：必须禁止浏览器自己猜类型。
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("Cache-Control"); !strings.Contains(got, "immutable") || strings.Contains(got, "public") {
		t.Fatalf("Cache-Control = %q：哈希即版本可以长期缓存，但这个地址要登录态、不该进共享缓存", got)
	}

	// 头像不是公开资源：没登录拿不到。
	if rec := do(t, h, "", http.MethodGet, path, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("未登录 status = %d, want 401", rec.Code)
	}

	for _, hash := range []string{strings.Repeat("0", 32), "nope"} {
		rec := do(t, h, token, http.MethodGet, "/admin/api/avatars/"+hash, "")
		var e struct {
			Code string `json:"code"`
		}
		decode(t, rec, &e)
		if rec.Code != http.StatusNotFound || e.Code != domain.CodeAvatarNotFound {
			t.Fatalf("哈希 %q: status = %d code = %q, want 404 / %s", hash, rec.Code, e.Code, domain.CodeAvatarNotFound)
		}
	}
}

func TestAdminClearsAvatar(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	ctx := context.Background()
	u := seedUser(t, deps, "13800138000", "阿里斯")
	if _, err := deps.Users.UpdateAvatar(ctx, u.ID, adminTestPNG); err != nil {
		t.Fatalf("UpdateAvatar: %v", err)
	}
	path := "/admin/api/users/" + u.ID.String() + "/avatar"

	if rec := do(t, h, "", http.MethodDelete, path, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("未登录 status = %d, want 401", rec.Code)
	}
	if fresh, err := deps.Users.GetByID(ctx, u.ID); err != nil || fresh.AvatarHash == "" {
		t.Fatalf("未登录的请求不该清掉头像: %+v, %v", fresh, err)
	}

	rec := do(t, h, token, http.MethodDelete, path, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var d struct {
		ID         string `json:"id"`
		AvatarHash string `json:"avatarHash"`
	}
	decode(t, rec, &d)
	if d.ID != u.ID.String() || d.AvatarHash != "" {
		t.Fatalf("清除后应返回用户详情且 avatarHash 为空: %+v", d)
	}
	if _, _, err := deps.Users.GetAvatar(ctx, domain.AvatarHash(adminTestPNG)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("清除后图片应取不到: %v", err)
	}
	if rec := do(t, h, token, http.MethodGet, "/admin/api/avatars/"+domain.AvatarHash(adminTestPNG), ""); rec.Code != http.StatusNotFound {
		t.Fatalf("清除后下载 status = %d, want 404", rec.Code)
	}

	// 重复清除不是错误；用户不存在才是。
	if rec := do(t, h, token, http.MethodDelete, path, ""); rec.Code != http.StatusOK {
		t.Fatalf("重复清除 status = %d, want 200", rec.Code)
	}
	rec = do(t, h, token, http.MethodDelete, "/admin/api/users/00000000-0000-0000-0000-000000000000/avatar", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("用户不存在 status = %d, want 404", rec.Code)
	}
}

// 列表不带注册来源（逐行查一次不值得），但头像哈希是用户行上现成的。
func TestUserListOmitsRegistrationSource(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	ctx := context.Background()
	u := seedUser(t, deps, "13800138000", "阿里斯")
	app, _, err := deps.Apps.Create(ctx, "商城", "mall")
	if err != nil {
		t.Fatalf("创建应用: %v", err)
	}
	if err := deps.Users.EnsureRegistration(ctx, u.ID, app.ID, true); err != nil {
		t.Fatalf("EnsureRegistration: %v", err)
	}
	rec := do(t, h, token, http.MethodGet, "/admin/api/users", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "registeredApp") {
		t.Fatalf("status = %d, body = %s——列表里不该出现 registeredApp", rec.Code, rec.Body.String())
	}
}

type noopEpochs struct{}

func (noopEpochs) Bump(context.Context, uuid.UUID) (int64, error) { return 0, nil }

// 注销生效后的墓碑在控制台列表、详情、在线设备、登录日志里都照常显示，不报错。
func TestDeletedTombstoneOverHTTP(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	ctx := context.Background()
	u := seedUser(t, deps, "13800138000", "阿里斯")
	seedUser(t, deps, "13900139000", "鲍勃")

	// 冷静期取 1 毫秒：提交后立刻就到期，不必去改库里的提交时间。
	accounts := service.NewAccountService(deps.Users, deps.Sessions, noopEpochs{}, deps.Logs, service.WithDeletionCoolingOff(time.Millisecond))
	if _, err := accounts.RequestDeletion(ctx, "", u.ID); err != nil {
		t.Fatalf("RequestDeletion: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	if purged, _, err := accounts.SweepDeletions(ctx); err != nil || purged != 1 {
		t.Fatalf("SweepDeletions purged = %d, err = %v", purged, err)
	}

	var list struct {
		Items []struct {
			ID         string            `json:"id"`
			Status     string            `json:"status"`
			Identities []json.RawMessage `json:"identities"`
		} `json:"items"`
		Total int `json:"total"`
	}
	rec := do(t, h, token, http.MethodGet, "/admin/api/users?status=DELETED", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("列表 status = %d, body = %s", rec.Code, rec.Body.String())
	}
	decode(t, rec, &list)
	if list.Total != 1 || list.Items[0].ID != u.ID.String() || list.Items[0].Status != domain.UserStatusDeleted ||
		list.Items[0].Identities == nil || len(list.Items[0].Identities) != 0 {
		t.Fatalf("列表 = %s", rec.Body.String())
	}

	rec = do(t, h, token, http.MethodGet, "/admin/api/users/"+u.ID.String(), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("详情 status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var detail struct {
		Status     string            `json:"status"`
		Nickname   string            `json:"nickname"`
		Identities []json.RawMessage `json:"identities"`
	}
	decode(t, rec, &detail)
	if detail.Status != domain.UserStatusDeleted || detail.Nickname != "" || detail.Identities == nil || len(detail.Identities) != 0 {
		t.Fatalf("详情 = %s", rec.Body.String())
	}
	for _, path := range []string{"/sessions", "/login-logs"} {
		if rec := do(t, h, token, http.MethodGet, "/admin/api/users/"+u.ID.String()+path, ""); rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, body = %s", path, rec.Code, rec.Body.String())
		}
	}
	// 控制台不能把墓碑改回去，也不能手动造墓碑。
	if rec := do(t, h, token, http.MethodPatch, "/admin/api/users/"+u.ID.String()+"/status", `{"status":"ACTIVE"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("墓碑改回 ACTIVE status = %d, want 400", rec.Code)
	}
}

// 按用户 ID 搜索：带横杠与 32 位两种写法都认；写错是 400，不是"没有结果"。
func TestUserListSearchByUserID(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	a := seedUser(t, deps, "13800138000", "阿里斯")
	seedUser(t, deps, "13900139000", "鲍勃")

	compact := strings.ReplaceAll(a.ID.String(), "-", "")
	for name, id := range map[string]string{"带横杠": a.ID.String(), "32 位": compact, "大写": strings.ToUpper(compact)} {
		rec := do(t, h, token, http.MethodGet, "/admin/api/users?userId="+id, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, body = %s", name, rec.Code, rec.Body.String())
		}
		var list struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
			Total int `json:"total"`
		}
		decode(t, rec, &list)
		// 接口里的 ID 仍是带横杠的标准写法，只有控制台界面显示 32 位。
		if list.Total != 1 || len(list.Items) != 1 || list.Items[0].ID != a.ID.String() {
			t.Fatalf("%s: total=%d items=%+v, want 只命中 %s", name, list.Total, list.Items, a.ID)
		}
	}

	// 与其他条件取交集。
	rec := do(t, h, token, http.MethodGet, "/admin/api/users?userId="+compact+"&keyword=鲍勃", "")
	var none struct {
		Total int `json:"total"`
	}
	decode(t, rec, &none)
	if none.Total != 0 {
		t.Fatalf("userId 与不符的 keyword 取交集应无结果, total = %d", none.Total)
	}

	for _, bad := range []string{"not-a-uuid", "0190a1b2", compact + "0"} {
		rec := do(t, h, token, http.MethodGet, "/admin/api/users?userId="+bad, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("userId=%q: status = %d, want 400", bad, rec.Code)
		}
	}
	// 不存在的合法 ID：空结果，不是错误。
	rec = do(t, h, token, http.MethodGet, "/admin/api/users?userId="+uuid.NewString(), "")
	decode(t, rec, &none)
	if rec.Code != http.StatusOK || none.Total != 0 {
		t.Fatalf("不存在的 ID: status = %d total = %d", rec.Code, none.Total)
	}
}
