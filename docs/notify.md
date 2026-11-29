# 通知中心接入文档

业务方只传「模板 code + 收件人 + 变量」；走哪家供应商、文案是什么，全部在 fp 控制台里配置，改配置不用改代码、不用发版。

## 1. 三个概念

- **供应商实例**：一份凭据就是一个实例（一个阿里云账号、一个 telegram bot、一个企业微信机器人 Key……）。同一类型可以建多个。
- **模板**：业务代码引用的一条通知，`code` 由你指定、全局唯一、创建后不可改。创建时选定渠道和模板模式。
- **关联**：模板挂哪些供应商实例，每个实例在这个模板下登记自己的供应商侧模板 ID、优先级和启停。

| 渠道 | 模板模式 | 收件人 | 说明 |
|---|---|---|---|
| `sms` | 供应商模板 | 手机号 | 文案在供应商后台审核，fp 只存原文供核对，发送时传供应商模板 ID + 变量 |
| `email` | 供应商模板或自定义 | 邮箱 | 云厂商邮件要模板；自建 SMTP 直接在 fp 里写内容。目前能真正发邮件的内置类型只有 `smtp`，它只能发自定义模板（见第 5 节） |
| `telegram` | 自定义 | 无 | 发到供应商实例里配置好的 chat |
| `wecom_bot` | 自定义 | 无 | 企业微信群机器人；`@` 成员配置属于模板 |
| `dingtalk_bot` | 自定义 | 无 | 钉钉群机器人；支持加签；`@` 配置属于模板 |
| `webhook` | 自定义 | 无 | 自定义 HTTP 调用，支持 GET / POST |
| `wechat_mp` | 供应商模板 | fp 用户 ID | 微信服务号模板消息。用户要先扫码开启微信通知，见 [服务号通知文档](wechat-mp.md) |

**模板变量**：自定义模板里写 `{name}`，发送时按调用方传的变量替换；JSON 模板里的占位符写在字符串里（如 `"{name}"`）。变量值会按目标格式转义（JSON、HTML、URL），不用自己处理。调用方传的变量必须与模板声明的变量**完全一致**，多了少了都会被拒绝。

## 2. 控制台里怎么配

控制台左侧「通知中心」（展开后有模板 / 供应商 / 发送记录三个子菜单），按顺序配：

1. **供应商**：新建 → 选类型 → 填凭据。各类型要填什么见第 5 节。
2. **模板**：新建 → 选渠道 → 填 code →（邮件选「自定义内容」：内置的 smtp 只能发自定义模板）→ 写内容。短信与云厂商邮件要把供应商后台审核通过的模板原文粘贴进来，变量按原文里的占位符填。
3. 进入模板详情页，**关联供应商**：短信 / 邮件可以关联多个，发送时按优先级从高到低尝试（数字越大越先试，默认 0），同优先级的随机排序，失败自动降级到下一个；IM（telegram / 企业微信 / 钉钉）与 webhook 只能关联一个，不降级。
4. 点「测试发送」，走与业务方完全相同的路径，真的会发出去。结果在「发送记录」。

临时不用某家供应商：在模板详情页把那一行的开关关掉（只影响这个模板），或者在供应商列表里停用整个实例（影响所有引用它的模板）。

## 3. 业务方调用

```go
client, err := fpsdk.New(fpsdk.Options{Addr: addr, AppID: appID, AppSecret: secret})
if err != nil {
    log.Fatal(err)
}

// 短信：收件人是手机号
err = client.Notify().Send(ctx, "login_sms", "13800138000", map[string]string{"code": "123456"})

// IM / webhook：没有收件人，传空串
err = client.Notify().Send(ctx, "order_alert", "", map[string]string{"orderNo": "A1001"})

// 服务号：收件人是 fp 用户 ID
err = client.Notify().Send(ctx, "device_connected", userID, map[string]string{"thing1": "办公室电脑", "time2": "2026-11-20 10:00"})
```

