// Package config 解析 fp 的系统配置——存在数据库 system_config 表里的
// YAML 原文，字段树与 YAML 的字段树 1:1 同构，中间没有映射层——加了字段
// 却忘了映射是这类加载器最常见的漏，同构就没有这个漏可犯。代价是每个
// 字段都必须显式写 yaml tag：yaml.v3 的默认规则是把字段名整个小写，
// AccountDeletion 会变成 accountdeletion 而不是 account_deletion。
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config 是 fp 进程的系统配置（不含 postgres/redis/env——这三项必须来自
// 环境变量 FP_POSTGRES_URL/FP_REDIS_URL/FP_ENV，读系统配置本身就要先连上
// 数据库，见 docs/superpowers/specs/2026-09-21-fp-system-config-design.md
// 第三节）。
type Config struct {
	// Env 不从 YAML 读（yaml:"-"）：由 Parse 的 env 参数直接赋值，来源是
	// FP_ENV 环境变量。这里如果还留一个 yaml:"env" 的口子，会出现两个
	// 都能改 env 的入口、谁说了算说不清楚；系统配置 YAML 里如果还写着
	// env:，KnownFields(true) 会把它当未知键报错，逼着改成 FP_ENV。
	Env  string `yaml:"-"`
	Log  Log    `yaml:"log"`
	HTTP Listen `yaml:"http"` // 管理控制台
	GRPC Listen `yaml:"grpc"` // SDK 接入
	// LegacyBootstrapAdmin 只为兼容：首个管理员固定建成 admin/admin(admin 表为空时),不再可配;
	// 存量系统配置里还有这段, KnownFields(true) 下直接删字段会解析失败。读进来、丢掉, ToYAML 不再输出。
	LegacyBootstrapAdmin any `yaml:"bootstrap_admin,omitempty"`
	// PublicURL 是 fp 对公网的地址（如 https://fp.example.com），三方扫码登录用它拼回调地址。
	// 微信开放平台的「授权回调域」要填它的域名。不用扫码登录可以不填。
	PublicURL string `yaml:"public_url"`
	// AccountDeletion 是用户注销的参数。
	AccountDeletion AccountDeletion `yaml:"account_deletion"`
	// LegacyVerifyCode 只为兼容：verify_code 段已废弃（发码频率改在应用的「限频规则」里，邮件模板固定），
	// 但存量系统配置里还有它，KnownFields(true) 下直接删字段会解析失败。读进来、丢掉，ToYAML 不再输出。
	LegacyVerifyCode any `yaml:"verify_code,omitempty"`
	// OSS 是对象存储（头像等用户上传的文件）。Bucket 留空表示没配，依赖它的接口返回不可用。
	OSS OSS `yaml:"oss"`
	// AccountAPI 是终端用户账号接口（/api/account）的参数。
	AccountAPI AccountAPI `yaml:"account_api"`
	// LegacySMS 只为兼容：Parse 开着 KnownFields(true)，而存量系统配置的第一版是
	// seedDefaultsYAML 把默认值整份写进去的，里面带着 sms: 段。直接删字段会让这些
	// 库启动时解析失败；版本快照又不允许改写。读进来、丢掉；omitempty 保证 ToYAML
	// 不再输出它。
	LegacySMS any `yaml:"sms,omitempty"`
}

// OSS 是阿里云对象存储的接入参数。
type OSS struct {
	AccessKeyID     string `yaml:"access_key_id"`
	AccessKeySecret string `yaml:"access_key_secret"`
	Bucket          string `yaml:"bucket"`
	Endpoint        string `yaml:"endpoint"`
	// FileURL 是文件对外地址前缀（通常是 CDN 域名）；留空用 https://{bucket}.{endpoint}。
	FileURL string `yaml:"file_url"`
}

// AccountAPI 是终端用户账号接口的参数。
type AccountAPI struct {
	// TrustedProxies 是网关的地址（单个 IP 或 CIDR）。只有从这些地址直连来的请求才认 X-Forwarded-For，
	// 否则客户端自己写一个头就能冒充任意 IP。填了之后不是从这些地址来的账号接口请求一律 404，
	// 免得绕过网关直连 fp、随意填 Host 冒充应用的域名。留空表示一律用直连地址、不拦来源——fp 在网关后面时要填。
	TrustedProxies []string `yaml:"trusted_proxies"`
	// AvatarMaxMB 是头像上传上限（整数 MB，1..10），必填，见 CheckRequired。
	AvatarMaxMB AvatarMaxMB `yaml:"avatar_max_mb,omitempty"`

	proxies []netip.Prefix
}

// avatarMaxMBLimit 只防手滑：上限再大，头像也就几十 KB。
const avatarMaxMBLimit = 10

// AvatarMaxMB 没有默认值：线上跑的数必须在系统配置里看得到。0 = 没配。
type AvatarMaxMB int

func (m *AvatarMaxMB) UnmarshalYAML(n *yaml.Node) error {
	// 按原文认整数: yaml 会把 1.5 静默截成 1。
	v, err := strconv.Atoi(n.Value)
	if n.Kind != yaml.ScalarNode || err != nil || v < 1 || v > avatarMaxMBLimit {
		return fmt.Errorf("config: account_api.avatar_max_mb 应为 1..%d 的整数，收到 %q", avatarMaxMBLimit, n.Value)
	}
	*m = AvatarMaxMB(v)
	return nil
}

// Bytes 是换算成字节的上限。
func (m AvatarMaxMB) Bytes() int64 { return int64(m) << 20 }

// Proxies 返回解析好的 TrustedProxies（Parse 已校验过）。
func (a AccountAPI) Proxies() []netip.Prefix { return a.proxies }

