# 管理控制台

控制台是一个 React SPA，构建产物由 `go:embed` 打进 `fp` 二进制，
部署时不需要额外的静态服务器。

## 构建与运行

    ./scripts/build-web.sh                # 构建前端，产物落在 web/dist/
    export FP_POSTGRES_URL=postgres://postgres:password@127.0.0.1:5432/fp?sslmode=disable
    export FP_REDIS_URL=redis://:password@127.0.0.1:6379/0
    ./scripts/run.sh                      # 起 fp，浏览器打开 http://localhost:8080/

`fp` 只要求这两个环境变量，缺一不启动：

    ERROR fp 启动失败 err="config: 环境变量 FP_POSTGRES_URL 未设置"

`FP_ENV` 是第三个、可选的环境变量，缺省 `DEV`（大小写不敏感）。它决定两件
事：一是生产专属校验（目前有两项：管理端 cookie 带不带 `Secure`；通知中心
仅供开发用的 `log` 供应商类型，`FP_ENV` 不是 `prod` 才能新建），
二是日志要不要同时落盘——`FP_ENV` 不是 `dev` 时，日志除了打 stdout，还会
**同时**写一份到 `/logs` 目录，按天滚动成 `2026-06-11.log` 这种文件名，
默认保留 30 天，超期自动删除；`dev`（缺省值）下只打 stdout，不碰
`/logs`。

其余启动配置（监听地址、首次管理员）不在环境变量或文件里，
存在数据库的「系统配置」表中，通过控制台「系统配置」页面维护——改完需要
重启 fp 才会生效。系统配置表还没有任何版本时（全新库）全部用零值默认
启动，监听地址默认 `:8080`/`:9090`。

`scripts/run.sh` 只读系统环境变量，不读 `.env.local`，这两条连接串要设在
系统环境变量里。

    go build -o fp ./cmd/fp && FP_POSTGRES_URL=... FP_REDIS_URL=... ./fp

**控制台的登录账号**：全新库首次启动时创建 `admin` / `admin`（系统配置里
`bootstrap_admin` 两项都为空时的内置默认值）。账号存在数据库 `admin` 表里，
之后改系统配置不会改已有账号。登录名与密码都可以在控制台右上角「修改密码」
里改，改完会退出所有控制台（包括当前这个），用新的登录名/密码重新登录；
登录时若仍是默认密码，会弹一条可忽略的提示。

**忘记密码**：只有一条路——在服务器上执行 `./fp reset-password`。它把用户名
恢复成 `admin`、密码重置为随机值并打印出来（只显示这一次），同时作废全部
管理端会话。若库里还有旧版本遗留的其他管理员账号，`reset-password` 只保留
最早创建的那一个，其余停用（并改名腾出 `admin`）。容器里二进制叫 `bootstrap`：

    docker exec <容器名> ./bootstrap reset-password

命令读执行它的那个 shell 里的 `FP_POSTGRES_URL` / `FP_REDIS_URL`：`docker exec`
继承容器自己的，裸机上要先设成服务运行时用的同一组值。

**升级前检查（管理员账号）**：旧版本启动时按"用户名是否冲突"判断要不要建管理员，同一个库里可能留下不止一行，其中可能有口令是 `admin` 的 `admin/admin`。先查一遍：

```sql
SELECT username, status, created_at FROM admin ORDER BY created_at;
```

多于一行就是旧版本遗留的；执行一次 `reset-password` 即可收敛（只保留最早的一行，其余停用）。

**没跑过 `build-web.sh` 也能 `go build`**（`web/dist/` 里提交了一个
`.gitkeep`，embed 指令用的是 `all:` 前缀），只是打开控制台会看到一句
"管理控制台前端尚未构建"。

**静态资源挂在 `/static/` 前缀下，走 CDN。** `index.html` 本身（以及它
自己的 `/admin/api/*`）直接连源站，不上 CDN——内容要么每次都会变（HTML
靠 ETag 做条件请求，见下面），要么是带会话的动态数据，缓存了要么没意义
要么有风险。JS/CSS/字体这些静态产物走 CDN：`scripts/build-web.sh` 把
`VITE_ASSET_BASE` 写死成 `https://static.kkdesk.com/fp/`，构建出来的
`index.html` 里 `<script>`/`<link>` 地址直接指向这个 CDN 域名；CDN 那边
把这个路径回源映射到源站的 `/static/` 就行（`internal/httpapi/static.go`
认这个前缀）。

