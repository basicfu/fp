package ratelimit

import "time"

type Kind string

const (
	// KindRequest 动作前计一次并判断;KindFail 动作前只查,验证失败后才加一。
	KindRequest Kind = "request"
	KindFail    Kind = "fail"
)

const (
	DimIP = "ip"
	// DimLogin 是登录标识（手机号 / 邮箱 / 用户名），DimAccount 是 kkdesk 的登录账号。
	DimLogin   = "login"
	DimAccount = "account"
	DimTarget  = "target"
	DimUser    = "user"
	DimDevice  = "device"
	DimPeer    = "peer"
	DimHost    = "host"
)

var dimLabels = map[string]string{
	DimIP: "IP", DimLogin: "登录标识", DimAccount: "账号", DimTarget: "收件人", DimUser: "用户",
	DimDevice: "设备", DimPeer: "目标设备", DimHost: "被控端本机",
}

// DimLabel 是维度的展示名。
func DimLabel(dim string) string { return dimLabels[dim] }

// 执行端与引擎,只用于展示。
const (
	ExecFP     = "fp"
	ExecKKDesk = "kkdesk"
	ExecHost   = "host"

	EngineRedis  = "redis"
	EngineMemory = "memory"
	EngineLocal  = "local"
)

// fp 自己执行的规则。键是配置键,发布后不能改名。
const (
	PwdFailAccount    = "pwd_fail.account"
	VerifyFailIP      = "verify_fail.ip"
	SMSSendTarget     = "sms_send.target"
	SMSSendIP         = "sms_send.ip"
	EmailSendTarget   = "email_send.target"
	EmailSendIP       = "email_send.ip"
	WechatLoginIP     = "wechat_login.ip"
	SMSRebindUser     = "sms_rebind.user"
	EmailRebindUser   = "email_rebind.user"
	WechatBindUser    = "wechat_bind.user"
	NotifyQRUser      = "notify_qr.user"
	AccountDeleteUser = "account_delete.user"
	AvatarUploadUser  = "avatar_upload.user"
	IMConnectIP       = "im_connect.ip"
)

// Rule 是一条规则的声明。ResetOnSuccess 写死在代码里、不进配置:让它可配等于允许把"80 次失败加 1 次成功"配成无限重来。
type Rule struct {
	Key, Group, Label, Dim string
	Kind                   Kind
	ResetOnSuccess         bool
	Executor, Engine       string
	// Observe 为真时只记录不拦截,可被应用配置的 rate_limits_observe 覆盖。
	Observe bool
	Default []Tier
	Msg     string
}

// 文案:IP 类和天花板类不写具体次数,不把阈值暴露给攻击者;"连续"只用在会清零的规则上。
const (
	msgSend   = "发送过于频繁，请 {retry}后重试"
	msgApply  = "{window}内最多申请 {limit} 次，请稍后再试"
	msgBusy   = "操作过于频繁，请稍后再试"
	msgVerify = "验证失败次数过多，请稍后再试"
)

// DefaultSendTiers 是发码收件人规则的默认档位,配置文件 verify_code.rate_limit 可换掉它(见 WithDefault)。
func DefaultSendTiers() []Tier { return []Tier{{"30s", 1}, {"1h", 5}, {"1d", 10}} }

// Registry 是 fp 自己的规则,按页面展示顺序。
func Registry() []Rule {
	fp := func(key, group, label, dim string, kind Kind, msg string, tiers ...Tier) Rule {
		return Rule{Key: key, Group: group, Label: label, Dim: dim, Kind: kind, Executor: ExecFP, Engine: EngineRedis, Msg: msg, Default: tiers}
	}
	pwd := fp(PwdFailAccount, "登录与验证", "密码失败", DimLogin, KindFail, "连续登录失败超过 {limit} 次，请 {retry}后重试", Tier{"15m", 5})
	pwd.ResetOnSuccess = true
	return []Rule{
		pwd,
		fp(VerifyFailIP, "登录与验证", "验证失败(密码、短信验证码、邮箱验证码)", DimIP, KindFail, msgVerify, Tier{"1d", 100}),
		fp(WechatLoginIP, "登录与验证", "微信登录", DimIP, KindRequest, msgBusy, Tier{"1m", 30}, Tier{"1h", 300}),
		fp(SMSSendTarget, "发码", "短信发码", DimTarget, KindRequest, msgSend, DefaultSendTiers()...),
		fp(SMSSendIP, "发码", "短信发码", DimIP, KindRequest, msgSend, Tier{"1h", 20}, Tier{"1d", 100}),
		fp(EmailSendTarget, "发码", "邮件发码", DimTarget, KindRequest, msgSend, DefaultSendTiers()...),
		fp(EmailSendIP, "发码", "邮件发码", DimIP, KindRequest, msgSend, Tier{"1h", 20}, Tier{"1d", 100}),
		fp(SMSRebindUser, "账号管理", "短信换绑", DimUser, KindRequest, msgApply, Tier{"1h", 5}, Tier{"1d", 10}),
		fp(EmailRebindUser, "账号管理", "邮箱换绑", DimUser, KindRequest, msgApply, Tier{"1h", 5}, Tier{"1d", 10}),
		fp(WechatBindUser, "账号管理", "微信绑定", DimUser, KindRequest, msgBusy, Tier{"1h", 20}),
		fp(NotifyQRUser, "账号管理", "订阅公众号", DimUser, KindRequest, msgBusy, Tier{"1h", 10}),
		fp(AvatarUploadUser, "账号管理", "上传头像", DimUser, KindRequest, msgBusy, Tier{"1h", 30}, Tier{"1d", 100}),
		fp(AccountDeleteUser, "账号管理", "注销申请", DimUser, KindRequest, msgApply, Tier{"1d", 2}),
		fp(IMConnectIP, "IM", "IM 连接", DimIP, KindRequest, "连接过于频繁，请稍后再试", Tier{"1m", 60}, Tier{"1h", 600}),
	}
}

