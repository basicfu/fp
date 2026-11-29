package service

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/basicfu/fp/internal/domain"
	"github.com/basicfu/fp/internal/ratelimit"
	"github.com/basicfu/fp/internal/store"
)

// RateRules 按应用缓存限频配置(DEFAULT 分区的 rate_limits),靠 fp:config 广播失效。
//
// 不设过期时间:「仅落库」的保存要等实例重启才生效,定时重读会让它提前生效。
type RateRules struct {
	configs *ConfigService

	mu    sync.Mutex
	cache map[uuid.UUID]ratelimit.Config
	// gen 在每次失效时加一:读库期间来了失效,读到的可能是旧值,不能写进缓存。
	gen uint64
}

// NewRateRules 构造 RateRules。
func NewRateRules(configs *ConfigService) *RateRules {
	return &RateRules{configs: configs, cache: map[uuid.UUID]ratelimit.Config{}}
}

// Config 返回应用当前的限频配置。读不出来时走默认值:配置库故障不该变成不限频,也不该拦下所有人。
func (r *RateRules) Config(ctx context.Context, appID uuid.UUID) ratelimit.Config {
	r.mu.Lock()
	cfg, ok := r.cache[appID]
	gen := r.gen
	r.mu.Unlock()
	if ok {
		return cfg
	}
	cur, err := r.configs.Current(ctx, appID, domain.ConfigTypeDefault)
	if err != nil {
		slog.Error("service: 读限频配置失败,本次按默认值执行", "appId", appID, "err", err)
		return ratelimit.Config{}
	}
	top, err := domain.ParseConfigYAML(cur.Value)
	if err != nil {
		slog.Error("service: 限频配置所在分区解析失败,按默认值执行", "appId", appID, "err", err)
	}
	cfg = ratelimit.ParseConfig(top)
	r.mu.Lock()
	if gen == r.gen {
		r.cache[appID] = cfg
	}
	r.mu.Unlock()
	return cfg
}

func (r *RateRules) invalidate(sig store.ConfigSignal) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case sig.Gap:
		clear(r.cache)
	case sig.Kind == store.ConfigKindCenter && sig.Type == domain.ConfigTypeDefault:
		delete(r.cache, sig.AppID)
	default:
		return
	}
	r.gen++
}