`/static/` 下的文件源站**不设任何 `Cache-Control`**——缓存策略完全交给
CDN 自己配置，源站不替它做决定，避免源站头和 CDN 规则两边对不上、互相
打架。要在没有 CDN 的环境下直接跑（比如本机验收），构建前把
`VITE_ASSET_BASE` 显式设成 `/static/`（相对路径，fp 自己也认这个前缀）
覆盖掉写死的 CDN 地址：

    VITE_ASSET_BASE=/static/ ./scripts/build-web.sh

**`index.html` 本身用 ETag 做条件请求**，不是简单的"不缓存"：
`Cache-Control: no-cache` 只是告诉客户端每次都要来验证一下，服务端会比对
请求带的 `If-None-Match`，内容没变时回 `304 Not Modified`（不带 body），
省下整份 HTML 的传输——这块逻辑在 fp 自己的 Go 代码里，不依赖 CDN。

## 开发

两个终端：

    ./scripts/run.sh                   # 后端，监听 8080
    cd web && npm run dev              # 前端，监听 5173

Vite 把 `/admin/api` 代理到 `localhost:8080`，浏览器看到的仍是同源，
管理端会话 cookie 正常生效。改前端代码有热更新，改后端要重启。

## 测试

    ./scripts/test.sh          # 只跑 Go
    cd web && npm test         # 只跑前端
    ./scripts/test-all.sh      # 两个都跑

## 工具链上的几个坑

这些都是实测踩出来的，与官方文档冲突，改动前端工程配置前先读：

- **tsconfig 里不能有 `baseUrl`**——TypeScript 6 已废弃，写了报 `TS5101`。
  只留 `paths`。shadcn 官方文档目前仍然教你加，别照做。
- **shadcn 加组件必须带命名空间**：`npx shadcn@latest add @shadcn/button`。
  裸名字会静默成功但不生成任何文件。
- **shadcn v4 没有 `form` 组件**，动态表单直接建在 react-hook-form 上。
- `vite.config.ts` 的 `defineConfig` 从 `vitest/config` 导入，不是 `vite`，
  否则 `tsc -b` 报 `TS2769`。
- 测试文件里显式 `import { test, expect } from 'vitest'`，不要依赖
  `globals: true`——它只影响运行时，TypeScript 仍然不认识。

## 页面

| 路径 | 内容 |
|---|---|
| `/login` | 平台管理员登录 |
| `/applications` | 应用列表，新建应用（appSecret 只显示一次）；选中的应用的基本信息、会话策略、登录方式配置就内联在同一页里，不再是单独的详情路由 |
| `/users` | 用户列表，分页 / 关键词 / 状态筛选 |
| `/users/:id` | 身份（含头像与注册来源应用）、角色、在线设备、登录日志、冻结、重置密码、踢设备、清除头像 |
| `/roles` | 角色列表，新建 / 改显示名与继承 / 删除 |
| `/roles/:id` | 授权编辑器：给这个角色勾选某个应用的权限点 |
| `/permissions` | 当前应用（顶部切换器选中的那个）的权限点管理与默认角色 |
| `/access-keys` | 访问密钥列表：新建（Secret 只显示一次）、停用、删除，可按角色筛选 |
| `/access-keys/:id` | 访问密钥详情：基本信息、按应用分组的可调用接口、编辑 |
| `/config` | 当前应用的配置中心：按 DEFAULT / WEB 分区查看与编辑配置项 |
| `/config/versions` | 当前应用的配置版本历史：逐版 diff、回滚到某一版 |
| `/notify/templates` | 通知模板列表：新建（选渠道、定 code、写内容）、删除 |
| `/notify/templates/:code` | 通知模板详情：编辑内容与启停、关联供应商（供应商侧模板 ID、优先级、临时禁用）、测试发送 |
| `/notify/providers` | 通知供应商列表：新建（选类型，表单随类型变化）、启停、删除（仍被模板引用时不能删） |
| `/notify/providers/:id` | 通知供应商详情：编辑备注与配置（secret 显示为掩码，不改动即保持原值），反向查看被哪些模板引用 |
| `/notify/logs` | 通知发送记录：按模板 code、结果筛选；每次供应商尝试一条，不含变量与内容 |
| `/system-config` | fp 自身的系统配置：监听地址、首次管理员（仅 `admin` 表为空时生效）、公网地址 `public_url`、验证码邮件模板与发码频率（`verify_code`，见下），保存后重启生效 |
| `/system-config/versions` | 系统配置版本历史：查看某一版内容、回滚到某一版 |

