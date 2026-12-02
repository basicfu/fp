package domain

// 错误码。机器可读的稳定契约——接入方据此分支判断。
//
// 命名与分组见 docs/superpowers/specs/2026-09-04-fp-error-code-design.md。
// 同一类情形共用一个码，靠 Msg 与 Detail 区分；码的数量刻意收敛，
// 每个都应当是调用方真正会分支判断的东西。
//
// **一经发布不得更名，也不得复用于其他语义。**
//
// 已停用、码值不得再用：SMS_TEMPLATE_MISSING——旧短信发送器随之移除，
// 模板缺失现在由通知中心的 NOTIFY_* 码表达。
// CODE_INVALID 随短信验证码登录回归而恢复，语义不变。
const (
	// 登录与认证。这一组的 Msg 会被接入方直接展示给终端用户。

	// CodeCredentialInvalid 同时覆盖账号不存在、账号类型未开放、密码错误
	// 三种情况，**刻意不拆**——拆开等于给攻击者一个账号枚举预言机。
	CodeCredentialInvalid = "CREDENTIAL_INVALID"
	// CodeCodeInvalid 合并"验证码错误"与"验证码已过期"，同样刻意不拆：
	// 拆开会泄露某个手机号有没有被发过验证码。
	CodeCodeInvalid = "CODE_INVALID"
	// CodeAccountFrozen 只在 user.Status == FROZEN 时使用。
	//
	// 能看到这个码的调用方已经先通过了 Authenticate（凭据校验在
	// CanLogin 之前），所以暴露冻结原因不构成账号枚举泄露。
	// 这个顺序是安全前提，不要调换。
	CodeAccountFrozen = "ACCOUNT_FROZEN"
	// CodeAccountUnavailable 是 CanLogin() 为假但状态不是 FROZEN 时的兜底，
	// 实际就是已注销（DELETED）。
	//
	// 登录时几乎走不到：注销生效时登录标识已被删掉，用原手机号登录会注册成新用户。
	// 对已注销的账号再提交注销（RequestDeletion）回的是它。
	CodeAccountUnavailable = "ACCOUNT_UNAVAILABLE"
	// CodeTokenInvalid 覆盖 token 不存在、已过期、以及被强制下线
	//（改密码/纪元失配）。对使用者而言都是"要重新登录"，不再细分。
	CodeTokenInvalid = "TOKEN_INVALID"
	// CodeDeviceUnverified 是会话绑定设备的应用上，请求没带设备头、设备头与会话的设备不符、签名或时间窗不过，
	// 或 nonce 重放。刻意不细分：客户端的动作都是「按服务端时间校正后重签一次，还不行就重新登录」。
	CodeDeviceUnverified = "DEVICE_UNVERIFIED"
	// CodeKicked 是会话被业务方或管理员按设备移除（撤销原因 kick）后再用它的 token。与 TOKEN_INVALID 分开，
	// 客户端据此提示「已被移出账号」而不是「登录已过期」。
	CodeKicked = "KICKED"
	// CodeLoginCheckUnavailable：登录前问应用认不认设备，没问到（应用没有在线的流、超时、应答不完整）。
	CodeLoginCheckUnavailable = "LOGIN_CHECK_UNAVAILABLE"
	// CodeLoginCheckRejected：应用拒绝了这台设备登录却没给错误码。给了码时原样用应用的码。
	CodeLoginCheckRejected = "LOGIN_CHECK_REJECTED"

	CodeAppDisabled          = "APP_DISABLED"
	CodeAppNotFound          = "APP_NOT_FOUND"
	CodeAppCredentialInvalid = "APP_CREDENTIAL_INVALID"
	// CodeAppMustBeDisabled 是删除应用前置条件不满足：必须先停用才能删，
	// 见 ApplicationService.Delete 的注释。
	CodeAppMustBeDisabled = "APP_MUST_BE_DISABLED"
	CodeConnectorDisabled = "CONNECTOR_DISABLED"
	CodeConnectorUnknown  = "CONNECTOR_UNKNOWN"
	CodeRateLimited       = "RATE_LIMITED"

	// 管理端。

	CodeAdminCredentialInvalid = "ADMIN_CREDENTIAL_INVALID"
	CodeAdminDisabled          = "ADMIN_DISABLED"
	// CodeAdminSessionInvalid 合并"缺少凭据"、"凭据无效或已过期"、
	// "凭据损坏"——后者对使用者没有意义（那是 cookie 被篡改或存储损坏），
	// 差异进 Detail["desc"]。
	CodeAdminSessionInvalid = "ADMIN_SESSION_INVALID"
	// CodeAdminOldPasswordWrong 是改账号时旧密码不对。映射 ErrInvalidArgument（400）
	// 而不是 ErrInvalidCredential（401）：前端对任何 401 都清登录态跳登录页，
	// 输错旧密码不该把人踢出去。
	CodeAdminOldPasswordWrong = "ADMIN_OLD_PASSWORD_WRONG"

	// 参数与校验。

	// CodeInvalidArgument 是通用参数错误。各调用点保留自己的具体文案
	// 作为 Msg——消费方是控制台与 SDK 的参数校验，接入方不会按码细分。
	CodeInvalidArgument = "INVALID_ARGUMENT"
	// CodeConnectorConfigInvalid 的 Detail 带 field（出问题的配置项键），
	// 让控制台将来能把错误定位到具体表单字段上。
	CodeConnectorConfigInvalid = "CONNECTOR_CONFIG_INVALID"
	// CodeConfigValueInvalid 是提交的配置不是一份合法的 YAML（或者顶层不是
	// 映射）。Detail 里带解析错误。
	CodeConfigValueInvalid = "CONFIG_VALUE_INVALID"
	// CodeConfigTypeInvalid 是配置分区取值不合法（不是 DEFAULT/WEB）。
	CodeConfigTypeInvalid = "CONFIG_TYPE_INVALID"
	CodePhoneInvalid      = "PHONE_INVALID"
	CodePasswordTooShort  = "PASSWORD_TOO_SHORT"
	CodePasswordTooLong   = "PASSWORD_TOO_LONG"
	CodeCodeTaken         = "CODE_TAKEN"
	// CodeDomainTaken：域名已被另一个应用占用。
	CodeDomainTaken                = "DOMAIN_TAKEN"
	CodeUnionKeyConflict           = "UNION_KEY_CONFLICT"
	CodeConnectorAlreadyRegistered = "CONNECTOR_ALREADY_REGISTERED"
	CodeConfigVersionConflict      = "CONFIG_VERSION_CONFLICT"
	// CodeNicknameInvalid：昵称去首尾空白后不是 1–32 个字符，或含控制字符、换行。
	CodeNicknameInvalid = "NICKNAME_INVALID"
	// CodeAvatarInvalid：头像超过上限（默认 1 MB），或按文件头识别不是 JPEG / PNG / WebP。
	CodeAvatarInvalid = "AVATAR_INVALID"
	// CodeIdentityTaken：要绑定的手机号、邮箱或微信已属于别的用户。
	CodeIdentityTaken = "IDENTITY_TAKEN"
	// CodeIdentityUnchanged：换绑填的就是本人当前绑定的那个手机号 / 邮箱。
	CodeIdentityUnchanged = "IDENTITY_UNCHANGED"
	// CodeLastIdentity：解绑后账号就没有能登录的方式了。
	CodeLastIdentity = "LAST_IDENTITY"

	// 授权模块。

	CodeRoleNotFound  = "ROLE_NOT_FOUND"
	CodeRoleCodeTaken = "ROLE_CODE_TAKEN"
	// CodeRoleCycle：角色继承成环。拦在写入时，而不是等到编译策略时才炸——
	// 那时整个应用的鉴权会一起挂掉，且错误现场离操作现场很远。
	CodeRoleCycle          = "ROLE_CYCLE"
	CodePermissionNotFound = "PERMISSION_NOT_FOUND"
	CodePermissionKeyTaken = "PERMISSION_KEY_TAKEN"
	// CodePermissionDenied 是 SDK 鉴权失败时返回给业务方的码。
	CodePermissionDenied = "PERMISSION_DENIED"

	// 访问密钥。

	CodeAccessKeyInvalid  = "ACCESS_KEY_INVALID"
	CodeAccessKeyDisabled = "ACCESS_KEY_DISABLED"
	CodeAccessKeyExpired  = "ACCESS_KEY_EXPIRED"
	// CodeAccessKeyNotFound 是控制台按 id 找不到 key；SDK 侧的"AK 不存在"用 CodeAccessKeyInvalid。
	CodeAccessKeyNotFound = "ACCESS_KEY_NOT_FOUND"
	// CodeRoleInUse：删除仍被访问密钥绑定的角色。
	CodeRoleInUse = "ROLE_IN_USE"
	// CodeRoleBuiltin：对内置角色（GUEST / ADMIN）做了不允许的操作。
	CodeRoleBuiltin = "ROLE_BUILTIN"

	// 资源不存在。

	CodeUserNotFound           = "USER_NOT_FOUND"
	CodeIdentityNotFound       = "IDENTITY_NOT_FOUND"
	CodeUnionKeyNotFound       = "UNION_KEY_NOT_FOUND"
	CodeSessionNotFound        = "SESSION_NOT_FOUND"
	CodeConnectorNotConfigured = "CONNECTOR_NOT_CONFIGURED"
	CodeNotifyProviderMissing  = "NOTIFY_PROVIDER_MISSING"
	CodeConfigVersionNotFound  = "CONFIG_VERSION_NOT_FOUND"
	// CodeAvatarTooLarge：直传的头像超过上限。
	CodeAvatarTooLarge = "AVATAR_TOO_LARGE"
	// CodeAvatarNotFound：没有这个哈希的头像——哈希即版本，头像被替换或清除后旧哈希就取不到了。
	CodeAvatarNotFound = "AVATAR_NOT_FOUND"

	// 通知。

	CodeNotifyTemplateNotFound  = "NOTIFY_TEMPLATE_NOT_FOUND"
	CodeNotifyTemplateDisabled  = "NOTIFY_TEMPLATE_DISABLED"
	CodeNotifyTemplateCodeTaken = "NOTIFY_TEMPLATE_CODE_TAKEN"
	CodeNotifyTemplateInvalid   = "NOTIFY_TEMPLATE_INVALID"
	CodeNotifyParamsInvalid     = "NOTIFY_PARAMS_INVALID"
	CodeNotifyRecipientInvalid  = "NOTIFY_RECIPIENT_INVALID"
	CodeNotifyInProgress        = "NOTIFY_IN_PROGRESS"
	CodeNotifyProviderNotFound  = "NOTIFY_PROVIDER_NOT_FOUND"
	CodeNotifyProviderInUse     = "NOTIFY_PROVIDER_IN_USE"
	CodeNotifyProviderInvalid   = "NOTIFY_PROVIDER_INVALID"
	CodeNotifyLinkInvalid       = "NOTIFY_LINK_INVALID"
	CodeNotifySendFailed        = "NOTIFY_SEND_FAILED"
	// CodeNotifyRecipientUnreachable：服务号渠道的收件人没有开启微信通知，或已取关服务号。
	// 业务方按"这个人不收微信通知"跳过即可，不是故障。
	CodeNotifyRecipientUnreachable = "NOTIFY_RECIPIENT_UNREACHABLE"
	// CodeNotifyRecipientRejected：供应商明确说收件地址收不了（邮箱不存在、在无效地址库、格式不对、域名不收信）。
	// 是地址本身的问题，换一家发也一样，不再降级；要让用户回去检查地址，而不是当成故障。
	CodeNotifyRecipientRejected = "NOTIFY_RECIPIENT_REJECTED"
	// CodeWechatMPUnavailable：通知中心里没有启用的服务号（wechat_mp 供应商实例），微信通知整体不可用。
	CodeWechatMPUnavailable = "WECHAT_MP_UNAVAILABLE"
	// CodeObjectStoreUnavailable：系统配置里没配对象存储（oss），头像无法上传。
	CodeObjectStoreUnavailable = "OBJECT_STORE_UNAVAILABLE"
	// CodeVerifyTemplateUnavailable：应用开放了短信登录，但通知中心里的验证码模板还用不了
	// （没建、已停用、变量不是 code、没关联供应商）。与 CONNECTOR_DISABLED（应用没开放这种登录）、
	// NOTIFY_SEND_FAILED（模板配好了但供应商没发出去）是三件要去三个地方处理的事，所以各占一个码。
	CodeVerifyTemplateUnavailable = "VERIFY_TEMPLATE_UNAVAILABLE"

	// 三方扫码登录（微信网站应用等）。

	// CodeOAuthStateInvalid：登录会话不存在、已过期，或不属于调用方应用。用户需要重新发起登录。
	CodeOAuthStateInvalid = "OAUTH_STATE_INVALID"
	// CodeOAuthTicketInvalid：fpTicket 或 bindTicket 无效、过期或已用过。
	CodeOAuthTicketInvalid = "OAUTH_TICKET_INVALID"
	// CodeReturnURLNotAllowed：网页端回跳地址不在该登录方式配置的白名单里。
	CodeReturnURLNotAllowed = "RETURN_URL_NOT_ALLOWED"
	// CodeDesktopModeDisabled：该应用既没配桌面协议也没开桌面轮询，不接受 desktop 模式。
	CodeDesktopModeDisabled = "DESKTOP_MODE_DISABLED"
	// CodeWechatUpstreamFailed：调微信接口失败（code 失效、AppSecret 配错、微信不可达）。
	CodeWechatUpstreamFailed = "WECHAT_UPSTREAM_FAILED"
	// CodePublicURLMissing：系统配置没填 public_url，拼不出微信回调地址。
	CodePublicURLMissing = "PUBLIC_URL_MISSING"

	// CodeRouteNotFound 是路由层的 404：请求的 HTTP 路径不存在。
	// 与"资源不存在"那一组不同——它意味着调用方把 URL 写错了，
	// 而不是某个 id 查不到。
	CodeRouteNotFound = "ROUTE_NOT_FOUND"

	// 内部错误与不变式违背。
	//
	// 编程错误或启动配置错误，接入方分支判断没有意义。它们仍然显式带码
	// （保持"每个对外错误都有码"），但详细信息只进服务端日志、不进
	// Detail——那些消息可能带连接串、SQL、表名。
	CodeInternal = "INTERNAL"
	// CodeServiceUnavailable：依赖（限频用的 Redis 等）不可用而拒绝，稍后重试即可。
	CodeServiceUnavailable = "SERVICE_UNAVAILABLE"
)

