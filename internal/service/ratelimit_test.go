package service_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/basicfu/fp/internal/connector"
	"github.com/basicfu/fp/internal/domain"
	"github.com/basicfu/fp/internal/ratelimit"
	"github.com/basicfu/fp/internal/service"
	"github.com/basicfu/fp/internal/store"
	"github.com/basicfu/fp/internal/testsupport"
)

func wantLimited(t *testing.T, err error, msg string) {
	t.Helper()
	var de *domain.Error
	if !errors.As(err, &de) || de.Code != domain.CodeRateLimited || !strings.Contains(de.Msg, msg) {
		t.Fatalf("err = %v, want 限频 %q", err, msg)
	}
	if ms, _ := de.Detail["retryAfterMs"].(int64); ms <= 0 {
		t.Fatalf("retryAfterMs = %v", de.Detail["retryAfterMs"])
	}
}

func pwdInput(e *authEnv, account, password, ip string) service.LoginInput {
	return service.LoginInput{AppID: e.app.AppID, ConnectorType: connector.TypePassword,
		Credentials: connector.Credentials{"account": account, "password": password}, IP: ip}
}

// 存在与不存在的账号表现必须一样:都在第 6 次被挡,文案相同;大小写、空白不同的写法算同一个。
func TestPasswordFailIsLimitedAlikeForMissingAccount(t *testing.T) {
	for _, exists := range []bool{true, false} {
		t.Run(fmt.Sprint(exists), func(t *testing.T) {
			e := newAuthEnv(t, withLimits)
			ctx := context.Background()
			if exists {
				u, _, _, err := e.users.EnsureUserWithIdentity(ctx, service.EnsureIdentityInput{Type: domain.IdentityTypeUsername, Subject: "alice"})
				if err != nil {
					t.Fatal(err)
				}
				if err := e.users.SetPassword(ctx, u.ID, authTestPassword); err != nil {
					t.Fatal(err)
				}
			}
			for i, name := range []string{"alice", "Alice", " alice", "ALICE ", "alice"} {
				if _, err := e.auth.Login(ctx, pwdInput(e, name, "wrong-password", "1.1.1.1")); !errors.Is(err, domain.ErrInvalidCredential) {
					t.Fatalf("第 %d 次: %v", i+1, err)
				}
			}
			// 密码对也不行:先判断再验证。
			_, err := e.auth.Login(ctx, pwdInput(e, "alice", authTestPassword, "2.2.2.2"))
			wantLimited(t, err, "连续登录失败超过 5 次，请 15 分钟后重试")
		})
	}
}

// 成功只清账号计数:80 次失败加 1 次成功不能重置 IP。
func TestPasswordSuccessResetsAccountOnly(t *testing.T) {
	e := newAuthEnv(t, withLimits)
	ctx := context.Background()
	in := e.passwordInput(t, "13800138000")
	bad := pwdInput(e, "13800138000", "wrong-password", in.IP)
	for round := range 2 {
		for range 4 {
			_, _ = e.auth.Login(ctx, bad)
		}
		if _, err := e.auth.Login(ctx, in); err != nil {
			t.Fatalf("第 %d 轮成功登录: %v", round, err)
		}
	}
	if n, _ := e.rdb.Get(ctx, "fp:rl:{verify_fail.ip:1.2.3.4}:1d").Int(); n != 8 {
		t.Fatalf("IP 失败计数 = %d, want 8", n)
	}
	if keys, _ := e.rdb.Keys(ctx, "fp:rl:{pwd_fail.account:*").Result(); len(keys) != 0 {
		t.Fatalf("账号计数应已清零: %v", keys)
	}
}