**幂等与重试**：SDK 默认每次调用自动生成一个幂等键。fp 不可达、超时（单次尝试 30 秒）、或上一次相同请求还在处理（`NOTIFY_IN_PROGRESS`）这类瞬时失败，SDK 最多重试两次（指数退避，200ms 起），**整个调用复用同一个键**，服务端据此避免同一条通知因为重试而发出两次。想让业务自己的重试（重跑任务、重放消息）也不重复发送，用业务事件的 ID 当键：

```go
err := client.Notify().Send(ctx, "order_alert", "", params, fpsdk.WithIdempotencyKey("order-A1001-shipped"))
```

同一应用内相同 `code + 键` 发送成功后，24 小时内的重复请求直接返回成功、不再发送；上一次发送失败时键会被释放，重试能真的重发。键按调用方应用隔离，**不含收件人和变量**：同一个应用里不同收件人用了同一个键，会被当成同一条通知，所以业务键要能唯一标识「这一条通知」（如 `order-A1001-shipped`）。键最长 128 字节，超长返回 `INVALID_ARGUMENT`。

## 4. 错误码

这些错误码由 `*fpsdk.Error` 携带：用 `errors.As` 取出，按 `Code` 分支；`Detail` 是 JSON 字符串，可能为空（取法见 [SDK 文档](../sdk/README.md#错误处理)）。

| code | 含义 | 处理 |
|---|---|---|
| `NOTIFY_TEMPLATE_NOT_FOUND` | 模板 code 不存在 | 检查 code |
| `NOTIFY_TEMPLATE_DISABLED` | 模板已停用 | 在控制台启用 |
| `NOTIFY_PARAMS_INVALID` | 变量与模板声明的不一致 | `Detail` 里的 `missing` / `unexpected` 列出缺的与多的 |
| `NOTIFY_RECIPIENT_INVALID` | sms / email / wechat_mp 缺收件人，或 IM / webhook 传了收件人，或收件人超过 254 字节，或 wechat_mp 的收件人不是用户 ID | 按渠道传 |
| `NOTIFY_RECIPIENT_UNREACHABLE` | wechat_mp：这个用户没开启微信通知，或已取关服务号 | 按"不收微信通知"跳过 |
| `WECHAT_MP_UNAVAILABLE` | wechat_mp：通知中心里没有启用的服务号 | 控制台建 `wechat_mp` 供应商并启用 |
| `INVALID_ARGUMENT` | 幂等键超过 128 字节（通用参数错误码，不是通知专属的） | 换一个更短的键 |
| `NOTIFY_PROVIDER_MISSING` | 模板没有可用的供应商（没关联，或全被禁用） | 去模板详情页检查 |
| `NOTIFY_IN_PROGRESS` | 相同幂等键的请求还在处理 | SDK 已自动重试两次仍遇到才会返回；上一次的结果未知。想重试又不重复发送，要用 `WithIdempotencyKey` 传自己的键（见第 3 节） |
| `NOTIFY_RECIPIENT_REJECTED` | 供应商明确拒收这个收件地址（邮箱不存在、在无效地址库、域名写错收不了信），不再降级到下一家 | 让用户检查地址；`smtp` 类型按阿里云邮件推送的退信码判（501、559、561、563、524、526，以及 550/553/554/521 里写明用户不存在的） |
| `NOTIFY_SEND_FAILED` | 全部供应商都失败（认不出是地址问题的拒收也在这里） | 具体原因在控制台「发送记录」，不会回给调用方 |

## 5. 供应商类型与配置

| 类型 | 渠道 | 配置项（🔒 = 密钥，控制台读取时显示为 `********`） |
|---|---|---|
| `aliyun` | sms | `accessKeyId`、`accessKeySecret`🔒、`signName`、`endpoint`（默认 `dysmsapi.aliyuncs.com`） |
| `zhutong` | sms | `username`、`password`🔒、`signature`（要带【】）、`endpoint`（默认 `https://api-shss.zthysms.com`，按账号所在节点改）。模板变量值不能含英文符号，否则被助通拒绝 |
| `smtp` | email | `host`、`port`（默认 465）、`username`、`password`🔒、`from`、`tls`（默认 `ssl`；`ssl` / `starttls` / `none`）。仅支持 AUTH PLAIN。只能发自定义（fp 渲染）模板：关联时不检查与模板模式是否相容，关联了供应商模板的 smtp 实例，发送时会报错并按优先级降级到下一个 |
| `telegram` | telegram | `botToken`🔒、`chatId` |
| `wecom_bot` | wecom_bot | `key`🔒（Webhook 地址里 `key=` 后面那段） |
| `dingtalk_bot` | dingtalk_bot | `accessToken`🔒、`secret`🔒（机器人安全设置选了「加签」才填） |
| `webhook` | webhook | `url`（不能含 `#`）、`secret`🔒（可选） |
| `wechat_mp` | wechat_mp | `appId`、`appSecret`🔒、`token`🔒、`encodingAESKey`🔒（安全模式才填）、`bindReply`、`followReply`。**一个 fp 部署只能建一个**，同时是服务号订阅用的凭据，见 [服务号通知文档](wechat-mp.md) |
| `log` | 任意 | `channel`；只写服务端日志、不真发，仅供本地开发，`FP_ENV` 为 `prod` 时不可用（见下） |

**`log` 与 `FP_ENV`**：`log` 会把收件人、变量和渲染后的内容都写进服务端日志，绝不能出现在有真实数据的环境里。`FP_ENV` 等于 `prod`（不分大小写）时，它在类型列表里不出现、不能新建；库里已有的 `log` 实例不能再关联，已经关联的在发送时按失败的一次尝试处理、不会被调用。`FP_ENV` 不设时缺省是 `DEV`，写成 `production`、`staging` 之类也算非 prod——生产类部署必须显式设 `FP_ENV=prod`。

**开发环境的出口代理**：`FP_ENV` 为 `DEV`（缺省值）时，通知模块发起的全部连接（各家 HTTP 接口、SMTP、阿里云 SDK）都走写死在代码里的 `socks5://10.1.1.4:41282`（`notify.DevProxy`）——运营商与短信供应商按出口 IP 做白名单，开发机的出口不在名单里。域名交给代理解析，所以这时 webhook 的 `url` 填 `localhost` 指的是代理那台机器。其它环境直连。

**webhook 的请求形状**由模板定义：POST 时 body 是渲染后的内容，`Content-Type` 取模板设置；GET 时渲染出的内容作为 query 追加到 `url` 后面。配了 `secret` 时请求头带 `X-Fp-Signature: sha256=<hex>`，值是 `HMAC-SHA256(secret, 被签内容)`，POST 签 body，GET 只签模板渲染出的那段 query，不含 `url` 里原有的参数（`url` 自带参数时，接收方按整条 query 验签会每次失败，要只取追加的那段）。2xx 视为成功，超时 10 秒，不跟随重定向。

## 6. 登录验证码

应用的 `sms_code` 登录方式（短信验证码登录）发验证码走的就是通知中心的短信渠道，所以要先在控制台配好：

1. **模板**：新建 code 为 **`verify_code`** 的短信模板（供应商模板模式），变量只有 **`code`**。文案粘贴供应商后台审核通过的原文，例如「您的验证码是 ${code}」。code 和变量名是 fp 代码里写死的约定，写错了发码会失败。
2. **关联**：模板详情页关联至少一个短信供应商并填供应商侧的模板 ID；多个供应商时按优先级逐家降级，与第 2 节一致。
3. **登录方式**：在应用的「登录方式」里启用 `sms_code`（可以关掉「首次登录自动注册」，关掉后没注册过的手机号即使验证码正确也进不来）。

业务方给已登录用户发的身份校验码（`Users().SendVerifyCode`，见 [user.md 第 9 节](user.md)）短信同样用 `verify_code`；邮件用 email 渠道的 **`verify_code_email`** 模板（变量也只有 `code`，code 可在系统配置 `verify_code.email_template` 改）。

业务方调用见 [SDK 文档](../sdk/README.md#登录--登出)：`auth.SendLoginCode(ctx, phone)` 发码，用户收到后 `auth.Login` 用 `ConnectorType: "sms_code"`、`phone` + `code` 登录。

| 规则 | 值 |
|---|---|
| 验证码 | 6 位数字，5 分钟有效，一次性 |
| 校验次数 | 同一个码最多校验 5 次，第 6 次校验起作废（哪怕码是对的，防爆破）。5 次用满之后重发，收到的是新码 |
| 发码频率 | 按收件人计数，短信、邮件各一套，默认值在系统配置 `verify_code.rate_limit.sms` / `.email` 里（改完重启），应用详情「限频规则」页可按应用改（立即生效）；另有按 IP 的上限，默认都是 30 秒 1 条、1 小时 5 条、1 天 10 条。登录、验身份、换绑、设密码共用同一份计数。超出返回 `RATE_LIMITED`，`detail.retryAfterMs` 是剩余等待毫秒数。发送失败同样占用额度：供应商超时但其实已送达的情况不少见，退还额度会让重试绕过上限 |
| 重复发送 | 有效期内再发复用同一个码并续满 5 分钟，不会让用户手里已收到的码作废；被限流的重发更是不会动它 |

**失败**：发不出验证码有三种原因，各占一个错误码，要去的地方也不同：

| 码 | 含义 | 去哪处理 |
|---|---|---|
| `CONNECTOR_DISABLED` | 应用没开放短信登录 | 应用的「登录方式」里启用 `sms_code` |
| `VERIFY_TEMPLATE_UNAVAILABLE` | 应用开放了，但 `verify_code` 模板用不了：没建、已停用、变量不是 `code`、没关联供应商。`detail.reason` 是具体哪一种（通知中心的 `NOTIFY_*` 码） | 通知中心配好模板 |
| `NOTIFY_SEND_FAILED` | 模板配好了，供应商全都没发出去 | 看「发送记录」与供应商 |

后两个都是 gRPC `Internal`（SDK 里是带这个码的 `*fpsdk.Error`，同时满足 `ErrUnavailable`，`fpsdk.WriteError` 回 503），不会是 `NOT_FOUND` 或 `FORBIDDEN`：这是平台侧没配好，不是调用方的问题，业务登录页也不该把它显示成"未授权"。具体原因在 fp 的日志里（`验证码发送失败`）；供应商逐家尝试的结果另在控制台「发送记录」里，模板缺失、已停用、变量不符这类发送前就失败的情况不写发送记录，只有日志。发送记录的 code 列是 `verify_code`，不含验证码值。

**本地开发**：建一个 `log` 类型供应商（`channel` 填 `sms`）关联到 `verify_code`，验证码会打在 fp 的日志里，不用真实短信账号，见 [examples/demo](../examples/demo/README.md)。

## 7. 已知限制

- `Send` 没有频率限制：调用方是已认证的服务端；模板上暂无限流配置，需要时再加。登录验证码另有按手机号的限流，见第 6 节。
- 没有回执回调与后台重试队列：发送是同步的，失败即返回错误。SDK 只自动重试瞬时失败（见第 3 节），`NOTIFY_SEND_FAILED` 不会被重试，要不要重发由业务方决定。
- 幂等不是严格的恰好一次：fp 进程在发送中途崩溃（「处理中」标记最多 60 秒后过期），或某家供应商超时但其实已送达、fp 降级到下一家时，同一条通知可能发出两次。
- 供应商密钥明文存在数据库里（与访问密钥 SK 同一先例），只在控制台读取时脱敏。
- webhook 的 `url` 由控制台管理员配置，不做内网地址过滤；telegram / 企业微信 / 钉钉只发往各自固定的官方接口域名。
- 供应商与模板全局共享、不按应用隔离（幂等键按应用隔离）；任何一个应用的凭据都能发送任意模板，泄露即等于开放了短信 / 邮件额度；发送记录里的「调用方」只记录是哪个应用调的。
- Redis 不可用时带幂等键的调用会失败（SDK 默认总带键，不会退化成不去重）。
- `notify_log` 不自动清理，且含收件人（手机号 / 邮箱），按需自行清理。
- 阿里云调用不响应调用方取消（总上限约 10 秒）。
