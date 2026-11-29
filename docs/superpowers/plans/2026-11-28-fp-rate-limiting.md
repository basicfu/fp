# fp 安全频率限制实施计划

**Goal:** 登录、发码、换绑、微信、注销、IM 连接按应用可配置地限频。
**Spec:** `docs/superpowers/specs/2026-11-28-fp-rate-limiting-design.md`,通用机制见 kkdesk 仓库 `docs/specs/2026-11-28-rate-limiting-design.md` §3。

## 定下来的几处(设计没写死)

- 计数键 `fp:rl:{<规则>:<主体>}:<窗口>`,不分应用:用户全局互通,分应用计数等于换个应用就能重新猜。档位按请求的应用取。账号、收件人取 SHA-256 前 16 字节。
- 统一判据 `计数 >= 次数` 即被挡,请求类在全部通过后才 INCR。
- 观察模式默认写在注册表,可用 DEFAULT 分区选填键 `rate_limits_observe`(规则名 → bool)覆盖。
- Redis 故障:`domain.ErrInternal` + 新码 `SERVICE_UNAVAILABLE`,文案「服务暂不可用，请稍后重试」;accountapi 落到 `unavailable`,SDK 落到 `ErrUnavailable`。
- IM 连接:握手时还不知道是哪个应用,按 IP 全局计数;fp 经 `GetAppIMConfig` 下发各应用的 `im_connect.ip` 档位,fp-im 取已加载应用里**最宽**的(同窗口取最大、只保留各应用都有的窗口;没有交集或还没加载任何应用时用代码默认)。
- IM 连接的 Redis:fp-im 是独立进程,没有主库连接串。用它自己的 Redis,键带同一哈希标签(`{…}`),同一 IP 的各档落在同一槽,集群也能一次脚本判完。与设计 §6 的"用主库"不同,理由(跨槽)已不成立,且省一个部署变量。
- `guest_ip_rate` proto 字段保留并固定回 20、库列不删:滚动发布时老 fp-im 校验它必须 ≥1。
- 页面读写 DEFAULT 分区的 `rate_limits` 段:只替换这一段的文本,其余原样保留(含注释);带 `seq` 乐观锁;原始编辑页保存也带 `seq`。
- kkdesk 规则行由 fp 代码里的目录给出,只在 slug 为 kkdesk 或其 `rate_limits` 已用到目录里的键的应用上显示。

## HTTP 契约(管理端)

`GET /api/applications/{id}/rate-limits` →
`{"seq":n,"rules":[{"key","group","label","dim","dimLabel","kind":"request|fail","resetOnSuccess":bool,"executor":"fp|kkdesk|host","engine":"redis|memory|local","observe":bool,"msg":"","defaults":[{"window":"15m","limit":5}],"tiers":[…]|[] }]}`
`tiers` 为空表示用默认。`PUT` 同路径,body `{"seq":n,"rules":{"<key>":[{window,limit}…]}}`,空数组 = 恢复默认;返回 `{"seq":n}`。冲突 409 `CONFIG_VERSION_CONFLICT`。

## Tasks

1. `internal/ratelimit`:注册表、Guard(Admit/Fail/Reset)、脚本、IP 归一、文案、解析校验;单测。
2. `service.RateRules`:按应用缓存 `rate_limits`,订阅 `fp:config` 失效;`ConfigService.SaveIf`;YAML 段替换。
3. `AuthService`、`AccountService`、`WechatMPService` 接入;`code_attempts_exhausted`;accountapi 响应;gRPC ctx IP。
4. IM 连接:proto、fp-im、去掉访客限速。
5. 管理接口与页面。
6. 受影响测试:`internal/{ratelimit,service,store,accountapi,grpcapi,httpapi,im/...,integration}`、`cmd/*`、`sdk`、`web`。
