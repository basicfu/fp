package ratelimit_test

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/basicfu/fp/internal/ratelimit"
	"github.com/basicfu/fp/internal/testsupport"
)

func cfg(rule string, tiers ...ratelimit.Tier) ratelimit.Config {
	return ratelimit.Config{Rules: ratelimit.Rules{rule: tiers}}
}

func admit(t *testing.T, g *ratelimit.Guard, c ratelimit.Config, items ...ratelimit.Item) *ratelimit.Blocked {
	t.Helper()
	b, err := g.Admit(context.Background(), c, items...)
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	return b
}

func count(t *testing.T, rdb *redis.Client) int {
	t.Helper()
	keys, err := rdb.Keys(context.Background(), "fp:rl:*").Result()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, k := range keys {
		v, _ := rdb.Get(context.Background(), k).Int()
		n += v
	}
	return n
}

// 任一规则任一档超限,则这个动作涉及的全部计数都不动。
func TestAdmitIsAllOrNothing(t *testing.T) {
	rdb := testsupport.NewTestRedis(t)
	g := ratelimit.NewGuard(rdb, ratelimit.WithCallTimeout(10*time.Second))
	c := ratelimit.Config{Rules: ratelimit.Rules{
		ratelimit.SMSSendTarget: {{Window: "30s", Limit: 1}, {Window: "1h", Limit: 5}},
		ratelimit.SMSSendIP:     {{Window: "1h", Limit: 20}},
	}}
	items := []ratelimit.Item{{Rule: ratelimit.SMSSendIP, Subject: "1.1.1.1"}, {Rule: ratelimit.SMSSendTarget, Subject: "p"}}
	if b := admit(t, g, c, items...); b != nil {
		t.Fatalf("首次应放行: %+v", b)
	}
	before := count(t, rdb)
	b := admit(t, g, c, items...)
	if b == nil || b.Rule != ratelimit.SMSSendTarget {
		t.Fatalf("应被收件人规则挡下: %+v", b)
	}
	if b.Msg != "发送过于频繁，请 30 秒后重试" {
		t.Fatalf("msg = %q", b.Msg)
	}
	if after := count(t, rdb); after != before {
		t.Fatalf("被挡的请求不该计数: %d -> %d", before, after)
	}
}

// 多档同时超限取等待最长的一档。
func TestAdmitRetryIsLongest(t *testing.T) {
	g := ratelimit.NewGuard(testsupport.NewTestRedis(t), ratelimit.WithCallTimeout(10*time.Second))
	c := cfg(ratelimit.AccountDeleteUser, ratelimit.Tier{Window: "1m", Limit: 1}, ratelimit.Tier{Window: "1d", Limit: 1})
	it := ratelimit.Item{Rule: ratelimit.AccountDeleteUser, Subject: "u"}
	admit(t, g, c, it)
	b := admit(t, g, c, it)
	if b == nil || b.Retry < 23*time.Hour {
		t.Fatalf("应取 1d 那一档: %+v", b)
	}
	if b.Msg != "1 天内最多申请 1 次，请稍后再试" {
		t.Fatalf("msg = %q", b.Msg)
	}
}

func TestFailSemantics(t *testing.T) {
	rdb := testsupport.NewTestRedis(t)
	g := ratelimit.NewGuard(rdb, ratelimit.WithCallTimeout(10*time.Second))
	ctx := context.Background()
	c := ratelimit.Config{Rules: ratelimit.Rules{
		ratelimit.PwdFailAccount: {{Window: "15m", Limit: 2}},
		ratelimit.VerifyFailIP:   {{Window: "1d", Limit: 100}},
	}}
	items := []ratelimit.Item{{Rule: ratelimit.PwdFailAccount, Subject: "a"}, {Rule: ratelimit.VerifyFailIP, Subject: "1.1.1.1"}}
	for range 10 {
		if b := admit(t, g, c, items...); b != nil {
			t.Fatalf("只查不计: %+v", b)
		}
	}
	for range 2 {
		if err := g.Fail(ctx, c, items...); err != nil {
			t.Fatal(err)
		}
	}
	b := admit(t, g, c, items...)
	if b == nil || b.Rule != ratelimit.PwdFailAccount || !strings.HasPrefix(b.Msg, "连续登录失败超过 2 次，请 15 分钟后重试") {
		t.Fatalf("第 3 次应被挡: %+v", b)
	}
	if err := g.Reset(ctx, c, items...); err != nil {
		t.Fatal(err)
	}
	if b := admit(t, g, c, items...); b != nil {
		t.Fatalf("清零后应放行: %+v", b)
	}
	if n := count(t, rdb); n != 2 {
		t.Fatalf("只清账号计数,IP 计数应留 2,得到 %d", n)
	}
}