// Run 订阅配置变更直到 ctx 取消。订阅建不起来就一直重试:停在旧规则上不致命,但不能永远停。
func (r *RateRules) Run(ctx context.Context, pub *store.ConfigPublisher) {
	for ctx.Err() == nil {
		signals, closeSub, err := pub.Subscribe(ctx)
		if err != nil {
			slog.Warn("service: 订阅限频配置变更失败,稍后重试", "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
			continue
		}
		// 订阅空窗里的变更已经丢了,全部重读。
		r.invalidate(store.ConfigSignal{Gap: true})
		for sig := range signals {
			r.invalidate(sig)
		}
		closeSub()
	}
}

// Limits 把限频接到各个 service。nil 可用,表示不限频(测试与不需要限频的装配)。
type Limits struct {
	guard *ratelimit.Guard
	rules *RateRules
	apps  *ApplicationService
}

// NewLimits 构造 Limits。
func NewLimits(guard *ratelimit.Guard, rules *RateRules, apps *ApplicationService) *Limits {
	return &Limits{guard: guard, rules: rules, apps: apps}
}

// IMConnectTiers 返回应用的 IM 连接档位,没配时为默认值。
func (l *Limits) IMConnectTiers(ctx context.Context, appID uuid.UUID) []ratelimit.Tier {
	if l == nil {
		return nil
	}
	if t := l.rules.Config(ctx, appID).Rules[ratelimit.IMConnectIP]; len(t) > 0 {
		return t
	}
	return l.guard.Defaults(ratelimit.IMConnectIP)
}

func (l *Limits) admit(ctx context.Context, appID uuid.UUID, items ...ratelimit.Item) error {
	if l == nil {
		return nil
	}
	b, err := l.guard.Admit(ctx, l.rules.Config(ctx, appID), items...)
	if err != nil {
		slog.Error("service: 限频不可用,拒绝请求", "err", err)
		return domain.Fail(domain.ErrInternal, domain.CodeServiceUnavailable, "服务暂不可用，请稍后重试")
	}
	if b == nil {
		return nil
	}
	// retryAfterMs 给接入方做倒计时,不必从文案里抠数字。
	return annotate("rate_limited: "+b.Rule, domain.Fail(domain.ErrRateLimited, domain.CodeRateLimited, b.Msg).
		WithField("retryAfterMs", b.Retry.Milliseconds()))
}

// admitByAppID 同 admit,应用用对外 appId 定位。
func (l *Limits) admitByAppID(ctx context.Context, appID string, items ...ratelimit.Item) error {
	if l == nil {
		return nil
	}
	app, err := l.apps.GetActiveByAppID(ctx, appID)
	if err != nil {
		return err
	}
	return l.admit(ctx, app.ID, items...)
}

// fail 给失败类规则加一。cause 不是"凭据不对"就不计:参数错误、系统故障不是猜密码。
// 用 WithoutCancel:掐断连接不能让这次失败不算数。
func (l *Limits) fail(ctx context.Context, appID uuid.UUID, cause error, items ...ratelimit.Item) {
	if l == nil || !errors.Is(cause, domain.ErrInvalidCredential) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	if err := l.guard.Fail(ctx, l.rules.Config(ctx, appID), items...); err != nil {
		slog.Error("service: 记失败次数失败", "err", err)
	}
}

// reset 在成功后清零。清不掉只记日志:用户已经登录成功,不能为它失败。
func (l *Limits) reset(ctx context.Context, appID uuid.UUID, items ...ratelimit.Item) {
	if l == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	if err := l.guard.Reset(ctx, l.rules.Config(ctx, appID), items...); err != nil {
		slog.Error("service: 限频清零失败", "err", err)
	}
}

func ipItem(rule, ip string) ratelimit.Item {
	ip = ratelimit.NormalizeIP(ip)
	return ratelimit.Item{Rule: rule, Subject: ip, Log: ip}
}

func userItem(rule string, id uuid.UUID) ratelimit.Item {
	return ratelimit.Item{Rule: rule, Subject: id.String(), Log: id.String()}
}

// subjectItem 的主体与库里 UNIQUE(type, subject) 同一口径:大小写、空白不同的写法算同一个账号。
func subjectItem(rule, identityType, subject string) ratelimit.Item {
	if subject == "" {
		return ratelimit.Item{Rule: rule}
	}
	subject = normalizeSubject(identityType, subject)
	return ratelimit.Item{Rule: rule, Subject: ratelimit.HashSubject(identityType + ":" + subject), Log: MaskSubject(identityType, subject)}
}

// sendItems 是发一条验证码涉及的规则。
func sendItems(identityType, to, ip string) []ratelimit.Item {
	if identityType == domain.IdentityTypeEmail {
		return []ratelimit.Item{subjectItem(ratelimit.EmailSendTarget, identityType, to), ipItem(ratelimit.EmailSendIP, ip)}
	}
	return []ratelimit.Item{subjectItem(ratelimit.SMSSendTarget, identityType, to), ipItem(ratelimit.SMSSendIP, ip)}
}

// reasonCodeExhausted 是验证码校验次数用尽。对外与输错同一句(防枚举),只在审计与日志里分得出。
const reasonCodeExhausted = "code_attempts_exhausted"

// annotatedError 给领域错误附一个只进审计的原因,对外的码与文案不变。
type annotatedError struct {
	err    *domain.Error
	reason string
}

func (e *annotatedError) Error() string { return e.err.Error() }
func (e *annotatedError) Unwrap() error { return e.err }

func annotate(reason string, err *domain.Error) error {
	return &annotatedError{err: err, reason: reason}
}

// auditReason 是写进 login_log 的失败原因。
func auditReason(err error) string {
	var a *annotatedError
	if errors.As(err, &a) {
		return a.reason
	}
	return err.Error()
}

// warnExhausted 在验证码次数用尽时打一条 warn:这是批量猜码最好的告警信号。
func warnExhausted(err error, identityType, subject, ip string) {
	if auditReason(err) == reasonCodeExhausted {
		slog.Warn("service: 验证码校验次数用尽", "reason", reasonCodeExhausted,
			"subject", MaskSubject(identityType, subject), "ip", ip)
	}
}
