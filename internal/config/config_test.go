package config

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/basicfu/fp/internal/domain"
)

// TestParseReadsEveryField 逐字段断言，是 yaml tag 的护栏：漏写 tag 的
// 多词字段会被 yaml.v3 按"字段名整个小写"的默认规则映射错位，
// KnownFields(true) 会把它报成"未知键"，只有逐字段断言才抓得住。
//
// env 不在这份 YAML 里——它现在只能来自 Parse 的 env 参数（对应
// FP_ENV 环境变量），YAML 里再写 env: 会被当成未知键拒绝，见
// TestParseRejectsEnvInYAML。
func TestParseReadsEveryField(t *testing.T) {
	cfg, err := Parse(`
log:
  level: debug
http:
  addr: ":18080"
grpc:
  addr: ":19090"
bootstrap_admin:
  user: root
  password: s3cret
`, "prod")
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	for _, tc := range []struct{ name, got, want string }{
		{"env", cfg.Env, "prod"},
		{"log.level", cfg.Log.Level, "debug"},
		{"http.addr", cfg.HTTP.Addr, ":18080"},
		{"grpc.addr", cfg.GRPC.Addr, ":19090"},
		{"bootstrap_admin.user", cfg.BootstrapAdmin.User, "root"},
		{"bootstrap_admin.password", cfg.BootstrapAdmin.Password, "s3cret"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}

// TestParseRejectsEnvInYAML 钉住 env 这个键彻底从系统配置 YAML 的字段树
// 里挪走了——写了就当未知键报错，逼着改用 FP_ENV 环境变量，不留一个
// "两处都能改、谁说了算说不清楚"的口子。
func TestParseRejectsEnvInYAML(t *testing.T) {
	_, err := Parse("env: prod\n", "dev")
	if err == nil {
		t.Fatal("YAML 里的 env: 键应该被当成未知键拒绝")
	}
	if !strings.Contains(err.Error(), "env") {
		t.Errorf("错误信息 %q 里应当出现 env", err)
	}
}

// TestParseEmptyTextUsesAllDefaults 钉住"系统配置表还没有任何版本"这个
// 首次启动的正常状态：空文本不是错误，其余字段全部用零值默认；env 由
// 参数决定，不受这条"默认值"规则影响。
func TestParseEmptyTextUsesAllDefaults(t *testing.T) {
	cfg, err := Parse("", "dev")
	if err != nil {
		t.Fatalf(`Parse("") error = %v`, err)
	}
	if cfg.Env != "dev" {
		t.Errorf("Env = %q, want dev", cfg.Env)
	}
	if cfg.Log.Level != "info" {
		t.Errorf("Log.Level = %q, want info", cfg.Log.Level)
	}
	if cfg.HTTP.Addr != ":8080" {
		t.Errorf("HTTP.Addr = %q, want :8080", cfg.HTTP.Addr)
	}
	if cfg.GRPC.Addr != ":9090" {
		t.Errorf("GRPC.Addr = %q, want :9090", cfg.GRPC.Addr)
	}
}

// TestParseDefaultsEmptyEnvToDEV 是 Parse 自己的防御性兜底：正常情况下
// 调用方（cmd/fp/main.go）已经用 config.EnvOr("FP_ENV", "DEV") 保证 env
// 参数不会是空串，这里只是确认 Parse 自己也不依赖那个保证。
func TestParseDefaultsEmptyEnvToDEV(t *testing.T) {
	cfg, err := Parse("", "")
	if err != nil {
		t.Fatalf(`Parse("", "") error = %v`, err)
	}
	if cfg.Env != "DEV" {
		t.Errorf("Env = %q, want DEV", cfg.Env)
	}
}

// TestParseRejectsUnknownField 是从文件迁到数据库依然保留的能力：拼错的
// 键当场报错，不静默回落到默认值。
func TestParseRejectsUnknownField(t *testing.T) {
	_, err := Parse("log:\n  lvel: debug\n", "dev")
	if err == nil {
		t.Fatal("拼错的键必须报错，不能静默用默认值")
	}
	if !strings.Contains(err.Error(), "lvel") {
		t.Errorf("错误信息 %q 里应当出现拼错的那个键名 lvel", err)
	}
}

// TestIsProd 钉住大小写不敏感与默认值。IsProd 决定管理端 cookie 带不带
// Secure，是个真正有安全后果的判定。
func TestIsProd(t *testing.T) {
	for _, tt := range []struct {
		env  string
		want bool
	}{
		{"prod", true},
		{"PROD", true},
		{"Prod", true},
		{"dev", false},
		{"", false},
		{"production", false}, // 只认 prod，不做前缀匹配
	} {
		if got := (&Config{Env: tt.env}).IsProd(); got != tt.want {
			t.Errorf("Env=%q IsProd() = %v, want %v", tt.env, got, tt.want)
		}
	}
}

// TestToYAMLRoundTrips 钉住 ToYAML 产出的文本能被 Parse 读回来，值不丢——
// cmd/fp/main.go 靠这一点把首次启动解析出来的默认值写回系统配置表。
func TestToYAMLRoundTrips(t *testing.T) {
	cfg, err := Parse(`
log:
  level: debug
http:
  addr: ":18080"
grpc:
  addr: ":19090"
bootstrap_admin:
  user: admin
  password: admin
`, "prod")
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}

	yamlText, err := ToYAML(cfg)
	if err != nil {
		t.Fatalf("ToYAML() error = %v", err)
	}

	got, err := Parse(yamlText, "prod")
	if err != nil {
		t.Fatalf("Parse(ToYAML()) error = %v, yaml = %s", err, yamlText)
	}
	if got.Log.Level != cfg.Log.Level || got.HTTP.Addr != cfg.HTTP.Addr || got.GRPC.Addr != cfg.GRPC.Addr {
		t.Errorf("往返后 log/http/grpc = %+v/%+v/%+v，原始 = %+v/%+v/%+v",
			got.Log, got.HTTP, got.GRPC, cfg.Log, cfg.HTTP, cfg.GRPC)
	}
	if got.BootstrapAdmin != cfg.BootstrapAdmin {
		t.Errorf("往返后 BootstrapAdmin = %+v，期望 %+v", got.BootstrapAdmin, cfg.BootstrapAdmin)
	}
}

// TestToYAMLOmitsEnv 钉住 env 不出现在 ToYAML 的输出里——它只能来自
// FP_ENV，写进系统配置 YAML 会误导人以为改它有用（而且 Parse 现在会把
// YAML 里的 env: 当未知键拒绝，见 TestParseRejectsEnvInYAML）。
func TestToYAMLOmitsEnv(t *testing.T) {
	cfg, err := Parse("", "prod")
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	yamlText, err := ToYAML(cfg)
	if err != nil {
		t.Fatalf("ToYAML() error = %v", err)
	}
	if strings.Contains(yamlText, "env:") {
		t.Errorf("输出里不该出现 env:，得到 %q", yamlText)
	}
}

// 存量库里的系统配置第一版带着 sms: 段，删掉 SMS 配置后它们仍必须能被解析。
func TestParseAcceptsLegacySMSBlock(t *testing.T) {
	yamlText := "log:\n  level: info\nsms:\n  aliyun:\n    access_key_id: \"\"\n    sign_name: x\n"
	if _, err := Parse(yamlText, "dev"); err != nil {
		t.Fatalf("Parse 应接受历史版本里的 sms 段: %v", err)
	}
}

func TestToYAMLNoLongerEmitsSMS(t *testing.T) {
	for _, tc := range []struct{ name, in string }{
		{"全新配置", ""},
		// 旧 sms 段只为通过 KnownFields 才被读进来，Parse 之后必须已经丢掉，
		// 否则 ToYAML 会把其中的 access_key_secret 原样写回库里。
		{"带历史 sms 段的旧配置", "log:\n  level: info\nsms:\n  aliyun:\n    access_key_id: id\n    access_key_secret: legacy-secret\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse(tc.in, "dev")
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			out, err := ToYAML(cfg)
			if err != nil {
				t.Fatalf("ToYAML: %v", err)
			}
			// 只看顶层:verify_code.rate_limit 下面另有一个 sms(发码频率),那不是旧段。
			if strings.HasPrefix(out, "sms:") || strings.Contains(out, "\nsms:") || strings.Contains(out, "legacy-secret") {
				t.Fatalf("系统配置不该再带 sms 段:\n%s", out)
			}
		})
	}
}