// 失败计数的窗口从首次起算,不能被后续失败续期。
func TestFailWindowIsFixed(t *testing.T) {
	g := ratelimit.NewGuard(testsupport.NewTestRedis(t), ratelimit.WithCallTimeout(10*time.Second))
	c := cfg(ratelimit.PwdFailAccount, ratelimit.Tier{Window: "1s", Limit: 1})
	it := ratelimit.Item{Rule: ratelimit.PwdFailAccount, Subject: "a"}
	_ = g.Fail(context.Background(), c, it)
	time.Sleep(700 * time.Millisecond)
	_ = g.Fail(context.Background(), c, it)
	time.Sleep(400 * time.Millisecond)
	if b := admit(t, g, c, it); b != nil {
		t.Fatalf("原窗口已过应放行: %+v", b)
	}
}

func TestObserveDoesNotBlock(t *testing.T) {
	rdb := testsupport.NewTestRedis(t)
	g := ratelimit.NewGuard(rdb, ratelimit.WithCallTimeout(10*time.Second))
	c := cfg(ratelimit.NotifyQRUser, ratelimit.Tier{Window: "1h", Limit: 1})
	c.Observe = map[string]bool{ratelimit.NotifyQRUser: true}
	it := ratelimit.Item{Rule: ratelimit.NotifyQRUser, Subject: "u"}
	for range 3 {
		if b := admit(t, g, c, it); b != nil {
			t.Fatalf("观察模式不该拦: %+v", b)
		}
	}
	if n := count(t, rdb); n != 3 {
		t.Fatalf("观察模式照常计数,得到 %d", n)
	}
}

func TestEmptySubjectSkipsOnlyThatDim(t *testing.T) {
	rdb := testsupport.NewTestRedis(t)
	g := ratelimit.NewGuard(rdb, ratelimit.WithCallTimeout(10*time.Second))
	admit(t, g, ratelimit.Config{}, ratelimit.Item{Rule: ratelimit.SMSSendIP}, ratelimit.Item{Rule: ratelimit.AccountDeleteUser, Subject: "u"})
	if n := count(t, rdb); n != 1 {
		t.Fatalf("只该计用户维度,得到 %d", n)
	}
}

// 配错、漏配、清空都走默认值,不能变成不限频。
func TestBadConfigFallsBackToDefault(t *testing.T) {
	for name, c := range map[string]ratelimit.Config{
		"漏配":   {},
		"清空":   cfg(ratelimit.AccountDeleteUser),
		"窗口写错": cfg(ratelimit.AccountDeleteUser, ratelimit.Tier{Window: "1w", Limit: 99}),
		"次数为负": cfg(ratelimit.AccountDeleteUser, ratelimit.Tier{Window: "1d", Limit: -1}),
	} {
		t.Run(name, func(t *testing.T) {
			g := ratelimit.NewGuard(testsupport.NewTestRedis(t), ratelimit.WithCallTimeout(10*time.Second))
			it := ratelimit.Item{Rule: ratelimit.AccountDeleteUser, Subject: "u"}
			admit(t, g, c, it)
			admit(t, g, c, it)
			if b := admit(t, g, c, it); b == nil {
				t.Fatal("默认 1d/2,第 3 次应被挡")
			}
		})
	}
}

func TestRedisDownIsError(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
	defer rdb.Close()
	g := ratelimit.NewGuard(rdb)
	start := time.Now()
	if _, err := g.Admit(context.Background(), ratelimit.Config{}, ratelimit.Item{Rule: ratelimit.AccountDeleteUser, Subject: "u"}); err == nil {
		t.Fatal("Redis 不可用必须报错")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("限频调用要短超时,耗时 %v", d)
	}
}