// 被挡的请求不增加失败计数,也写一条标明限流的审计。
func TestBlockedLoginDoesNotCountAndIsAudited(t *testing.T) {
	e := newAuthEnv(t, withLimits)
	ctx := context.Background()
	res := e.passwordLogin(t, "13800138000")
	bad := pwdInput(e, "13800138000", "wrong-password", "1.1.1.1")
	for range 9 {
		_, _ = e.auth.Login(ctx, bad)
	}
	if n, _ := e.rdb.Get(ctx, "fp:rl:{verify_fail.ip:1.1.1.1}:1d").Int(); n != 5 {
		t.Fatalf("失败计数 = %d, want 5", n)
	}
	logs, err := e.logs.ListByUser(ctx, res.User.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, l := range logs {
		if l.Reason == "rate_limited: pwd_fail.account" {
			n++
		}
	}
	if n != 4 {
		t.Fatalf("限流审计 %d 条, want 4", n)
	}
}

// 参数错误不是猜密码,不计。
func TestBadArgumentIsNotCounted(t *testing.T) {
	e := newAuthEnv(t, withLimits)
	ctx := context.Background()
	for range 8 {
		if _, err := e.auth.Login(ctx, pwdInput(e, "alice", "", "1.1.1.1")); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	if keys, _ := e.rdb.Keys(ctx, "fp:rl:*").Result(); len(keys) != 0 {
		t.Fatalf("不该有计数: %v", keys)
	}
}

// IP 缺失只跳过 IP 维度,账号维度照常。
func TestMissingIPSkipsIPOnly(t *testing.T) {
	e := newAuthEnv(t, withLimits)
	ctx := context.Background()
	for range 5 {
		_, _ = e.auth.Login(ctx, pwdInput(e, "bob", "wrong-password", ""))
	}
	_, err := e.auth.Login(ctx, pwdInput(e, "bob", "wrong-password", ""))
	wantLimited(t, err, "连续登录失败")
	if keys, _ := e.rdb.Keys(ctx, "fp:rl:{verify_fail*").Result(); len(keys) != 0 {
		t.Fatalf("IP 维度不该有计数: %v", keys)
	}
}

// 验证失败(IP)一个计数器:短信登录、绑手机、账号管理侧的验码都累加,用满后各入口都被挡,换 IP 不受影响。
func TestVerifyFailIPIsSharedAcrossEntries(t *testing.T) {
	e := newOAuthEnvWith(t, nil)
	ctx := ratelimit.WithIP(context.Background(), "9.9.9.9")
	uid := e.accountUser(t, "13800138011")
	for range 60 {
		_ = e.auth.VerifyCode(ctx, e.app, uid, service.VerifyChannelSMS, "", "000000")
	}
	for range 40 {
		_, _ = e.auth.BindIdentity(ctx, e.app, uid, domain.IdentityTypeEmail, "a@example.com", "000000")
	}
	const msg = "验证失败次数过多，请稍后再试"
	wantLimited(t, e.auth.VerifyCode(ctx, e.app, uid, service.VerifyChannelSMS, "", "000000"), msg)
	_, err := e.auth.BindIdentity(ctx, e.app, uid, domain.IdentityTypeEmail, "a@example.com", "000000")
	wantLimited(t, err, msg)
	ticket := e.webTicket(t, "code-new")
	out, err := e.auth.ExchangeOAuth(ctx, service.OAuthClient{AppID: e.app, IP: "9.9.9.9"}, ticket)
	if err == nil && out.BindTicket != "" {
		_, err = e.auth.BindPhone(ctx, service.BindPhoneInput{OAuthClient: service.OAuthClient{AppID: e.app, IP: "9.9.9.9"}, BindTicket: out.BindTicket, Phone: "13800138012", Code: "000000"})
		wantLimited(t, err, msg)
	}
	other := ratelimit.WithIP(context.Background(), "8.8.8.8")
	if err := e.auth.VerifyCode(other, e.app, uid, service.VerifyChannelSMS, "", "000000"); !errors.Is(err, domain.ErrInvalidCredential) {
		t.Fatalf("换 IP 不该被挡: %v", err)
	}
}

// 验证码次数用尽:对外与输错同一句,审计里标 code_attempts_exhausted。
func TestCodeExhaustedIsOnlyVisibleInAudit(t *testing.T) {
	e := newAuthEnv(t, withLimits)
	ctx := context.Background()
	in := func(code string) service.LoginInput {
		return service.LoginInput{AppID: e.app.AppID, ConnectorType: connector.TypeSMSCode, IP: "1.1.1.1",
			Credentials: connector.Credentials{"phone": "13800138000", "code": code}}
	}
	if err := e.auth.SendLoginCode(ctx, e.app.AppID, "13800138000"); err != nil {
		t.Fatal(err)
	}
	var first, last string
	for i := range service.MaxVerifyAttempts + 1 {
		_, err := e.auth.Login(ctx, in("000000"))
		if i == 0 {
			first = err.Error()
		}
		last = err.Error()
	}
	if first != last {
		t.Fatalf("对外文案不该区分: %q vs %q", first, last)
	}
	var n int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM login_log WHERE reason = 'code_attempts_exhausted'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("审计 %d 条, err=%v", n, err)
	}
}

// 换绑另按用户计:换着号码发也最多 5 次;发到当前号码不计换绑。
func TestRebindIsLimitedPerUser(t *testing.T) {
	e := newOAuthEnvWith(t, nil)
	ctx := context.Background()
	uid := e.accountUser(t, "13800138021")
	if err := e.auth.SendVerifyCode(ctx, e.app, uid, service.VerifyChannelSMS, ""); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if err := e.auth.SendVerifyCode(ctx, e.app, uid, service.VerifyChannelSMS, fmt.Sprintf("1390013900%d", i)); err != nil {
			t.Fatalf("第 %d 次: %v", i+1, err)
		}
	}
	wantLimited(t, e.auth.SendVerifyCode(ctx, e.app, uid, service.VerifyChannelSMS, "13900139009"), "1 小时内最多申请 5 次，请稍后再试")
	if err := e.auth.SendVerifyCode(ctx, e.app, uid, service.VerifyChannelEmail, "a@example.com"); err != nil {
		t.Fatalf("邮箱换绑单独计: %v", err)
	}
}

