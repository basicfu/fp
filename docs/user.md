# 用户资料与头像接入文档

业务服务端用 SDK 的 `client.Users()` 查询、修改用户的个人信息与头像。调用方是用 `AppID` / `AppSecret` 认证的应用，与 `Login`、`Notify().Send` 同一信任模型；fp-im 网关的凭据会被拒绝。

设计背景见 `docs/superpowers/specs/2026-10-12-fp-user-profile-avatar-design.md`。

## 1. 三条规则

**用户全局互通，不与应用关联。** 昵称、性别、头像都属于用户本身。任何应用都可以按 `user_id` 查询、修改任何用户——哪怕他从没在这个应用登录过；一个应用改了，所有应用随之变化。接入同一个 fp 的应用彼此是互信的自家应用，fp 不做"这个用户归不归你管"的判断，这道门由业务方自己把：**只让登录用户改自己的资料**。

**fp 对图片只存不处理。** 不解码、不裁剪、不压缩、不转格式、不去 EXIF（照片里的拍摄位置等元数据会原样保留）。头像多大、什么尺寸、要不要压缩由业务方决定：客户端在上传前压到业务规定的规格，业务服务端校验大小。fp 只做两件事：

- 兜底上限默认 1 MB（SDK 本地按 `fpsdk.AvatarMaxBytes` 拦；服务端取系统配置 `account_api.avatar_max_mb`，见[控制台文档](console.md)）。它只是防止接入方漏了校验，正常头像只有几 KB 到几十 KB，业务方应当设一个严得多的限制。
- 按文件头识别类型，只接受 JPEG、PNG、WebP。不看文件名、不信调用方声明的类型。

**哈希即版本。** `avatar_hash` 是图片原始字节 SHA-256 前 16 字节的十六进制（32 个小写字符）。换头像即换哈希，所以按哈希取到的内容永不变化，可以无限期缓存；客户端也据此判断要不要重新下载。

头像有两个来源，业务方的规则只有一条：`avatar_hash` 非空用它，否则用 `avatar_url`（留给三方登录带来的外部地址，目前不会被写入），都空就显示默认头像。

## 2. 调用

```go
u := client.Users()

p, err := u.Get(ctx, userID)                                       // 查询个人信息
p, err  = u.Update(ctx, userID, fpsdk.UserUpdate{Nickname: &name}) // 改昵称 / 性别，nil 的字段不改
p, err  = u.UpdateAvatar(ctx, userID, imageBytes)                  // 更新头像；传 nil 清除
img, contentType, err := u.Avatar(ctx, hash)                       // 按哈希下载头像
purgeAt, err := u.RequestDeletion(ctx, userID)                     // 提交注销，返回预计永久删除的时间
```

`Update` 与 `UpdateAvatar` 都返回改完的完整资料，不必再查一次。登录返回的 `LoginResult.User.GetAvatarHash()` 也带着头像哈希。

`UserProfile` 的字段：

| 字段 | 说明 |
|---|---|
| `ID` | 用户 ID |
| `Nickname` | 昵称。修改时去首尾空白后须为 1–32 个字符，不含控制字符与换行 |
| `AvatarHash` / `AvatarURL` | 见上面的优先级规则 |
| `Gender` | `MALE`（`fpsdk.GenderMale`）/ `FEMALE`（`fpsdk.GenderFemale`），空串表示未设置。修改时 `UserUpdate.Gender` 指向空串即清空 |
| `Status` | `ACTIVE` / `FROZEN` / `PENDING_DELETE` / `DELETED` |
| `HasPassword` | 是否设过密码。密码哈希与第三方凭据永不返回 |
| `Identities` | 全部登录标识：`Type`（`phone` / `username` / `email` / `wechat_mp` / `wechat_web`）、`Subject`、`LastLoginAt`（从未用它登录过时是零值） |
| `CreatedAt` / `UpdatedAt` | 注册时间、资料最后修改时间 |
| `RegisteredAppID` | 注册来源应用的 `app_id`，见第 5 节 |

**手机号不脱敏。** `Identities[].Subject` 是完整值：调用方是受信任的业务服务端，要不要对终端用户脱敏、怎么脱，由业务方决定。别把 `UserProfile` 原样转给前端。

## 3. 错误码