通知的模型与调用方式见 [通知接入文档](notify.md)。

用户详情页的头像只在用户有 `avatar_hash` 时显示，图片经 `GET /admin/api/avatars/{hash}` 取（要管理员登录态）；旁边的「清除头像」（`DELETE /admin/api/users/{id}/avatar`）用于处理违规图片。用户列表不显示头像，避免一页发几十个图片请求。头像与注册来源的模型见 [用户资料接入文档](user.md)。

授权相关的三处刻意分开放，因为它们的归属不同：

- **角色是全局的**，所以单独一个顶级菜单。「普通用户」这类角色天然跨应用，
  应用专属的角色靠命名区分（商城管理员 / 视频管理员）。
- **权限点属于应用**，所以在应用详情下，和该应用的**默认角色**同一页——
  默认角色决定"新用户零配置能干什么"，与权限点是一件事的两面。
- **给用户分配角色**在用户详情里，因为那是这个用户的属性。

内置角色有两个，都不能删除、不能设父角色，fp 每次启动时补齐（`store.EnsureBuiltinRoles`，已存在的不动）：

- **GUEST**——未登录请求和所有登录用户都拥有它，访问密钥不拥有；只能配「允许」。
- **ADMIN**——持有它的用户或访问密钥跳过权限检查，任何权限点都放行（其他角色的「拒绝」也盖不过它）；不能配置授权，也不能被别的角色继承。

**升级前检查 ADMIN**：库里若已有 code 为 `ADMIN` 的角色，启动时不会覆盖它，持有它的用户和访问密钥会在升级后立刻获得全部权限。升级前先确认 `SELECT * FROM user_role WHERE roles @> ARRAY['ADMIN']` 与 `SELECT * FROM access_key WHERE role_key = 'ADMIN'` 的结果符合预期。

**升级前检查 GUEST**：迁移 `00011_access_key.sql` 用 `INSERT ... ON CONFLICT (key) DO NOTHING` 建这个角色——如果目标 fp 实例的数据库里已经存在一个 key 为 `GUEST` 的角色（不管什么原因建的），迁移不会覆盖它，它现有的全部授权会在迁移跑完的瞬间立刻对所有匿名请求（allow）和所有登录用户（deny）生效，没有任何提示。升级前建议先查一遍：

```sql
SELECT r.key, rp.effect, count(*) FROM role r
LEFT JOIN role_permission rp ON rp.role_id = r.id
WHERE r.key = 'GUEST' GROUP BY 1, 2;
```

有结果就人工核对这些授权是否符合预期，再执行迁移。

授权编辑器（`/roles/:id`）要先选一个应用：角色是全局的、权限点是按应用存的，
把几个应用几百个权限点混在一张表里既没法看也容易误授。选中的应用记在
URL 的 `?app=` 上，刷新和分享链接都能回到同一个视图。

它只列**本角色自己**的授权，不含从父角色继承来的——继承来的在这里取消不了
（那条授权属于父角色），列出来只会让人以为能改。

登录方式配置页是**动态渲染**的：表单字段来自后端每个 connector 的
`ConfigSchema()`（`GET /admin/api/connectors`）。新增一种登录方式时，
后端写好 `ConfigSchema()` 即可，前端不需要任何改动。

## IM 接入

fp-im 是配套的 WebSocket 连接网关。**一个应用在有人明确打开之前连不上它**
——`im_enabled` 默认关，新版 fp 发布后所有现存应用都是关的，对现网零影响。

两件事要在控制台做，顺序不能反：

**1. 生成 IM 网关凭据**（应用管理页 →「IM 接入」页签 → IM 网关凭据卡片）

全库只有一份，所有 fp-im 实例共用——fp-im 是一个服务，不是一群应用。明文
**只在生成后的那个对话框里显示一次**，库里只存 bcrypt 哈希，关掉就再也读不
回来。把它填进每个 fp-im 实例的环境变量：