// codeSentinels 是码到哨兵的注册表。
//
// 它是**唯一**的映射来源：httpapi 与 grpcapi 都从哨兵推导状态码，
// 而哨兵从这里取。此前两个传输层各写一份 switch、靠注释约定对齐，
// 没有任何测试守住；现在由 TestTransportsAgreeOnEveryCode 断言一致。
var codeSentinels = map[string]error{
	CodeCredentialInvalid:  ErrInvalidCredential,
	CodeCodeInvalid:        ErrInvalidCredential,
	CodeAccountFrozen:      ErrForbidden,
	CodeAccountUnavailable: ErrForbidden,
	CodeTokenInvalid:       ErrUnauthorized,
	CodeDeviceUnverified:   ErrUnauthorized,
	CodeKicked:             ErrUnauthorized,
	// 应用侧不可用不是调用方的错，归 Internal，同 CodeVerifyTemplateUnavailable。
	CodeLoginCheckUnavailable: ErrInternal,
	CodeLoginCheckRejected:    ErrForbidden,

	CodeAppDisabled:          ErrForbidden,
	CodeAppNotFound:          ErrNotFound,
	CodeAppCredentialInvalid: ErrInvalidCredential,
	CodeAppMustBeDisabled:    ErrConflict,
	CodeConnectorDisabled:    ErrForbidden,
	CodeConnectorUnknown:     ErrNotFound,
	CodeRateLimited:          ErrRateLimited,

	CodeAdminCredentialInvalid: ErrInvalidCredential,
	CodeAdminDisabled:          ErrForbidden,
	CodeAdminSessionInvalid:    ErrUnauthorized,
	CodeAdminOldPasswordWrong:  ErrInvalidArgument,

	CodeInvalidArgument:            ErrInvalidArgument,
	CodeConnectorConfigInvalid:     ErrInvalidArgument,
	CodeConfigValueInvalid:         ErrInvalidArgument,
	CodeConfigTypeInvalid:          ErrInvalidArgument,
	CodePhoneInvalid:               ErrInvalidArgument,
	CodePasswordTooShort:           ErrInvalidArgument,
	CodePasswordTooLong:            ErrInvalidArgument,
	CodeCodeTaken:                  ErrConflict,
	CodeDomainTaken:                ErrConflict,
	CodeUnionKeyConflict:           ErrConflict,
	CodeConnectorAlreadyRegistered: ErrConflict,
	CodeConfigVersionConflict:      ErrConflict,
	CodeNicknameInvalid:            ErrInvalidArgument,
	CodeAvatarInvalid:              ErrInvalidArgument,
	CodeAvatarTooLarge:             ErrInvalidArgument,
	CodeIdentityTaken:              ErrConflict,
	CodeIdentityUnchanged:          ErrInvalidArgument,
	CodeLastIdentity:               ErrConflict,

	CodeUserNotFound:           ErrNotFound,
	CodeIdentityNotFound:       ErrNotFound,
	CodeUnionKeyNotFound:       ErrNotFound,
	CodeSessionNotFound:        ErrNotFound,
	CodeConnectorNotConfigured: ErrNotFound,
	CodeNotifyProviderMissing:  ErrNotFound,
	CodeConfigVersionNotFound:  ErrNotFound,
	CodeAvatarNotFound:         ErrNotFound,
	CodeRouteNotFound:          ErrNotFound,

	CodeRoleNotFound:       ErrNotFound,
	CodeRoleCodeTaken:      ErrConflict,
	CodeRoleCycle:          ErrInvalidArgument,
	CodePermissionNotFound: ErrNotFound,
	CodePermissionKeyTaken: ErrConflict,
	CodePermissionDenied:   ErrForbidden,

	CodeAccessKeyInvalid:  ErrUnauthorized,
	CodeAccessKeyDisabled: ErrForbidden,
	CodeAccessKeyExpired:  ErrForbidden,
	CodeAccessKeyNotFound: ErrNotFound,
	CodeRoleInUse:         ErrConflict,
	CodeRoleBuiltin:       ErrInvalidArgument,

	CodeNotifyTemplateNotFound:     ErrNotFound,
	CodeNotifyTemplateDisabled:     ErrForbidden,
	CodeNotifyTemplateCodeTaken:    ErrConflict,
	CodeNotifyTemplateInvalid:      ErrInvalidArgument,
	CodeNotifyParamsInvalid:        ErrInvalidArgument,
	CodeNotifyRecipientInvalid:     ErrInvalidArgument,
	CodeNotifyInProgress:           ErrConflict,
	CodeNotifyProviderNotFound:     ErrNotFound,
	CodeNotifyProviderInUse:        ErrConflict,
	CodeNotifyProviderInvalid:      ErrInvalidArgument,
	CodeNotifyLinkInvalid:          ErrInvalidArgument,
	CodeNotifySendFailed:           ErrInternal,
	CodeNotifyRecipientUnreachable: ErrNotFound,
	CodeNotifyRecipientRejected:    ErrInvalidArgument,
	// 平台侧没配好，同 CodeVerifyTemplateUnavailable 归 Internal。
	CodeWechatMPUnavailable: ErrInternal,
	// 平台侧没配好，同 CodeWechatMPUnavailable 归 Internal。
	CodeObjectStoreUnavailable: ErrInternal,
	// 平台侧没配好，不是调用方的错：归 Internal，SDK 才会把它当"暂不可用"而不是"未授权"。
	CodeVerifyTemplateUnavailable: ErrInternal,

	CodeOAuthStateInvalid:    ErrInvalidCredential,
	CodeOAuthTicketInvalid:   ErrInvalidCredential,
	CodeReturnURLNotAllowed:  ErrInvalidArgument,
	CodeDesktopModeDisabled:  ErrForbidden,
	CodeWechatUpstreamFailed: ErrInternal,
	CodePublicURLMissing:     ErrInternal,

	CodeInternal:           ErrInternal,
	CodeServiceUnavailable: ErrInternal,
}

// SentinelFor 返回某个码登记的哨兵。未登记时第二个返回值为 false。
func SentinelFor(code string) (error, bool) {
	s, ok := codeSentinels[code]
	return s, ok
}

// AllCodes 返回全部已登记的码，供测试遍历。顺序不保证。
func AllCodes() []string {
	out := make([]string, 0, len(codeSentinels))
	for c := range codeSentinels {
		out = append(out, c)
	}
	return out
}