// Redis 连得上但不回话:也必须在短超时内拒绝,不能等 go-redis 自己的 3 秒读超时。
func TestRedisHangIsBounded(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	go func() {
		for {
			if _, err := lis.Accept(); err != nil {
				return
			}
		}
	}()
	rdb := redis.NewClient(&redis.Options{Addr: lis.Addr().String()})
	defer rdb.Close()
	start := time.Now()
	if _, err := ratelimit.NewGuard(rdb).Admit(context.Background(), ratelimit.Config{}, ratelimit.Item{Rule: ratelimit.AccountDeleteUser, Subject: "u"}); err == nil {
		t.Fatal("卡住的 Redis 必须报错")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("耗时 %v", d)
	}
}

func TestParseConfigIsPerRule(t *testing.T) {
	c := ratelimit.ParseConfig(map[string]any{
		"rate_limits": map[string]any{
			"a": []any{map[string]any{"window": "1h", "limit": 3}},
			"b": "oops",
			"c": []any{map[string]any{"window": "1w", "limit": 3}},
			"d": nil,
		},
		"rate_limits_observe": map[string]any{"a": true, "b": "x"},
	})
	if len(c.Rules["a"]) != 1 || len(c.Rules["b"]) != 0 || len(c.Rules["c"]) != 0 || !c.Observe["a"] || c.Observe["b"] {
		t.Fatalf("%+v", c)
	}
}

func TestNormalizeIP(t *testing.T) {
	for in, want := range map[string]string{
		"1.2.3.4": "1.2.3.4", "::ffff:1.2.3.4": "1.2.3.4",
		"2001:db8:1:2:aaaa::1": "2001:db8:1:2::/64", "2001:db8:1:2:bbbb::9": "2001:db8:1:2::/64",
		"fe80::1%en0": "fe80::/64", "": "", "x": "", "1.2.3.4:80": "",
	} {
		if got := ratelimit.NormalizeIP(in); got != want {
			t.Errorf("NormalizeIP(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCheckTiers(t *testing.T) {
	ok := [][]ratelimit.Tier{{{Window: "1h", Limit: 1}}, {{Window: "30s", Limit: 1}, {Window: "1h", Limit: 5}, {Window: "1d", Limit: 10}}}
	bad := [][]ratelimit.Tier{nil, {{Window: "1h", Limit: 0}}, {{Window: "1h", Limit: 5}, {Window: "60m", Limit: 6}},
		{{Window: "1h", Limit: 5}, {Window: "1d", Limit: 5}}, {{Window: "367d", Limit: 1}}, {{Window: "4294967295d", Limit: 1}},
		{{Window: "1s", Limit: 1}, {Window: "2s", Limit: 2}, {Window: "3s", Limit: 3}, {Window: "4s", Limit: 4}}}
	for _, s := range ok {
		if err := ratelimit.CheckTiers(s); err != nil {
			t.Errorf("%v: %v", s, err)
		}
	}
	for _, s := range bad {
		if ratelimit.CheckTiers(s) == nil {
			t.Errorf("%v 应被拒绝", s)
		}
	}
}

func TestRegistryDefaultsAreValidAndUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range append(ratelimit.Registry(), ratelimit.KKDeskCatalog()...) {
		if seen[r.Key] {
			t.Errorf("规则名 %s 重复", r.Key)
		}
		seen[r.Key] = true
		if err := ratelimit.CheckTiers(r.Default); err != nil {
			t.Errorf("%s 默认档位: %v", r.Key, err)
		}
		if r.ResetOnSuccess && r.Kind != ratelimit.KindFail {
			t.Errorf("%s: 只有失败类才有清零", r.Key)
		}
		if strings.Contains(r.Msg, "fp") || r.Group == "" || ratelimit.DimLabel(r.Dim) == "" {
			t.Errorf("%s 声明不完整", r.Key)
		}
	}
}

func TestLoosestTiers(t *testing.T) {
	T := func(w string, n int64) ratelimit.Tier { return ratelimit.Tier{Window: w, Limit: n} }
	got := ratelimit.LoosestTiers([][]ratelimit.Tier{{T("1m", 60), T("1h", 600)}, {T("60s", 90)}})
	if len(got) != 1 || got[0].Limit != 90 || got[0].Window != "1m" {
		t.Fatalf("%v", got)
	}
	if got := ratelimit.LoosestTiers([][]ratelimit.Tier{{T("1m", 60)}, {T("1h", 90)}}); got != nil {
		t.Fatalf("没有共同窗口应返回 nil: %v", got)
	}
}