```bash
export FP_IM_FPSDK_ADDR=grpc://fp.internal:9090   # 走 TLS 用 grpcs://，默认端口 443
export FP_IM_FPSDK_SECRET=<这里>
```

**轮换有一个 10 秒窗口。** 旧凭据在库里立刻失效，但 fp 的凭据缓存会让它最多
再活 10 秒（`grpcapi.DefaultIMSecretCacheTTL`）。日常轮换无所谓；因泄露而轮换
时要知道有这个窗口。

为什么不是"轮换时主动清缓存"：fp 可以多实例部署，主动清只清得掉本实例的，
别的实例照样留满 TTL——要做对就得再走一遍 Redis 广播，为一条凭据引入一整条
中继不划算。短 TTL 零新增管道、跨实例天然一致。

**2. 给需要接入的应用打开 IM**（同一页签的上半部分）

| 参数 | 说明 |
|---|---|
| `连接策略` | `replace` 新连顶旧连 / `reject` 已有连接就拒新 / `limit` 限并发条数 |
| `并发上限` | 只在 `limit` 策略下有意义 |
| `允许访客` | 访客握手不带 token；连接频率见「限频规则」页的 IM 连接 |
| `业务方令牌` | 开启后 client 用 `kind:biz` 握手时，网关回调你的接口验证 |

`业务方令牌` 的回调地址由业务方自己的部署决定（http/https 均可）。回调超时
必须明显小于握手的 5 秒上限：配大了 client 会先被握手超时踢掉，拿到的关闭码
从 4004（该退避重连）变成 4001（该重新登录），方向完全反了。

**关掉 `im_enabled` 不会断开已在线的连接**，只挡新握手。这与「停用应用」
（`status=disabled`）的行为逐字相同——两者都只影响新的认证，不主动撤销
已签发的东西。要立刻踢人用 server SDK 的 `Kick`。

## 短信验证码登录与迁移 00015

短信验证码登录（`sms_code`）曾被整体移除后又恢复。验证码现在经通知中心发出，旧的阿里云直发已经不在。跑过迁移 `00015_remove_sms_code_connector.sql` 的库要留意三点：