func TestParsePublicURL(t *testing.T) {
	cfg, err := Parse("public_url: https://fp.example.com/\n", "DEV")
	if err != nil || cfg.PublicURL != "https://fp.example.com" {
		t.Fatalf("PublicURL = %q, err = %v", cfg.PublicURL, err)
	}
	for _, bad := range []string{"fp.example.com", "ftp://fp.example.com", "https://fp.example.com/?a=1"} {
		if _, err := Parse("public_url: "+bad+"\n", "DEV"); err == nil {
			t.Errorf("public_url %q 应当被拒绝", bad)
		}
	}
}

func TestParseAccountDeletion(t *testing.T) {
	cfg, err := Parse("", "DEV")
	if err != nil || cfg.AccountDeletion.CoolingOffDays != DefaultCoolingOffDays {
		t.Fatalf("默认冷静期 = %d, err = %v, want %d", cfg.AccountDeletion.CoolingOffDays, err, DefaultCoolingOffDays)
	}
	cfg, err = Parse("account_deletion:\n  cooling_off_days: 30\n", "DEV")
	if err != nil || cfg.AccountDeletion.CoolingOffDays != 30 {
		t.Fatalf("冷静期 = %d, err = %v, want 30", cfg.AccountDeletion.CoolingOffDays, err)
	}
	for _, bad := range []string{"0", "-1"} {
		if _, err := Parse("account_deletion:\n  cooling_off_days: "+bad+"\n", "DEV"); err == nil {
			t.Errorf("cooling_off_days %s 应当被拒绝", bad)
		}
	}
}