按 [SDK 的错误处理](../sdk/README.md#错误处理) 取 `*fpsdk.Error`，用 `Code` 分支；`errors.Is` 判哨兵同样有效。

| 码 | 哨兵 | gRPC | 何时 |
|---|---|---|---|
| `USER_NOT_FOUND` | `ErrNotFound` | NotFound | 用户不存在（`userID` 不是 UUID 也算） |
| `AVATAR_NOT_FOUND` | `ErrNotFound` | NotFound | 没有这个哈希的头像——已被替换或清除 |
| `NICKNAME_INVALID` | `ErrInvalidArgument` | InvalidArgument | 昵称不合规 |
| `AVATAR_INVALID` | `ErrInvalidArgument` | InvalidArgument | 图片超过上限（默认 1 MB），或不是 JPEG / PNG / WebP |
| `INVALID_ARGUMENT` | `ErrInvalidArgument` | InvalidArgument | 性别不在取值范围内 |
| `APP_DISABLED` | `ErrForbidden` | PermissionDenied | 调用方应用已停用 |
| `ACCOUNT_FROZEN` | `ErrForbidden` | PermissionDenied | `RequestDeletion`：账号已被冻结，不能注销 |
| `ACCOUNT_UNAVAILABLE` | `ErrForbidden` | PermissionDenied | `RequestDeletion`：账号已注销 |
| （无） | `ErrForbidden` | PermissionDenied | 用了 fp-im 网关的凭据 |
| `APP_CREDENTIAL_INVALID` | `ErrUnauthorized` | Unauthenticated | `AppID` / `AppSecret` 不对 |
| （无） | `ErrUnavailable` | Unavailable 等 | fp 不可达或内部错误 |

这里的 `ErrNotFound` 与 `ErrForbidden` 是业务结论，**不会**像登录那一侧一样被归进 `ErrUnauthorized`——"查无此人"不该让客户端清会话。`fpsdk.WriteError` 把 `ErrNotFound` 回成 404。

超过 1 MB 的图片 SDK 在本地就拒绝（同样是 `AVATAR_INVALID`），不会发给 fp。

这些方法不重试，也不设自己的超时，由调用方的 `ctx` 控制。

## 4. 业务方要写的两个 HTTP 入口

SDK 只做调用与错误映射，不带 HTTP 处理器；fp 也不直接向终端用户提供图片（fp 的 HTTP 只有管理控制台，gRPC 在内网）。业务方自己写上传与下载两个入口：

```go
// 下载：公开，按哈希缓存一年。
mux.HandleFunc("GET /avatar/{hash}", func(w http.ResponseWriter, r *http.Request) {
    img, contentType, err := client.Users().Avatar(r.Context(), r.PathValue("hash"))
    if err != nil {
        fpsdk.WriteError(w, err) // 没有这个哈希 → 404
        return
    }
    w.Header().Set("Content-Type", contentType)
    w.Header().Set("X-Content-Type-Options", "nosniff")
    w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
    _, _ = w.Write(img)
})

// 上传：必须登录，只能改自己的头像。
mux.Handle("PUT /api/me/avatar", auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
    id, _ := fpsdk.IdentityFrom(r.Context())
    if id.UserID == "" {
        fpsdk.WriteError(w, fpsdk.ErrNoToken)
        return
    }
    image, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10)) // 业务自己的上限
    if err != nil {
        http.Error(w, "头像过大", http.StatusRequestEntityTooLarge)
        return
    }
    p, err := client.Users().UpdateAvatar(r.Context(), id.UserID, image)
    if err != nil {
        fpsdk.WriteError(w, err)
        return
    }
    _ = json.NewEncoder(w).Encode(map[string]string{"avatarHash": p.AvatarHash})
})))
```

接入约定（以桌面端为例）：

1. **登录成功**：缓存 `user_id`、昵称、`avatar_hash`。
2. **刷新资料**：每次校验登录态时顺带 `Users().Get`，把最新昵称与 `avatar_hash` 带回客户端；客户端发现 `avatar_hash` 变了才重新下载。
3. **下载**：客户端以哈希为文件名缓存到本地，离线可用。
4. **上传**：客户端先把图片压到业务规定的规格再上传；业务服务端校验登录态和图片大小，通过后调 `Users().UpdateAvatar`。

防止用户刷上传接口是业务方入口的事，fp 不对 SDK 更新头像限流。终端用户直接调账号接口的，见下一小节。

### 账号接口的头像直传

走 fp 账号接口（`/api/account`）的客户端不经业务方：fp 签一张带大小上限的表单，客户端直传 OSS 的正式位置 `avatar/<21 位随机>.<ext>`，OSS 回调 fp 登记。都要带 `X-Account-Api: 2`，开了验签的应用还要 `X-Sign`。

| 接口 | 请求 | 响应 |
|---|---|---|
| `POST /api/account/avatar/sign` | `{"size":字节数,"type":"image/jpeg"}`，类型只认 `image/jpeg` / `image/png` / `image/webp` | `{"id","url","fields","max_bytes","expires_at"}`，登录态轮换时多一个顶层 `token` |
| `POST /api/account/avatar/callback` | OSS 调用，不要登录态 | `{"ok":true,"result":{"avatar":"<新头像完整地址>"}}` 或 `{"ok":false,"code","msg"}` |
| `PUT /api/account/avatar` | 图片字节；空体 = 清除 | 老客户端上传、所有客户端清除头像；上限同上 |

1. 客户端按 `max_bytes` 自检，再对 `url` 发 `multipart/form-data`：`fields` 逐项原样带上，`file` 放最后。票据 15 分钟有效，`expires_at` 是毫秒。
2. 只有 OSS 回 200 且是 `{"ok":true,…}` 才算成功，随后重新取 `/me`。`{"ok":false,…}` 显示 `msg`；其余（超限 400 `EntityTooLarge`、回调失败 203 `CallbackFailed`、409 等）按设计文档「上传结果与提示文案」提示，重试从申请票据开始。
3. 回调里 fp 核对：桶、key 与登记一致，大小在 1..上限，`imageInfo.format` 是 jpg / jpeg / png / webp；都过就登记为头像（Content-Type 取实际格式，`avatar_hash` 是随机 32 位十六进制，老客户端的 `/avatar/{hash}` 照常 302 到新地址），旧头像照常待删。同一 id 再回调返回同一结果。fp 不下载、不读文件头，超限由 OSS 按 policy 拒。

| 码 | 状态码 | 何时 |
|---|---|---|
| `avatar_too_large` | 413（回调里 200） | 超过上限，msg 形如「最大上传图片 1M」 |
| `avatar_invalid` | 400（回调里 200） | 类型不是 JPEG / PNG / WebP，或空文件 |
| `bad_request` | 400（回调里 200） | 申请参数不对；回调的桶、key 与登记不符（msg「上传失败，请重试」） |
| `rate_limited` | 429 | 超过「限频规则」的 `avatar_upload.user`（默认 1 小时 30 次、1 天 100 次） |
| `unavailable` | 503 | 没配对象存储，或暂时故障 |

回调里验签不过回 403、登记不存在回 404、故障或 4 秒内没处理完回 503，OSS 会把它们报成回调失败（203）。验签只说明是某个阿里云用户的 OSS 发的，所以还要上面那些核对。

票据登记在 `avatar_upload` 表（`pending` / `done` / `rejected`）。回调失败时文件已在正式位置、登记停在 `pending`，目前只记录、不自动删：要清理时找 `status = 'pending' AND expires_at < now() - interval '5 minutes'` 的行删对应 `object_key`。

排查：日志按票据 `id` 搜，依次有「头像上传申请」（申请大小、类型、上限、key、回调地址）、「头像回调验签通过 / 失败」（公钥地址、回调里的桶、对象、大小、宽高、格式）、「头像回调与登记不符」（原因）或「直传头像已登记」。签名、policy、表单不进日志。

## 5. 注册来源

`RegisteredAppID` 标出这个用户最初是从哪个应用注册的，**仅供展示与统计，不参与任何权限判断**：

- 登录流程自动建号时（例如短信验证码首次登录），当时那个应用被记为来源，之后登录别的应用不再变。
- 管理员在控制台手动建的号没有来源，为空。
- 来源应用被删除后变为空，用户本身不受影响。
- 迁移 `00018` 之前就存在的用户，按最早登录过的应用回填——回填无法区分"管理员手动建号后首次登录"与"登录时自动建号"，存量数据一律按最早登录的应用算。

## 6. 控制台

用户详情页（`/users/:id`）显示头像与注册来源；头像旁的「清除头像」用于处理违规图片，清除后所有应用里都变回默认头像，图片不保留。用户列表不显示头像。

自动内容审核不在 fp 的范围内，属于业务侧或三方服务。

## 7. 已知限制

- 图片存在数据库里（`user_avatar` 表，一个用户至多一行）。头像是小图，数据库够用；对外只暴露哈希，日后换成对象存储不影响业务方。
- 只存业务方给的那一份，没有多种尺寸。
- 不抓取三方头像（微信等）转存，`avatar_url` 列留给三方登录接入时使用。
- 两个用户传了同一张图时各存一行，不做去重。

## 8. 注销

`RequestDeletion` 由业务服务端在用户确认注销后调用，fp 不再验身份——身份由业务方的登录态保证。

- 账号进入冷静期（`PENDING_DELETE`），他在**所有应用、所有设备**上的会话立即作废。冷静期默认 7 天，系统配置 `account_deletion.cooling_off_days`（至少 1，改了重启生效）。
- 冷静期内用该账号任意方式登录即撤销注销，回到 `ACTIVE`，资料原样还在。
- 已在冷静期内再调一次是幂等的：返回原来的删除时间，不重新计时。
- 期满由 fp 进程里每小时一轮的清理任务生效（多实例各跑各的，行锁跳过不重复）：删全部登录标识与三方绑定（手机号、微信释放，可以重新注册成新用户）、注册来源、角色、头像，清昵称、密码、性别，状态置 `DELETED`。`Get` 此后返回 `Status = DELETED`、没有 `Identities`。
- 生效时只把用户 ID、手机号、微信 UnionID、提交与生效时间写进归档表 `user_deletion_archive`，不经任何接口暴露；生效满 6 个月后连同该用户的登录日志、`DELETED` 墓碑一起删除，此后 `Get` 返回 `USER_NOT_FOUND`。业务方把 `DELETED` 与 `USER_NOT_FOUND` 都当成"已注销"。

## 9. 账号管理：换绑手机号 / 邮箱、绑微信、设密码

给业务方的「个人中心」用。和别的方法一样只认 `userID`，「是本人、已登录」由业务方把关；账号 `FROZEN` 回 `ACCOUNT_FROZEN`、`DELETED` 回 `ACCOUNT_UNAVAILABLE`。

```go
u.SendVerifyCode(ctx, userID, fpsdk.VerifyChannelSMS, "")         // 发到当前手机号；target 非空 = 发到要换绑的新号码 / 邮箱
u.VerifyCode(ctx, userID, fpsdk.VerifyChannelSMS, "", code)       // 校验，成功即作废，不改资料
p, err := u.BindIdentity(ctx, userID, fpsdk.IdentityPhone, newPhone, code) // 验发到新号的码，替换同类标识
p, err  = u.UnbindIdentity(ctx, userID, fpsdk.IdentityWechat)     // 删掉一类标识（phone / email / wechat）
st, err := u.StartBindOAuth(ctx, userID, fpsdk.OAuthStartInput{Mode: fpsdk.OAuthModeWeb, ReturnURL: ret})
r, err := u.ExchangeBindOAuth(ctx, userID, fpTicket)              // 或 PollBindOAuth(ctx, userID, state)
err = u.SetPassword(ctx, userID, password)
```

- **验证码**：6 位、5 分钟、最多试 5 次，只对这个 `userID` 有效、不能拿去登录。限流与 `SendLoginCode` 共用按收件人的计数（30 秒 1 条、1 小时 5 条、1 天 10 条）。短信用模板 `verify_code`，邮件用系统配置 `verify_code.email_template`（默认 `verify_code_email`，email 渠道、变量只有 `code`）。
- **先验旧、再换新**这类流程由业务方编排：`VerifyCode` 旧号码通过后自己记一张短期票据，再 `BindIdentity` 新号码。
- **绑微信**与扫码登录同一套：同一个回调地址、同样的 web / desktop 模式。发起时就绑定了 `userID`，绑定的票据 / state 不能拿去登录，也不能给别的用户用。微信昵称头像只在本次结论里给一次，fp 不存。
- **解绑**：`wechat` 一次删掉全部微信身份（网站应用、移动应用、服务号 openid 及同 unionId 的身份），不影响服务号通知订阅。删完要还能登录：还剩手机号或微信，或者还剩邮箱 / 用户名且设过密码。
- **设密码**：8 个字符起、72 字节封顶，更严的规则业务方自己校验。不撤销任何会话。

| 码 | 哨兵 | 何时 |
|---|---|---|
| `IDENTITY_TAKEN` | `ErrConflict` | 新号码 / 邮箱 / 微信已属别的用户（发码时就会拦） |
| `IDENTITY_UNCHANGED` | `ErrInvalidArgument` | 新号码 / 邮箱就是本人当前绑着的那个（发码时就会拦） |
| `LAST_IDENTITY` | `ErrConflict` | 解绑后没有可登录的方式 |
| `IDENTITY_NOT_FOUND` | `ErrNotFound` | 发码 target 为空但没绑这类标识；解绑的本来就没有 |
| `CODE_INVALID` | `ErrInvalidArgument` | 验证码不对、过期或次数用完 |
| `RATE_LIMITED` | `ErrRateLimited` | 发码太频繁，`Detail` 带 `retryAfterMs` |
| `PHONE_INVALID` / `INVALID_ARGUMENT` | `ErrInvalidArgument` | 手机号 / 邮箱格式不对，channel、type 取值不对 |
| `PASSWORD_TOO_SHORT` / `PASSWORD_TOO_LONG` | `ErrInvalidArgument` | 密码长度 |
| `OAUTH_STATE_INVALID` / `OAUTH_TICKET_INVALID` | `ErrInvalidArgument` | 绑微信的 state / 票据无效、过期、不属于这个用户 |
| `VERIFY_TEMPLATE_UNAVAILABLE` / `NOTIFY_SEND_FAILED` | `ErrUnavailable` | 模板没配好 / 供应商没发出去 |

验证码、票据不对在这里归 `ErrInvalidArgument` 而不是 `ErrUnauthorized`，`fpsdk.WriteError` 回 400，客户端不会因此被踢回登录页；`ErrConflict` 回 409。