// KKDeskCatalog 是 kkdesk 服务端和被控端执行的规则,fp 只拿来在页面上展示和编辑,不参与判定。
// 与 kkdesk 仓库 services/server/internal/ratelimit 的注册表一致,改一边要改另一边。
func KKDeskCatalog() []Rule {
	r := func(key, group, label, dim string, kind Kind, engine string, observe bool, msg string, tiers ...Tier) Rule {
		exec := ExecKKDesk
		if engine == EngineLocal {
			exec = ExecHost
		}
		return Rule{Key: key, Group: group, Label: label, Dim: dim, Kind: kind, Executor: exec, Engine: engine, Observe: observe, Msg: msg, Default: tiers}
	}
	pwd := r("call_pwd_fail.target", "密码猜测", "呼叫密码错", DimPeer, KindFail, EngineRedis, false, "连续密码错误超过 {limit} 次，请 {retry}后重试", Tier{"15m", 5})
	pwd.ResetOnSuccess = true
	const exec = "{window}内最多执行 {limit} 次，请稍后再试"
	const pwdMsg = "密码错误次数过多，请稍后再试"
	return []Rule{
		r("call.account", "呼叫", "总呼叫", DimAccount, KindRequest, EngineRedis, true, "呼叫过于频繁，请稍后再试", Tier{"1m", 600}, Tier{"1h", 6000}),
		r("call_request.target", "呼叫", "免密请求", DimPeer, KindRequest, EngineRedis, false, "对方设备当前请求过多，请稍后再试", Tier{"1m", 5}, Tier{"1h", 30}),
		pwd,
		r("call_pwd_fail.account", "密码猜测", "呼叫密码错", DimAccount, KindFail, EngineRedis, true, pwdMsg, Tier{"1d", 100}),
		r("call_pwd_fail.ip", "密码猜测", "呼叫密码错", DimIP, KindFail, EngineRedis, true, pwdMsg, Tier{"1d", 500}),
		r("device_register.ip", "建档与探测", "设备注册", DimIP, KindRequest, EngineRedis, false, msgBusy, Tier{"1m", 10}, Tier{"1h", 100}, Tier{"1d", 300}),
		r("resolve.device", "建档与探测", "设备解析", DimDevice, KindRequest, EngineMemory, true, msgBusy, Tier{"1m", 600}, Tier{"1h", 6000}),
		r("device_add.account", "账号与远程", "添加设备", DimAccount, KindRequest, EngineRedis, false, "{window}内最多添加 {limit} 台设备，请稍后再试", Tier{"1m", 30}, Tier{"1h", 300}),
		r("wake.target", "账号与远程", "远程开机", DimPeer, KindRequest, EngineRedis, false, exec, Tier{"1h", 5}),
		r("remote_cmd.host", "账号与远程", "远程命令(重启、关机、注销、锁屏)", DimHost, KindRequest, EngineLocal, false, exec, Tier{"10m", 3}, Tier{"1d", 20}),
		r("uplink.device", "内存兜底", "上行帧总量", DimDevice, KindRequest, EngineMemory, true, "", Tier{"1m", 3000}, Tier{"1h", 50000}),
		r("device_env", "上报与社区", "设备环境上报", DimDevice, KindRequest, EngineRedis, false, "", Tier{"1h", 120}),
		r("log_report_user", "上报与社区", "用户日志上报", DimDevice, KindRequest, EngineRedis, false, "{window}内最多上报 {limit} 次，请稍后再试", Tier{"1d", 10}),
		r("log_report_system", "上报与社区", "系统日志上报", DimDevice, KindRequest, EngineRedis, false, "", Tier{"1m", 30}, Tier{"1d", 1000}),
		r("crash_device", "上报与社区", "崩溃上报", DimDevice, KindRequest, EngineRedis, false, "", Tier{"1h", 2}, Tier{"1d", 24}),
		r("forum_topic", "上报与社区", "社区发帖", DimUser, KindRequest, EngineRedis, false, "{window}内最多发帖 {limit} 次，请稍后再试", Tier{"1d", 10}),
		r("forum_comment", "上报与社区", "社区评论", DimUser, KindRequest, EngineRedis, false, msgBusy, Tier{"1h", 60}),
		r("forum_image", "上报与社区", "社区传图", DimUser, KindRequest, EngineRedis, false, msgBusy, Tier{"1h", 60}),
	}
}

// LoosestTiers 取几份档位里最宽的:同窗口取最大次数,只保留每一份都有的窗口(谁没有那个窗口,谁就不受它限制)。
// 没有共同窗口时返回 nil,由调用方退回默认值。
func LoosestTiers(sets [][]Tier) []Tier {
	if len(sets) == 0 {
		return nil
	}
	count := map[time.Duration]int{}
	best := map[time.Duration]int64{}
	for _, s := range sets {
		for _, t := range s {
			w, err := ParseWindow(t.Window)
			if err != nil {
				continue
			}
			count[w]++
			best[w] = max(best[w], t.Limit)
		}
	}
	var out []Tier
	for _, t := range sets[0] {
		if w, err := ParseWindow(t.Window); err == nil && count[w] == len(sets) {
			out = append(out, Tier{t.Window, best[w]})
		}
	}
	return out
}