func TestParseVerifyCodeEmailTemplate(t *testing.T) {
	for text, want := range map[string]string{
		"": DefaultVerifyEmailTemplate,
		"verify_code:\n  email_template: \"  \"\n":       DefaultVerifyEmailTemplate,
		"verify_code:\n  email_template: kk_mail_code\n": "kk_mail_code",
	} {
		cfg, err := Parse(text, "DEV")
		if err != nil {
			t.Fatalf("Parse(%q): %v", text, err)
		}
		if cfg.VerifyCode.EmailTemplate != want {
			t.Errorf("Parse(%q) 邮件模板 = %q, want %q", text, cfg.VerifyCode.EmailTemplate, want)
		}
	}
}

func TestParseOSS(t *testing.T) {
	cfg, err := Parse(`
oss:
  access_key_id: ak
  access_key_secret: sk
  bucket: b
  endpoint: oss-cn-hangzhou.aliyuncs.com
  file_url: https://cdn.example.com/
`, "dev")
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	want := OSS{AccessKeyID: "ak", AccessKeySecret: "sk", Bucket: "b",
		Endpoint: "oss-cn-hangzhou.aliyuncs.com", FileURL: "https://cdn.example.com/"}
	if cfg.OSS != want {
		t.Fatalf("OSS = %+v, want %+v", cfg.OSS, want)
	}
}

// 老库的系统配置没有 oss 段，KnownFields(true) 下必须照常解析、OSS 为零值。
func TestParseWithoutOSSStaysZero(t *testing.T) {
	cfg, err := Parse("log:\n  level: debug\n", "dev")
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if cfg.OSS != (OSS{}) {
		t.Fatalf("OSS = %+v, want zero", cfg.OSS)
	}
}

