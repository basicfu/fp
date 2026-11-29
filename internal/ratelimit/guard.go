package ratelimit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// callTimeout 是一次限频调用的上限。超时按故障处理(拒绝),不能让一个慢 Redis 把登录拖死。
const callTimeout = 100 * time.Millisecond

// admitScript 一次判完一个动作涉及的全部(键, 窗口, 次数):先查全部,全部通过才一起计数。
// "计数 >= 次数即被挡"对两种计法都成立:请求类等价于"加一之后 > 次数",失败类就是它的定义。
//
// KEYS 每档一个;ARGV 每档四个:窗口毫秒、次数、是否计数(1/0)、是否只观察(1/0)。
// 返回 {被挡的档序号(0 = 放行), 剩余毫秒, 观察命中的档序号与计数...}。多档被挡取等待最长的。
var admitScript = redis.NewScript(`
local hit, wait = 0, -1
local out = {0, 0}
for i = 1, #KEYS do
  local b = (i - 1) * 4
  local c = tonumber(redis.call('GET', KEYS[i]) or '0')
  if c >= tonumber(ARGV[b + 2]) then
    if ARGV[b + 4] == '1' then
      out[#out + 1] = i
      out[#out + 1] = c
    else
      local t = redis.call('PTTL', KEYS[i])
      if t < 0 then t = tonumber(ARGV[b + 1]) end
      if t > wait then hit, wait = i, t end
    end
  end
end
if hit > 0 then
  return {hit, wait}
end
for i = 1, #KEYS do
  local b = (i - 1) * 4
  if ARGV[b + 3] == '1' and redis.call('INCR', KEYS[i]) == 1 then
    redis.call('PEXPIRE', KEYS[i], ARGV[b + 1])
  end
end
return out
`)

// failScript 给失败类的全部键加一。窗口从首次计数起算,后续失败不续期。
var failScript = redis.NewScript(`
for i = 1, #KEYS do
  if redis.call('INCR', KEYS[i]) == 1 then
    redis.call('PEXPIRE', KEYS[i], ARGV[i])
  end
end
return 1
`)

// Config 是一个应用的限频配置。零值全部走默认。
type Config struct {
	Rules   Rules
	Observe map[string]bool
}

// Item 是一条规则加它的主体。Subject 为空表示这次拿不到这个维度,跳过。
type Item struct {
	Rule    string
	Subject string
	// Log 是写日志用的脱敏主体,空则不写。
	Log string
}

// Blocked 是被挡的结论。Msg 已渲染好,可直接给终端用户。
type Blocked struct {
	Rule  string
	Msg   string
	Retry time.Duration
}

// Guard 判定与计数。
type Guard struct {
	rdb   redis.Scripter
	del   func(ctx context.Context, keys ...string) error
	rules map[string]Rule
	// timeout 取 callTimeout，测试可放宽。
	timeout time.Duration
}

// Option 调整 Guard。
type Option func(*Guard)

// WithDefault 换掉一条规则的默认档位(发码收件人规则的默认值来自系统配置文件)。
func WithDefault(rule string, tiers []Tier) Option {
	return func(g *Guard) {
		if r, ok := g.rules[rule]; ok && len(tiers) > 0 {
			r.Default = tiers
			g.rules[rule] = r
		}
	}
}

// WithCallTimeout 换掉单次调用的超时。生产用默认值；测试连的是远端 Redis，机器忙时 100 毫秒不够。
func WithCallTimeout(d time.Duration) Option {
	return func(g *Guard) { g.timeout = d }
}

// bounded 让超时真正卡住网络读写：go-redis 默认不看 ctx 的期限，只设 ctx 的话，卡住的 Redis 会拖满它自己的 3 秒读超时。
func bounded(rdb redis.UniversalClient, d time.Duration) redis.UniversalClient {
	switch c := rdb.(type) {
	case *redis.Client:
		return c.WithTimeout(d) // 与原客户端共用连接池
	case *redis.ClusterClient:
		opt := *c.Options()
		opt.ReadTimeout, opt.WriteTimeout, opt.ContextTimeoutEnabled = d, d, true
		return redis.NewClusterClient(&opt)
	}
	return rdb
}

// NewGuard 用 fp 的注册表构造 Guard。rdb 可以是单机也可以是集群:集群下一次调用只能含同一主体的档位(见 key)。
func NewGuard(rdb redis.UniversalClient, opts ...Option) *Guard {
	g := &Guard{rules: map[string]Rule{}, timeout: callTimeout}
	for _, r := range Registry() {
		g.rules[r.Key] = r
	}
	for _, o := range opts {
		o(g)
	}
	c := bounded(rdb, g.timeout)
	g.rdb = c
	g.del = func(ctx context.Context, keys ...string) error { return c.Del(ctx, keys...).Err() }
	return g
}

// Defaults 返回规则的默认档位(含 WithDefault 换过的)。
func (g *Guard) Defaults(rule string) []Tier { return g.rules[rule].Default }

// key 的 {} 是集群哈希标签:同一主体的各档落在同一槽。
func key(rule, subject, window string) string {
	return "fp:rl:{" + rule + ":" + subject + "}:" + window
}

type slot struct {
	item   Item
	rule   Rule
	tier   Tier
	window time.Duration
	key    string
	obs    bool
}

