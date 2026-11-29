package service

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"strconv"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"

	"github.com/basicfu/fp/internal/domain"
	"github.com/basicfu/fp/internal/ratelimit"
)

// RateLimitAdmin 是控制台「限频规则」页的读写：DEFAULT 分区 rate_limits 段的表格视图。
type RateLimitAdmin struct {
	apps    *ApplicationService
	configs *ConfigService
	guard   *ratelimit.Guard
}

// NewRateLimitAdmin 构造 RateLimitAdmin。
func NewRateLimitAdmin(apps *ApplicationService, configs *ConfigService, guard *ratelimit.Guard) *RateLimitAdmin {
	return &RateLimitAdmin{apps: apps, configs: configs, guard: guard}
}

// RateRuleView 是页面上的一行。Tiers 为空表示用默认值。
type RateRuleView struct {
	ratelimit.Rule
	Defaults []ratelimit.Tier
	Tiers    []ratelimit.Tier
}

// kkdeskCode 是 kkdesk 应用的 code，它的规则行只给它显示。
const kkdeskCode = "kkdesk"

// List 返回配置版本号与全部行。
func (a *RateLimitAdmin) List(ctx context.Context, appID uuid.UUID) (int64, []RateRuleView, error) {
	seq, _, rules, cfg, err := a.load(ctx, appID)
	if err != nil {
		return 0, nil, err
	}
	out := make([]RateRuleView, 0, len(rules))
	for _, r := range rules {
		v := RateRuleView{Rule: r, Defaults: r.Default, Tiers: cfg.Rules[r.Key]}
		if r.Executor == ratelimit.ExecFP {
			v.Defaults = a.guard.Defaults(r.Key)
		}
		if o, ok := cfg.Observe[r.Key]; ok {
			v.Observe = o
		}
		out = append(out, v)
	}
	return seq, out, nil
}

// Save 改若干条规则的档位，空档位表示恢复默认；没提到的规则与其它配置原样保留。base 是编辑时读到的版本号。
func (a *RateLimitAdmin) Save(ctx context.Context, appID uuid.UUID, base int64, changes map[string][]ratelimit.Tier) (int64, error) {
	seq, raw, rules, _, err := a.load(ctx, appID)
	if err != nil {
		return 0, err
	}
	if seq != base {
		return 0, domain.Failf(domain.ErrConflict, domain.CodeConfigVersionConflict, "配置已被修改，请刷新后重试")
	}
	if len(changes) == 0 {
		return seq, nil
	}
	for key, tiers := range changes {
		i := slices.IndexFunc(rules, func(r ratelimit.Rule) bool { return r.Key == key })
		if i < 0 {
			return 0, domain.Failf(domain.ErrInvalidArgument, domain.CodeInvalidArgument, "没有限频规则 %q", key)
		}
		if len(tiers) == 0 {
			continue
		}
		if err := ratelimit.CheckTiers(tiers); err != nil {
			return 0, domain.Failf(domain.ErrInvalidArgument, domain.CodeInvalidArgument, "%s:%s", rules[i].Label, err.Error())
		}
	}
	block, err := renderRateLimits(raw, changes)
	if err != nil {
		return 0, err
	}
	text, err := domain.ReplaceConfigKey(raw, ratelimit.ConfigKey, block)
	if err != nil {
		return 0, err
	}
	return a.configs.SaveIf(ctx, appID, domain.ConfigTypeDefault, text, true, base)
}

func (a *RateLimitAdmin) load(ctx context.Context, appID uuid.UUID) (seq int64, raw string, rules []ratelimit.Rule, cfg ratelimit.Config, err error) {
	app, err := a.apps.GetByID(ctx, appID)
	if err != nil {
		return 0, "", nil, cfg, err
	}
	cur, err := a.configs.Current(ctx, appID, domain.ConfigTypeDefault)
	if err != nil {
		return 0, "", nil, cfg, err
	}
	top, err := domain.ParseConfigYAML(cur.Value)
	if err != nil {
		return 0, "", nil, cfg, err
	}
	cfg = ratelimit.ParseConfig(top)
	rules = ratelimit.Registry()
	catalog := ratelimit.KKDeskCatalog()
	// code 可能与约定不同，配置里已经用到目录里的规则也算。
	if app.Code == kkdeskCode || slices.ContainsFunc(catalog, func(r ratelimit.Rule) bool { _, ok := cfg.Rules[r.Key]; return ok }) {
		rules = append(rules, catalog...)
	}
	return cur.Seq, cur.Value, rules, cfg, nil
}

// renderRateLimits 在原有 rate_limits 节点上改，未提到的规则连同注释原样保留。
func renderRateLimits(raw string, changes map[string][]ratelimit.Tier) (string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		return "", domain.Fail(domain.ErrInvalidArgument, domain.CodeConfigValueInvalid, "配置不是合法的 YAML").WithDesc("%v", err)
	}
	section := &yaml.Node{Kind: yaml.MappingNode}
	if len(doc.Content) > 0 {
		top := doc.Content[0]
		for i := 0; i+1 < len(top.Content); i += 2 {
			if top.Content[i].Value == ratelimit.ConfigKey && top.Content[i+1].Kind == yaml.MappingNode {
				section = top.Content[i+1]
				section.Style = 0
				section.HeadComment, section.FootComment, section.LineComment = "", "", ""
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(changes)) {
		i := 0
		for i < len(section.Content) && section.Content[i].Value != key {
			i += 2
		}
		tiers := changes[key]
		switch {
		case len(tiers) == 0 && i < len(section.Content):
			section.Content = slices.Delete(section.Content, i, i+2)
		case len(tiers) == 0:
		case i < len(section.Content):
			section.Content[i+1] = tiersNode(tiers)
		default:
			section.Content = append(section.Content, scalar("!!str", key), tiersNode(tiers))
		}
	}
	if len(section.Content) == 0 {
		// 空映射写成 {}：留着键，业务方把它当必填项。
		section.Style = yaml.FlowStyle
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{scalar("!!str", ratelimit.ConfigKey), section}}); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func scalar(tag, v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: v}
}

// tiersNode 写成一行：[{window: 1h, limit: 5}, ...]。
func tiersNode(tiers []ratelimit.Tier) *yaml.Node {
	seq := &yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle}
	for _, t := range tiers {
		seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.MappingNode, Style: yaml.FlowStyle, Content: []*yaml.Node{
			scalar("!!str", "window"), scalar("!!str", t.Window),
			scalar("!!str", "limit"), scalar("!!int", strconv.FormatInt(t.Limit, 10)),
		}})
	}
	return seq
}
