// Package ratelimit 是限频:规则在注册表里声明一次,判定、文案和管理页都从那里读;档位按应用配置。
// 不依赖 fp 的存储与领域类型,fp-im 也用它。
package ratelimit

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// Tier 是一档:window 内最多 limit 次。
type Tier struct {
	Window string `json:"window" yaml:"window"`
	Limit  int64  `json:"limit" yaml:"limit"`
}

// Rules 是规则名到档位的映射,对应应用配置的 rate_limits。没写的规则走注册表默认值。
type Rules map[string][]Tier

const (
	MaxTiers = 3
	// MaxWindow 在乘单位之前就挡住溢出:"4294967295d" 乘完会变成负数。
	MaxWindow = 366 * 24 * time.Hour
)

// ParseWindow 解析"正整数 + s/m/h/d",结果在 [1s, MaxWindow]。
func ParseWindow(s string) (time.Duration, error) {
	if len(s) < 2 {
		return 0, fmt.Errorf("窗口 %q 格式不对", s)
	}
	unit, ok := map[byte]time.Duration{'s': time.Second, 'm': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour}[s[len(s)-1]]
	if !ok {
		return 0, fmt.Errorf("窗口 %q 的单位只能是 s/m/h/d", s)
	}
	n, err := strconv.ParseUint(s[:len(s)-1], 10, 32)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("窗口 %q 必须是正整数加单位", s)
	}
	if n > uint64(MaxWindow/unit) {
		return 0, fmt.Errorf("窗口 %q 超过上限 366 天", s)
	}
	return time.Duration(n) * unit, nil
}

// FormatWindow 是 ParseWindow 的逆,取能整除的最大单位。不足一秒的部分向上取整。
func FormatWindow(d time.Duration) string {
	secs := int64((d + time.Second - 1) / time.Second)
	for _, u := range []struct {
		n int64
		s string
	}{{86400, "d"}, {3600, "h"}, {60, "m"}} {
		if secs >= u.n && secs%u.n == 0 {
			return strconv.FormatInt(secs/u.n, 10) + u.s
		}
	}
	return strconv.FormatInt(secs, 10) + "s"
}

// CheckTiers 是保存时的校验:1 到 3 档,窗口与次数都要递增——窗口更长而次数不更大的那一档让前一档失去意义。
func CheckTiers(tiers []Tier) error {
	if len(tiers) == 0 {
		return errors.New("至少要有一档")
	}
	if len(tiers) > MaxTiers {
		return fmt.Errorf("最多 %d 档", MaxTiers)
	}
	var prevWin time.Duration
	var prevLimit int64
	for i, t := range tiers {
		win, err := ParseWindow(t.Window)
		if err != nil {
			return err
		}
		if t.Limit < 1 {
			return fmt.Errorf("第 %d 档的次数必须是正整数", i+1)
		}
		if win <= prevWin {
			return fmt.Errorf("第 %d 档的窗口必须比前一档长", i+1)
		}
		if t.Limit <= prevLimit {
			return fmt.Errorf("第 %d 档的次数必须比前一档大", i+1)
		}
		prevWin, prevLimit = win, t.Limit
	}
	return nil
}

// NormalizeIP 把地址归一成计数主体:IPv4 按 /32,IPv6 按 /64(隐私扩展会让同一台机器不停换后 64 位),
// 映射地址先还原。解不出来返回空串,调用方据此跳过 IP 维度。
func NormalizeIP(s string) string {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil {
		return ""
	}
	a = a.Unmap().WithZone("")
	if a.Is4() {
		return a.String()
	}
	p, err := a.Prefix(64)
	if err != nil {
		return ""
	}
	return p.String()
}

// humanDuration 一律阿拉伯数字加单位(后续国际化只换单位词),向上取整:宁可多等几秒也不让用户提前重试再被拒。
func humanDuration(d time.Duration) string {
	secs := int64((d + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	ceil := func(unit int64) string { return strconv.FormatInt((secs+unit-1)/unit, 10) }
	switch {
	case secs < 60:
		return ceil(1) + " 秒"
	case secs < 3600:
		return ceil(60) + " 分钟"
	case secs < 86400:
		return ceil(3600) + " 小时"
	}
	return ceil(86400) + " 天"
}

// humanWindow 不取整:90s 就是"90 秒",说成"2 分钟"与规则不符。
func humanWindow(d time.Duration) string {
	w := FormatWindow(d)
	unit := map[byte]string{'s': " 秒", 'm': " 分钟", 'h': " 小时", 'd': " 天"}[w[len(w)-1]]
	return w[:len(w)-1] + unit
}

func render(tpl string, window time.Duration, limit int64, retry time.Duration) string {
	return strings.NewReplacer(
		"{limit}", strconv.FormatInt(limit, 10),
		"{window}", humanWindow(window),
		"{retry}", humanDuration(retry),
	).Replace(tpl)
}

// 应用配置里的两个键。
const (
	ConfigKey        = "rate_limits"
	ConfigKeyObserve = "rate_limits_observe"
)

// ParseConfig 从应用配置(DEFAULT 分区解析后的顶层映射)取限频配置。逐条解析:
// 一条写错只让那条走默认,不能连累整张表。
func ParseConfig(top map[string]any) Config {
	cfg := Config{Rules: Rules{}, Observe: map[string]bool{}}
	if m, ok := top[ConfigKey].(map[string]any); ok {
		for name, v := range m {
			tiers, err := decodeTiers(v)
			if err != nil {
				slog.Error("ratelimit: 规则解析失败,按默认值执行", "rule", name, "err", err)
				continue
			}
			cfg.Rules[name] = tiers
		}
	} else if top[ConfigKey] != nil {
		slog.Error("ratelimit: rate_limits 不是映射,全部规则按默认值执行")
	}
	if m, ok := top[ConfigKeyObserve].(map[string]any); ok {
		for name, v := range m {
			if b, ok := v.(bool); ok {
				cfg.Observe[name] = b
			}
		}
	}
	return cfg
}

func decodeTiers(v any) ([]Tier, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var tiers []Tier
	if err := json.Unmarshal(raw, &tiers); err != nil {
		return nil, err
	}
	for _, t := range tiers {
		if _, err := ParseWindow(t.Window); err != nil {
			return nil, err
		}
	}
	return tiers, nil
}