// slots 展开成档位。配错的档位退回默认值并报错:配错不能变成不限频。
func (g *Guard) slots(cfg Config, items []Item) ([]slot, error) {
	var out []slot
	for _, it := range items {
		r, ok := g.rules[it.Rule]
		if !ok {
			return nil, errors.New("ratelimit: 未知规则 " + it.Rule)
		}
		if it.Subject == "" {
			if r.Dim == DimIP {
				slog.Warn("ratelimit: 拿不到来源 IP,跳过 IP 维度", "rule", it.Rule)
			}
			continue
		}
		obs := r.Observe
		if v, ok := cfg.Observe[it.Rule]; ok {
			obs = v
		}
		expanded, err := expand(cfg.Rules[it.Rule])
		if len(expanded) == 0 || err != nil {
			if err != nil {
				slog.Error("ratelimit: 规则配错,按默认值执行", "rule", it.Rule, "err", err)
			}
			if expanded, err = expand(r.Default); err != nil {
				return nil, fmt.Errorf("ratelimit: 规则 %s 的默认值非法: %w", it.Rule, err)
			}
		}
		for _, s := range expanded {
			s.item, s.rule, s.obs = it, r, obs
			s.key = key(it.Rule, it.Subject, FormatWindow(s.window))
			out = append(out, s)
		}
	}
	return out, nil
}

func expand(tiers []Tier) ([]slot, error) {
	out := make([]slot, 0, len(tiers))
	for _, t := range tiers {
		w, err := ParseWindow(t.Window)
		if err != nil {
			return nil, err
		}
		if t.Limit < 0 {
			return nil, fmt.Errorf("次数 %d 不能为负", t.Limit)
		}
		out = append(out, slot{tier: t, window: w})
	}
	return out, nil
}

// Admit 判断一个动作能不能做:请求类的计一次,失败类的只查。一次 Redis 往返,任何一档超限则都不计。
// 返回 err 表示 Redis 故障或超时,调用方必须拒绝。
func (g *Guard) Admit(ctx context.Context, cfg Config, items ...Item) (*Blocked, error) {
	ss, err := g.slots(cfg, items)
	if err != nil || len(ss) == 0 {
		return nil, err
	}
	keys := make([]string, len(ss))
	argv := make([]any, 0, len(ss)*4)
	for i, s := range ss {
		keys[i] = s.key
		argv = append(argv, s.window.Milliseconds(), s.tier.Limit, flag(s.rule.Kind == KindRequest), flag(s.obs))
	}
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	res, err := admitScript.Run(ctx, g.rdb, keys, argv...).Int64Slice()
	if err != nil {
		return nil, fmt.Errorf("ratelimit: 执行限频脚本: %w", err)
	}
	if len(res) < 2 || len(res)%2 != 0 {
		return nil, fmt.Errorf("ratelimit: 限频脚本返回 %d 个值", len(res))
	}
	for i := 2; i+1 < len(res); i += 2 {
		s := ss[res[i]-1]
		slog.Warn("ratelimit: 观察命中(未拦截)", "rule", s.item.Rule, "dim", s.rule.Dim, "subject", s.item.Log,
			"window", s.tier.Window, "limit", s.tier.Limit, "count", res[i+1])
	}
	if res[0] == 0 {
		return nil, nil
	}
	s := ss[res[0]-1]
	retry := time.Duration(res[1]) * time.Millisecond
	slog.Warn("ratelimit: 已拦截", "rule", s.item.Rule, "dim", s.rule.Dim, "subject", s.item.Log,
		"window", s.tier.Window, "limit", s.tier.Limit, "retryMs", res[1])
	return &Blocked{Rule: s.item.Rule, Msg: render(s.rule.Msg, s.window, s.tier.Limit, retry), Retry: retry}, nil
}

// Fail 给失败类规则加一。请求类的项忽略:它们在 Admit 里已经计过。
func (g *Guard) Fail(ctx context.Context, cfg Config, items ...Item) error {
	ss, err := g.slots(cfg, items)
	if err != nil {
		return err
	}
	var keys []string
	var argv []any
	for _, s := range ss {
		if s.rule.Kind == KindFail {
			keys = append(keys, s.key)
			argv = append(argv, s.window.Milliseconds())
		}
	}
	if len(keys) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	if err := failScript.Run(ctx, g.rdb, keys, argv...).Err(); err != nil {
		return fmt.Errorf("ratelimit: 记失败次数: %w", err)
	}
	return nil
}

// Reset 清掉声明了"成功后清零"的规则的计数。没有这样的规则时不碰 Redis。
func (g *Guard) Reset(ctx context.Context, cfg Config, items ...Item) error {
	var kept []Item
	for _, it := range items {
		if g.rules[it.Rule].ResetOnSuccess {
			kept = append(kept, it)
		}
	}
	ss, err := g.slots(cfg, kept)
	if err != nil || len(ss) == 0 {
		return err
	}
	keys := make([]string, len(ss))
	for i, s := range ss {
		keys[i] = s.key
	}
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	if err := g.del(ctx, keys...); err != nil {
		return fmt.Errorf("ratelimit: 清零: %w", err)
	}
	return nil
}

// HashSubject 把用户自由输入的主体(账号名、收件人)压成定长:否则超长随机账号名能造出任意大的键。
func HashSubject(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:16])
}

func flag(b bool) int {
	if b {
		return 1
	}
	return 0
}

type ipKey struct{}

// WithIP 把终端来源 IP 放进 ctx。没有 IP 参数的 service 入口从这里取。
func WithIP(ctx context.Context, ip string) context.Context {
	return context.WithValue(ctx, ipKey{}, ip)
}

// IPFrom 取 WithIP 放的地址,没有返回空串。
func IPFrom(ctx context.Context) string {
	ip, _ := ctx.Value(ipKey{}).(string)
	return ip
}