func TestToYAMLRoundTripsOSS(t *testing.T) {
	cfg, _ := Parse("oss:\n  bucket: b\n  endpoint: e\n  file_url: https://cdn/\n", "dev")
	text, err := ToYAML(cfg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse(text, "dev")
	if err != nil || got.OSS != cfg.OSS {
		t.Fatalf("round trip: %+v, %v", got.OSS, err)
	}
}

func TestParseAccountAPITrustedProxies(t *testing.T) {
	cfg, err := Parse("account_api:\n  trusted_proxies: [\"10.0.0.0/8\", \"192.168.1.5\"]\n", "dev")
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.AccountAPI.Proxies()
	if len(got) != 2 || got[0].String() != "10.0.0.0/8" || got[1].String() != "192.168.1.5/32" {
		t.Fatalf("proxies = %v", got)
	}
	if _, err := Parse("account_api:\n  trusted_proxies: [\"nope\"]\n", "dev"); err == nil {
		t.Fatal("非法地址应报错")
	}
	if cfg, err := Parse("", "dev"); err != nil || len(cfg.AccountAPI.Proxies()) != 0 {
		t.Fatalf("没配时应为空: %v %v", cfg, err)
	}
}

func TestParseAvatarMaxMB(t *testing.T) {
	if int64(DefaultAvatarMaxMB)<<20 != domain.AvatarMaxBytes {
		t.Fatal("默认值应与 domain.AvatarMaxBytes 一致")
	}
	for yml, want := range map[string]AvatarMaxMB{
		"": 1, "account_api:\n  trusted_proxies: []\n": 1, "account_api:\n  avatar_max_mb:\n": 1,
		"account_api:\n  avatar_max_mb: 1\n": 1, "account_api:\n  avatar_max_mb: 10\n": 10, "account_api:\n  avatar_max_mb: 3\n": 3,
		// 写错的退回默认，不拦启动。
		"account_api:\n  avatar_max_mb: 0\n": 1, "account_api:\n  avatar_max_mb: -2\n": 1, "account_api:\n  avatar_max_mb: 11\n": 1,
		"account_api:\n  avatar_max_mb: 1.5\n": 1, "account_api:\n  avatar_max_mb: 2M\n": 1, "account_api:\n  avatar_max_mb: [3]\n": 1,
	} {
		cfg, err := Parse(yml, "dev")
		if err != nil || cfg.AccountAPI.AvatarMaxMB != want {
			t.Errorf("%q: %v %v, want %d", yml, cfg, err, want)
			continue
		}
		text, err := ToYAML(cfg)
		if err != nil || !strings.Contains(text, fmt.Sprintf("avatar_max_mb: %d\n", want)) {
			t.Errorf("ToYAML: %v\n%s", err, text)
		}
		if again, err := Parse(text, "dev"); err != nil || again.AccountAPI.AvatarMaxMB != want {
			t.Errorf("往返 %q: %v", yml, err)
		}
	}
	if b := AvatarMaxMB(3).Bytes(); b != 3<<20 {
		t.Errorf("Bytes = %d", b)
	}
}

func TestParseVerifyCodeRateLimit(t *testing.T) {
	cfg, err := Parse("", "DEV")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.VerifyCode.RateLimit.SMS, DefaultVerifyRateRules()) || !reflect.DeepEqual(cfg.VerifyCode.RateLimit.Email, DefaultVerifyRateRules()) {
		t.Fatalf("没写 rate_limit 时两个渠道都是默认值: %+v", cfg.VerifyCode.RateLimit)
	}
	// 只改邮件:短信不受影响;时长写 Go 格式。
	cfg, err = Parse("verify_code:\n  rate_limit:\n    email:\n      - window: 1m\n        limit: 3\n", "DEV")
	if err != nil {
		t.Fatal(err)
	}
	if want := []RateRule{{Window: time.Minute, Limit: 3}}; !reflect.DeepEqual(cfg.VerifyCode.RateLimit.Email, want) ||
		!reflect.DeepEqual(cfg.VerifyCode.RateLimit.SMS, DefaultVerifyRateRules()) {
		t.Fatalf("rate_limit = %+v", cfg.VerifyCode.RateLimit)
	}
	// 写回 YAML 再读回来不变(首次启动会把默认值整份写进库)。
	text, err := ToYAML(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if back, err := Parse(text, "DEV"); err != nil || !reflect.DeepEqual(back.VerifyCode.RateLimit, cfg.VerifyCode.RateLimit) {
		t.Fatalf("往返: %v %+v", err, back)
	}
	for _, bad := range []string{
		"verify_code:\n  rate_limit:\n    sms: []\n",
		"verify_code:\n  rate_limit:\n    sms:\n      - window: 30s\n        limit: 0\n",
		"verify_code:\n  rate_limit:\n    email:\n      - window: 0s\n        limit: 1\n",
		"verify_code:\n  rate_limit:\n    email:\n      - window: 1m\n        limit: 1\n      - window: 60s\n        limit: 2\n",
		"verify_code:\n  rate_limit:\n    email:\n      - window: abc\n        limit: 1\n",
	} {
		if _, err := Parse(bad, "DEV"); err == nil {
			t.Errorf("Parse(%q) 应报错", bad)
		}
	}
}