func parseProxies(in []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(in))
	for _, raw := range in {
		raw = strings.TrimSpace(raw)
		if p, err := netip.ParsePrefix(raw); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(raw)
		if err != nil {
			return nil, fmt.Errorf("config: account_api.trusted_proxies 里的 %q 不是 IP 或 CIDR", raw)
		}
		out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
	}
	return out, nil
}

type Log struct {
	Level string `yaml:"level"` // debug / info / warn / error
}

// AccountDeletion 是用户注销的参数。
type AccountDeletion struct {
	// CoolingOffDays 是冷静期天数：提交注销后这么多天内用该账号登录即撤销注销，期满永久删除。
	// 隐私政策承诺"15 个工作日内处理"，默认 7 天落在承诺之内；调长之前先核对对外承诺。
	CoolingOffDays int `yaml:"cooling_off_days"`
}

// DefaultCoolingOffDays 是 account_deletion.cooling_off_days 的默认值。
const DefaultCoolingOffDays = 7

type Listen struct {
	Addr string `yaml:"addr"`
}

// IsProd 报告当前是否为生产环境。
func (c *Config) IsProd() bool { return strings.EqualFold(c.Env, "prod") }

// Parse 解析系统配置表里存的 YAML 原文，填默认值并校验必填项。yamlText
// 为空（系统配置表还没有任何版本、或者存过一份空文本）按"什么都没覆盖"
// 处理，返回全部默认值——不是错误：首次启动系统配置表必然是空的，这是
// 正常状态。
//
// env 来自 FP_ENV 环境变量（调用方用 config.EnvOr("FP_ENV", "DEV") 取，
// 空串时那个函数已经落到 "DEV"），这里再兜一层空串保护纯粹是防御性的，
// 不指望真的用到。
func Parse(yamlText string, env string) (*Config, error) {
	if env == "" {
		env = "DEV"
	}
	// 先填默认值再解码：yaml.v3 只写文档里出现过的字段，没出现的原样
	// 保留，于是"默认值"这件事不需要任何额外的 applyDefaults 逻辑。
	c := &Config{
		Env:  env,
		Log:  Log{Level: "info"},
		HTTP: Listen{Addr: ":8080"},
		GRPC: Listen{Addr: ":9090"},

		AccountDeletion: AccountDeletion{CoolingOffDays: DefaultCoolingOffDays},
	}

	dec := yaml.NewDecoder(strings.NewReader(yamlText))
	// 拼错的键当场报错，不静默回落到默认值——与 internal/httpapi 的
	// decodeJSON 开 DisallowUnknownFields 同一条纪律。
	dec.KnownFields(true)
	// 空文本解码返回 io.EOF，不是错误——它只是"什么都没覆盖"。
	var err error
	if err = dec.Decode(c); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("config: 解析系统配置: %w", err)
	}
	// 旧 sms 段读进来只是为了过 KnownFields；不丢掉的话，ToYAML 会把其中
	// 的 access_key_secret 原样写回库里。
	c.LegacySMS = nil
	c.LegacyVerifyCode = nil
	c.LegacyBootstrapAdmin = nil
	if c.PublicURL, err = normalizePublicURL(c.PublicURL); err != nil {
		return nil, err
	}
	// 0 天意味着提交即删、登录撤销的口子形同虚设，按写错处理而不是照办。
	if c.AccountDeletion.CoolingOffDays < 1 {
		return nil, fmt.Errorf("config: account_deletion.cooling_off_days 至少为 1，收到 %d", c.AccountDeletion.CoolingOffDays)
	}
	if c.AccountAPI.proxies, err = parseProxies(c.AccountAPI.TrustedProxies); err != nil {
		return nil, err
	}
	return c, nil
}

// CheckRequired 检查必填项。不放进 Parse：Parse 也用来解析只关心个别段的配置（子命令、测试）。
// 启动与控制台保存都要过它，没配就拒绝启动——系统配置存在库里，起不来时只能直接改库。
func CheckRequired(c *Config) error {
	if c.AccountAPI.AvatarMaxMB == 0 {
		return fmt.Errorf("config: 系统配置缺 account_api.avatar_max_mb(头像上传上限,1..%d 的整数 MB)", avatarMaxMBLimit)
	}
	return nil
}

// ToYAML 把 c 序列化成系统配置表能存的 YAML 原文。用于系统配置表还没有
// 任何版本时，把首次启动解析出来的默认值整份写回数据库，让「系统
// 配置」页面第一次打开就是一份能直接改的真实内容，而不是一个空编辑框
// 加一段前端 placeholder 提示。
//
// Env 不会出现在输出里（yaml:"-"）——它只能来自 FP_ENV，这里如果把它也
// 写回 YAML，会让人误以为改这个 YAML 里的 env 字段有用。
//
// 缩进用 2 格：yaml.v3 的 Marshal 默认是 4 格，跟这个仓库里其余手写
// YAML（config.example.yaml 时代、前端占位符）的习惯不一致。
func ToYAML(c *Config) (string, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(c); err != nil {
		return "", fmt.Errorf("config: 序列化默认配置: %w", err)
	}
	if err := enc.Close(); err != nil {
		return "", fmt.Errorf("config: 序列化默认配置: %w", err)
	}
	return buf.String(), nil
}

// normalizePublicURL 去掉末尾的 /（之后直接拼 "/oauth/callback"），要求是 http(s) 绝对地址、不带查询串和锚点。
func normalizePublicURL(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("config: public_url 必须形如 https://fp.example.com，收到 %q", raw)
	}
	return raw, nil
}