func TestSendCodeIsLimitedPerIP(t *testing.T) {
	e := newAuthEnv(t, withLimits)
	ctx := ratelimit.WithIP(context.Background(), "2001:db8::1")
	for i := range 20 {
		if err := e.auth.SendLoginCode(ctx, e.app.AppID, fmt.Sprintf("138001380%02d", i)); err != nil {
			t.Fatalf("第 %d 次: %v", i+1, err)
		}
	}
	// 同一 /64 换地址绕不过。
	ctx = ratelimit.WithIP(context.Background(), "2001:db8::ffff")
	wantLimited(t, e.auth.SendLoginCode(ctx, e.app.AppID, "13800138099"), "发送过于频繁")
}

func TestWechatStartAndBindAreLimited(t *testing.T) {
	e := newOAuthEnvWith(t, nil)
	ctx := ratelimit.WithIP(context.Background(), "7.7.7.7")
	in := service.OAuthStartInput{AppID: e.app, ConnectorType: connector.TypeWechatWeb, Mode: service.OAuthModeWeb, ReturnURL: oauthReturnURL}
	for i := range 30 {
		if _, err := e.auth.StartOAuth(ctx, in); err != nil {
			t.Fatalf("第 %d 次: %v", i+1, err)
		}
	}
	_, err := e.auth.StartOAuth(ctx, in)
	wantLimited(t, err, "操作过于频繁，请稍后再试")
	// app 授权码换票与扫码发起共用一个计数。
	_, err = e.auth.ExchangeAppCode(ctx, service.OAuthClient{AppID: e.app, IP: "7.7.7.7"}, connector.TypeWechatApp, "c")
	wantLimited(t, err, "操作过于频繁")
	// 绑定按用户计,不受 IP 上限影响。
	uid := e.accountUser(t, "13800138031")
	for i := range 20 {
		if _, err := e.auth.StartBindOAuth(ctx, in, uid); err != nil {
			t.Fatalf("绑定第 %d 次: %v", i+1, err)
		}
	}
	_, err = e.auth.StartBindOAuth(ctx, in, uid)
	wantLimited(t, err, "操作过于频繁")
}

func TestDeletionIsLimitedPerUser(t *testing.T) {
	e := newAuthEnv(t, withLimits)
	ctx := context.Background()
	res := e.passwordLogin(t, "13800138000")
	for range 2 {
		if _, err := e.accounts.RequestDeletion(ctx, e.app.AppID, res.User.ID); err != nil {
			t.Fatal(err)
		}
	}
	_, err := e.accounts.RequestDeletion(ctx, e.app.AppID, res.User.ID)
	wantLimited(t, err, "1 天内最多申请 2 次，请稍后再试")
}

// Redis 不可用一律拒绝,不放行也不说成密码错。
func TestLimitsFailClosed(t *testing.T) {
	e := newAuthEnv(t)
	dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
	defer dead.Close()
	limits := service.NewLimits(ratelimit.NewGuard(dead), service.NewRateRules(service.NewConfigService(e.pool, nil)), e.apps)
	acc := service.NewAccountService(e.users, e.sess, noopEpochs{}, e.logs, service.WithAccountLimits(limits))
	res := e.passwordLogin(t, "13800138000")
	_, err := acc.RequestDeletion(context.Background(), e.app.AppID, res.User.ID)
	var de *domain.Error
	if !errors.As(err, &de) || de.Code != domain.CodeServiceUnavailable || !errors.Is(err, domain.ErrInternal) {
		t.Fatalf("err = %v", err)
	}
}

// 保存并推送后,运行中的实例换成新档位;仅落库则不变。
func TestRateRulesHotReload(t *testing.T) {
	pool, rdb := testsupport.NewTestDB(t), testsupport.NewTestRedis(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pub := store.NewConfigPublisher(rdb)
	configs := service.NewConfigService(pool, pub)
	apps := service.NewApplicationService(pool, connector.NewRegistry())
	app, _, err := apps.Create(ctx, "a", "a-app")
	if err != nil {
		t.Fatal(err)
	}
	rules := service.NewRateRules(configs)
	go rules.Run(ctx, pub)
	limit := func() int64 {
		ts := rules.Config(ctx, app.ID).Rules[ratelimit.NotifyQRUser]
		if len(ts) == 0 {
			return 0
		}
		return ts[0].Limit
	}
	save := func(n int, push bool) {
		if _, err := configs.Save(ctx, app.ID, domain.ConfigTypeDefault, fmt.Sprintf("rate_limits:\n  notify_qr.user: [{window: 1h, limit: %d}]\n", n), push); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(200 * time.Millisecond) // 等订阅建立
	if limit() != 0 {
		t.Fatal("没配时应为空(走默认)")
	}
	save(3, false)
	time.Sleep(200 * time.Millisecond)
	if limit() != 0 {
		t.Fatal("仅落库不该立刻生效")
	}
	save(4, true)
	deadline := time.Now().Add(3 * time.Second)
	for limit() != 4 {
		if time.Now().After(deadline) {
			t.Fatalf("推送后没生效: %d", limit())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