- **各应用的 `sms_code` 启用记录被它清掉了，恢复功能不会让它们自己回来。** 要在「应用 → 登录方式」里重新启用 `sms_code`，在那之前业务方调 `SendLoginCode` 得到 `CONNECTOR_DISABLED`。用户记录没动，老用户的手机号身份都在，启用后照常能登录。
- **要先在通知中心配好 `verify_code` 模板和短信供应商**，否则发码返回 `VERIFY_TEMPLATE_UNAVAILABLE`。配法见 [通知文档](notify.md#6-登录验证码)。
- **旧配置被静默忽略。** 系统配置里的 `sms:` 段（阿里云凭据）不再生效，也不会报错，要用的话到「通知中心 → 供应商」里重新建一个 `aliyun` 实例。这段旧配置可能还留着真实的 `access_key_secret`：当前版本里的可以在「系统配置」页删掉再保存；历史版本在控制台里改不了，真实密钥请直接去阿里云侧轮换。

## 微信扫码登录

「应用 → 登录方式 → 微信扫码登录」需要先在「系统配置」里填 `public_url`（fp 的公网地址，改完重启），微信开放平台的授权回调域填它的域名。各配置项的含义和业务方的接入方法见 [微信扫码登录接入文档](wechat-login.md)。登录方式里的 AppSecret 之类的 secret 字段保存后只显示掩码，启停开关不会冲掉它们。

## 账号接口

「应用 → 账号接口」只有两项可改：

- **域名**：登记了即对外开放终端用户账号接口（按请求 Host 识别应用，应用须启用）。没有单独的开关。
- **验签**：开了则会话绑定设备，每个请求都要带设备签名头 `X-Sign`（头名固定，大小写不敏感）。存量老客户端走的老路径在没有 `X-Sign` 时还认 `X-KKdesk-Device`，随老路径兼容层一起下线。

其余不再配置：能用哪种登录方式沿用「登录方式」里的启停（短信、密码、微信扫码；短信登录关了但微信开着时仍可发登录短信，供首次扫码绑手机号）；昵称、头像都允许改；微信扫码的回跳地址取微信登录方式「允许的网页回跳地址」的第一项，白名单为空时扫码返回暂不可用（fp 日志里有一条 WARN）。

**业务事件**在页面上只读：应用第一次有 Watch 流声明 `app_events`（SDK 设置了 `OnAppEvent`）时自动开启，此后才写事件表；从没声明过的应用不写，避免事件堆积。不会自动关闭。开启前发生的事件不补发。

升级说明：库里 `application.account` 的旧键（`enabled`、`login_types`、`editable_fields`、`device_header`、`wechat_return_url`）读取时忽略，下次在控制台保存时自然消失；`device_binding`、`events` 照旧生效。没有迁移。

### 头像上限（系统配置 `account_api.avatar_max_mb`）

```yaml
account_api:
  avatar_max_mb: 1   # 整数 MB，1..10，默认 1；改完重启生效
```

账号接口的直传（`/avatar/sign`）、老接口 `PUT /avatar`、gRPC `UpdateAvatar` 共用这一个上限。写得不合法（不是整数、超出 1..10）按默认值处理并打一条 Error，不影响启动。SDK 在本地仍按 1 MB（`fpsdk.AvatarMaxBytes`）拦，调大只对账号接口有意义；三方头像抓取固定 1 MB。

### 头像直传要配的 OSS 项

- `oss.endpoint` 可以填内网地址（`-internal`），给客户端的表单自动换成公网地址。
- RAM 用户要对 `avatar/*` 有 Put 权限（老接口 `PUT /avatar` 与清理任务另外要 Delete）；回调不需要额外权限。
- 有网页端用这组接口时，桶要配 CORS：网页来源、方法 POST；不配也能传，但网页读不到回调结果。
- 网关要把 `POST /api/account/avatar/callback` 原样转给 fp（路径、查询串、请求体都参与验签），不要加登录校验。
- 回调失败留下的对象不会自动删，见[用户文档](user.md)「账号接口的头像直传」。

## 用户头像与迁移 00018

迁移 `00018_user_avatar.sql` 给 `app_user` 加 `avatar_hash` 列、给 `user_extra` 加 `is_registration` 列（外加「一个用户至多一个注册来源」的部分唯一索引）、新建 `user_avatar` 表。fp 启动时自动执行，全部是加法，不需要改配置。

- **注册来源会被回填**：存量用户按最早登录过的应用标为注册来源（`first_login_at` 并列时按 `application_id` 取一个）。回填无法区分"管理员手动建号后首次登录"与"登录时自动建号"，存量数据一律按最早登录的应用算；迁移之后新建的用户按实际情况准确记录。
- **迁移对旧版本的 SQL 兼容**：新增的列都有默认值，旧版本不读不写它们，也不碰新表。
- **回滚（Down）会丢数据**：`user_avatar` 表与两个新增列被直接删除，已上传的头像和注册来源标记不可恢复。

## 限频规则（应用详情「限频规则」页）

每个应用一张表，只有档 1 到档 3 可改（窗口 + 次数，窗口和次数都要递增）；清空即恢复默认，没有"关闭"，想放开就调大次数。
它是该应用配置中心 `DEFAULT` 分区 `rate_limits` 段的表格视图，保存即推送生效，只替换这一段、其余文本原样保留；与原始编辑页
按版本号互斥，后保存的一方会被要求刷新。某条写错只让那条回到默认，不会变成不限频。

`rate_limits_observe`（同一分区，规则名 → `true` / `false`，选填）让一条规则只记日志不拦截，日志里搜「观察命中」。

## 发码频率（系统配置 `verify_code.rate_limit`）

这里只是「短信发码 / 邮件发码（收件人）」的默认值，应用在「限频规则」页配了的以页面为准。


按收件人（手机号 / 邮箱）计数，短信、邮件各一套规则，全部满足才发。`window` 写 Go 时长（`30s`、`1h`、`24h`），`limit` 是这段时间内最多几条。没写就是默认值；每个渠道至少一条规则，没有"关掉限制"这一档。

```yaml
verify_code:
  email_template: verify_code_email
  rate_limit:
    sms:
      - window: 30s
        limit: 1
      - window: 1h
        limit: 5
      - window: 24h
        limit: 10
    email:
      - window: 30s
        limit: 1
      - window: 1h
        limit: 5
      - window: 24h
        limit: 10
```

计数键按 `window` 命名：只改 `limit` 计数接着算，改了 `window` 就从零算。
