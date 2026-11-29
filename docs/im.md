# fp-im 交接文档

fp-im 是无队列的 WebSocket 连接网关：只管"谁在线、递一条消息给谁"，返回
`Sent`/`NotOnline`，并告知上下线。**不是**消息队列或聊天记录存储，不存消息、不保证
送达/去重——业务方自己按"id 去重 + 落库 + 超时重发 + 上线同步"实现可靠投递（设计
第九节）。

## 启动

```bash
export FP_IM_REDIS_URL=redis://:password@127.0.0.1:6379/0
export FP_IM_FPSDK_ADDR=grpc://fp.internal:9090   # fp 的 gRPC 地址，不是 HTTP；走 TLS 用 grpcs://（默认端口 443）
export FP_IM_FPSDK_SECRET=<在 fp 控制台生成，见下面>
./scripts/run-im.sh
```

另有一个可选的 `FP_IM_ENV`（缺省 `dev`），含义同 fp 的 `FP_ENV`：不是 `dev`
时日志除了打 stdout，还按天写进 `/logs/<日期>.log`（保留 30 天），部署时把宿主机
日志目录挂到容器的 `/logs`。生产传 `FP_IM_ENV=prod`。

正常运行时 fp-im 只记生命周期事件(启动、关闭、重登记)和异常(WARN/ERROR),
不逐条记连接与推送;另外每个节点每 5 分钟打一行 INFO 统计,内容是这 5 分钟的增量:
`fp-im 统计(5m0s):在线 N,新连接 N,断开 N,握手被拒 N,推送成功 N,目标不在线 N,推送失败 N`
(在线是时点值,推送按主体计)。

`fp-im` 没有配置文件——只要求这三个环境变量，缺一不启动；其余启动参数
（监听地址、心跳/超时这些）全部是写死在 `internal/im/config` 里的默认值，
想改就改代码、发新版本，不支持运行时配置。与 fp 自己的启动配置
（`FP_POSTGRES_URL`/`FP_REDIS_URL`/`FP_ENV` 三个环境变量 + 数据库里的系统
配置表）**完全独立**：不引用、不继承它的任何默认值。想跟 fp 共用一个
Redis，就把同一条 URL 抄进 `FP_IM_REDIS_URL`。

`FP_IM_FPSDK_SECRET` 是 **IM 网关凭据**，在 fp 控制台生成（应用管理页 →
「IM 接入」页签），明文只显示一次。全部 fp-im 实例共用同一份。轮换后旧
凭据最多再活 10 秒——那是 fp 侧凭据缓存的 TTL，因泄露而轮换时要知道。

fp-im 连 fp 的 gRPC 走明文，与 fp 自身的 gRPC/HTTP 一致——部署时统一由前面的
nginx 终结 TLS（对外 443），业务层不处理证书。

## 接入应用的配置

**没有 apps 文件了。** 接入应用的准入与策略全部来自 fp，在控制台的应用管理页
配置（先打开 `im_enabled`，参数说明见 `docs/console.md`）。

fp-im **不再持有任何应用的 `app_secret`**——fp 只存 bcrypt 哈希，明文只在创建
应用时返回一次，fp-im 拿不到也不需要：验 client 的 token 用的是 IM 凭据，核实
业务 server 连入的凭据是转给 fp 做的。

配置按需拉取并缓存在进程内，控制台改完由 fp 经 Watch 流推一条通知触发重拉，
不再有 mtime 轮询。**没打开 `im_enabled` 的应用**：业务 server 接不进来，client
握手拿到 `app_unavailable` 与关闭码 4002（策略拒绝、别重连）而不是 4001——token 可能完全有效，
把 client 指去重新登录是错的方向，它登录完还是连不上。

**关掉 `im_enabled` 不会断开已在线的连接**，只挡新握手。这与「停用应用」
（`status=disabled`）逐字相同：两者都只影响新的认证，不主动撤销已签发的东西。
要立刻踢人用 server SDK 的 `Kick`。

`biz_auth` 整组为空表示这个应用不支持业务方令牌。`verify_url` 必填；`timeout`
缺省 2 秒，是整个请求的超时；`cache_size` 缺省 10000。

运维要留意三点：

- **`timeout` 必须明显小于握手的 5 秒上限。** 配大了会让 client 先被握手
  超时踢掉，拿到的关闭码从 4004（该退避重连）变成 4001（该重新登录），
  方向完全反了——client 会以为是自己的令牌坏了，其实只是业务方接口慢。
- **改 `verify_url` 会立刻让旧缓存失效。** 缓存键包含 `verify_url` 本身，
  切到新后端（灰度、迁移、修配错的地址）之后，旧后端对同一个令牌给出的
  结论不会继续生效，下一次握手一定会回调新地址。
- **`cache_size` 在首次为某个 app 建缓存时定容，之后改配置不缩容，重启
  才生效。** 缓存容量不值得为热更新引入重建逻辑，热改小这个值不会立刻
  生效。

## ws 协议

外层帧类型 `t` 是数字（省流量，心跳 `{"t":4}` 只有 7 字节）：

| t | 方向 | 用途 |
|---|---|---|
| 1 | client → 网关 | 握手首帧，带令牌 |
| 2 | 网关 → client | 鉴权结果，`p` 是 Result |
| 3 | 双向 | 业务消息，`p` 原样透传，网关不解读 |
| 4 | 双向 | 心跳 ping |
| 5 | 双向 | 心跳 pong |

握手帧 `{"t":1,"app":"a1","token":"…"}`（或 `guest`：uuid v4），5 秒不发即拒绝。
**client 发出 t=1 之后收到的第一帧一定是 t=2，有且只有一帧**，成功失败都一样：

    {"t":2,"conn":"0192…","p":{"code":"success","msg":"","time":1761000000000}}
    {"t":2,"p":{"code":"auth_failed","msg":"身份验证失败","time":1761000000000}}

`p` 是统一的 Result：`code` 为 `success` 表示成功，其余都是英文单词的错误码；`msg`
是可展示的简短文案；`detail` 可选；`time` 是服务端当前 Unix **毫秒**（成功也带，
client 可以顺手校时）。失败的 t=2 之后网关立刻关闭连接。没等到 t=2 就断开或超时，
按网络或服务器异常处理。之后 `{"t":3,"p":<payload>}` 双向透传，60 秒无帧关闭。

握手阶段的拒绝：

| 情况 | `p.code` | 关闭码 |
|---|---|---|
| 首帧格式不对（含旧协议的字符串 `t`）、缺 app、缺令牌、5 秒没发首帧 | `bad_request` | 4001 |
| 令牌无效、`kind` 未知、不允许访客、访客 id 非法 | `auth_failed` | 4001 |
| 同一 IP 连接过于频繁（token、访客都算，读首帧之前判） | `rate_limited` | 4001 |
| 业务方回调拒绝 | 业务方给的 code，`p` 原样转发 | 4001 |
| 应用不存在、已停用、没开 IM | `app_unavailable` | 4002 |
| 超出连接策略（reject 已有连接 / limit 已满） | `conn_limited` | 4002 |
| 身份服务、业务方回调、注册表等不可用 | `auth_unavailable`（服务器授权异常） | 4004 |

连接读不了（client 自己先断）时不发 t=2，直接关闭。

六个关闭码及 client 应对：

| 码 | 含义 | client 该做什么 |
|---|---|---|
| 4001 | 认证失败 | 不重连，去重新登录换 token |
| 4002 | 策略拒绝 | 不重连，状态在服务端不会变 |
| 4003 | 被踢/顶替 | 不自动重连，由业务决定 |
| 4004 | 后端不可用，或本节点正在优雅关闭 | 退避后重连（会落到别的节点） |
| 4005 | 空闲超时 | 立即重连，不退避 |
| 1013 | 背压 | 退避重连，且要拉一次历史补漏 |

握手帧的 `kind` 字段决定这个令牌送去哪里验证：

| kind | 验证方 | 主体前缀 |
|---|---|---|
| 不写或 `fp` | fp，走 SDK | `u:` |
| `biz` | 回调该应用配置里的 `verify_url` | `b:`；回调返回分组时 `b.<group>:` |
| 其它值 | 拒绝，关闭码 4001（不会兜底当成 fp） | — |

应用没配 `biz_auth` 时，`kind: "biz"` 同样是 4001（与令牌本身无效同一个
关闭码，不区分是为了不泄露"哪些 app 开了什么"）。

不写 `kind` 的老客户端行为不变。带 `guest` 的访客路径也不变。

业务方的用户 1001 是 `b:1001`，与 fp 的 `u:1001` 在 Redis 键上天然隔离，
两者不会互相顶号、不会收到对方的消息。

**分组主体** `b.<group>:<uid>`：业务方回调返回 `group` 时（见下一节），主体写成
`b.r:n-9f3a…` 这样。分组名 `^[a-z][a-z0-9_]{0,15}$`，只有业务方主体能带分组。
分组写在冒号前面是因为 uid 不约束字符集：`b.r:a:b` 是分组 `r`、uid `a:b`。不同
分组是不同的主体——`b:1001`、`b.r:1001`、`b.web:1001` 各有各的连接表，互不顶号，
Push / Kick / Sessions / 事件都按完整写法寻址。判断"是不是默认分组"要看
`Kind == biz && Group == ""`（SDK 的 `IsDefaultBiz()`），只看 Kind 会把 uid 是
纯数字的分组主体误当成默认分组。

## 业务方验证接口

网关收到 `kind` 为 `biz` 的握手时，把 client 发上来的**握手帧原始字节**
原样 POST 到你配置的地址，不添加任何自己的东西，也不带凭据。

请求：

    POST <verify_url>
    Content-Type: application/json
    X-Fp-Client-Ip: 203.0.113.9

    {"t":1,"app":"a1","token":"...","kind":"biz","ua":"..."}

client 塞的自定义字段会原样到你手里，可以直接用。`X-Fp-Client-Ip` 是网关判定的
client 地址（与连接限频同一个来源，取法见下文"client 地址"），
可以拿来做按 IP 的风控；它不在请求体里，因为 client 自己填的地址不可信。

响应**一律 HTTP 200**，body 是 Result（见上面 ws 协议一节）。成功时额外带 `uid`，
可选 `cache_seconds`：

    {"code":"success","msg":"","time":1761000000000,"uid":"1001","cache_seconds":60}

可选的分组与分组在线策略（只对分组主体生效）：

    {"code":"success","uid":"n-9f3a…","group":"r","conn_policy":"replace",…}
    {"code":"success","uid":"1001","group":"web","conn_policy":"limit","conn_limit":5,…}

- `group` 不带或为空就是默认分组 `b:{uid}`，行为与以前逐字相同。
- `conn_policy` 取 `replace` / `reject` / `limit`，`limit` 时 `conn_limit` 取 1~100；
  不带就沿用应用级策略（控制台的 `im_conn_policy`）。默认分组**不认**回调给的策略。
- 策略按"这一次握手"执行：同一分组每次都应返回同一个策略，某次返回 `replace`
  就会顶掉这个主体已有的全部连接，不管它们当初按什么策略连上。
- 分组与策略连同 uid 一起进 `cache_seconds` 缓存，缓存键仍是 (app, 令牌, verify_url)，
  所以分组只能由令牌本身决定。
- **只在请求带 `X-Fp-Im-Features: group` 头时才返回 `group`**（见升级注意）。fp-im 没发这个头时，
  响应里的 `group` / `conn_policy` / `conn_limit` 一律当不存在（类型不对也不影响整个响应），
  业务方现有响应里有同名字段的不受影响。
- 每个应用在单个 fp-im 节点上同时存在的分组数 ≤ 32，超了新握手按 `auth_unavailable`
  / 4004 拒绝并打警告日志——防的是回调有 bug、每个连接回一个不同分组。

拒绝时 `code` 填你自己的英文单词错误码，网关把整个 body **原样**作为 t=2 的 `p`
发给 client，然后 4001 关闭——文案、`detail`、你自加的字段都会到 client 手里：

    {"code":"device_banned","msg":"设备已被封禁","time":1761000000000}

| 响应 | 网关动作 |
|---|---|
| 200，`code` 为 `success`，`uid` 合法 | 主体 `b:{uid}`（带合法 `group` 时 `b.<group>:{uid}`），放行 |
| 200，`code` 是其它值 | body 原样转发给 client，4001 |
| 200，`code` 为 `success` 但 `uid` 为空、含空字节或超过 128 字节 | `auth_unavailable`，4004 |
| 200，`code` 为 `success` 但 `group` 格式非法、`conn_policy` 未知、`limit` 缺 `conn_limit` 或越界 | `auth_unavailable`，4004 |
| 200，body 不是合法 JSON 或缺 `code` | `auth_unavailable`，4004 |
| 非 200（含 401）、超时、连不上 | `auth_unavailable`，4004 |

`auth_unavailable` 是网关自己生成的 `{"code":"auth_unavailable","msg":"服务器授权异常","time":…}`。

**验证失败一律拒绝，网关不会放行。** 你的验证接口挂了，就是这个应用的
业务方令牌全都连不上。这是有意的：验不了就放行等于任何字符串都能当令牌。

**缓存由你决定。** 在成功响应里带 `cache_seconds`，网关就按它缓存这个令牌的
验证结果；不带就每次握手都调你一次。

强烈建议带上。网关某个节点崩溃时，它上面的所有连接会在同一时刻重连到
其它节点，你的验证接口会在几秒内被打上成千上万次。这是网关的固有行为，
不是异常情况。

缓存只对成功的结果生效，失败不缓存，所以你的接口恢复之后 client 立刻
就能连上。

**验证只发生在握手那一刻，已建立的连接不会被重新验证。** `cache_seconds`
只影响"下一次握手要不要重新回调你的接口"，不影响已经连上的连接——一条
连接一旦握手成功，会一直活到空闲超时或 client 自己断开为止，就算你立刻
在自己的系统里吊销了这个令牌，这条连接也不会因此断开。这与 fp 令牌的路径
不同：fp 撤销一个令牌会通过 `fpauth.OnRevoke` → `hub.OnRevoked` 当场关掉
持有它的本地连接，业务方令牌没有对应的撤销通路。**要立刻踢掉某个用户，
用 server SDK 的 `Kick`（主体写 `b:{uid}`，分组主体写 `b.<group>:{uid}`），
不能指望令牌撤销生效。**

**这个接口对公网是裸的**，网关不带任何凭据，没有东西证明请求来自网关。
实际风险有限（攻击者要先有令牌才能拿去验，而有了有效令牌本来就能直接
连网关），但建议把它放在内网或做网络层隔离。

## 两个 SDK

server：`srv.OnMessage`/`OnEvent` 由 `Server` 内部一个独立的消费协程按入队顺序
调用，不是在读 gRPC 流的那条循环里同步执行——回调里可以直接同步调用
`Push`/`PushMany`/`Sessions`/`Kick` 等它们的 Result 返回，不会自死锁。Inbound 与
Event 共用同一条队列（容量默认 256，`ServerConfig.FrameQueueCap` 可调大；单消费者保证同一 subject 的处理顺序与投递顺序
一致，且事件与消息的相对顺序也不变），队列满了会丢弃并计数（`srv.DroppedFrames()`
查询）、同时打一条警告日志，不会阻塞读循环。`Close()` 会等这个消费协程真正退出
再返回，之后不会再有回调被调用。最小接入示例、可以直接照抄的同步写法见
`examples/im-demo/main.go`。

server SDK 在 `Connect` 流上每 25 秒发一次应用层心跳（`PingRequest`），fp-im 回一个空
Result。gRPC 自带的 keepalive 是 HTTP/2 PING，中间隔着 nginx/APISIX 时由代理自己应答、
不算流上的数据，代理照样按空闲超时掐流（APISIX 默认 `client_body_timeout` 60s，表现为业务
server 每 60 秒一次 `RST_STREAM ... PROTOCOL_ERROR` 断流重连）。连续两次心跳没有应答，SDK
判定这条流卡死并主动重建。旧版 fp-im 对心跳回"未知请求类型"，SDK 照样当作活着，升级顺序不限。

**`srv.ListGroup(ctx, group)`** 一次列出某分组此刻全部在线的主体（`[]SubjectSessions`，
同一主体在多个节点上的连接合成一条，顺序不定）。结果以连接表核实，与 `SessionsMany` 同一
口径；`group` 不能为空（默认分组不建索引），超过 10000 个主体时返回 `fpim.ErrGroupTooLarge`、不返回
部分结果。它是某一刻的快照：刚连上的主体在 fp-im 写进分组索引之前（正常毫秒级，Redis 写失败
时是退避重试的时间）不在结果里，要实时判断某一个主体用 `Sessions`。流落在旧版 fp-im 上时
返回 `fpim.ErrUnsupported`，调用方据此回退到 `SessionsMany`。

**能力声明**：fp-im 在 Ready 的 `features` 里列出它支持的可选请求，目前是 `push_batch`、`drain`，
SDK 用 `srv.Supports(fpim.FeaturePushBatch)` 等查询。能力跟着流走：流断开时清空，重连后以新流
的 Ready 为准（可能连到另一个版本的节点）。旧版 fp-im 没有这个字段，SDK 一律当不支持，
`PushBatch`、`Drain` 不发送、直接返回 `fpim.ErrUnsupported`。不像 ListGroup 那样"发过去等对端
回未知请求类型"：`no_result` 的批量推送对端不回 Result，连这句都等不到。

**`srv.PushBatch(ctx, items, noResult)`** 一次推多条各不相同的消息（每条自己的主体与 payload），
连接查找合并成一次注册表往返，一次最多 1000 条（超过时 fp-im 整批回
"批量推送超过 1000 条"，SDK 在本地就先拦下）。某条主体不合法只让那一条失败。`noResult` 为真时
fp-im 不回 Result，SDK 发出即返回 `(nil, nil)`——不知道送没送达，给回执这类丢了由对端重发、
量又大的推送用。

**`srv.Drain(ctx)`（摘流）**：让 fp-im 不再往这条流投上行帧和连接事件，流本身保持打开，之后
`Push`、`Sessions` 等照常可用。业务 server 停服时先摘流、处理完手上剩下的帧、推完回执再关闭。
两点要知道：

- 摘掉一条流后，本节点上该应用的全部主体按剩下的流数重新哈希，同一主体的上行帧可能换到另一条
  流（另一个业务实例）。
- 被摘的是该应用在本节点的最后一条流时，本节点立即撤销"可投递"声明，其他节点不再把该应用的
  上行帧转过来；本节点自己收到的上行帧按没有本地流处理，转给别的节点。

调用过 `Drain` 之后 SDK 记住"已摘流"：流断开重连，新流就绪后自动再发一次 `Drain`。从新流
Ready 到这次补发生效之间仍可能收到少量帧。

client：`fpim.Dial` 后 `OnMessage`/`OnClose`/`Send`，握手、心跳（每 25 秒，
`fpim.PingInterval`）、按上表退避重连全部内部处理。收到 4001/4002/4003 时 SDK 按契约永久停止
重连——**包括在重连尝试中撞上这三个码**（比如 `reject`/`limit` 策略的应用在节点崩溃窗口里重连
被拒）：这时 `OnClose` 会带着那个码再回调一次，`GaveUp()` 也会变成 true，调用方靠任一条都能发现
"它不会自己回来了"，该重新登录还是提示用户由调用方决定。`Dial` 握手被拒时返回
`*fpim.AuthError`（`errors.As` 取出）：`Result` 是 code/msg/detail/time，`Raw` 是 `p` 的原始
字节（业务方自加的字段从这里取），`CloseCode` 是随后的关闭码。一个可以直接照抄的最小用法（握手、发消息、收回显）见
`examples/im-demo/README.md` 第 5 步的 `wsclient` 小工具，用的就是这个 client SDK。

## 顺序保证只有一个方向

同一 subject 的**上行**（client→server）在拓扑不变时有序：一条 ws 的帧由单个读循环串行
处理，server SDK 侧也是单消费者按入队顺序回调。

**下行（`Push`）对同一 subject 不保证顺序**：网关的 `imgrpc.Server.Connect` 对流上每条请求
各起一个协程并发处理（`Deps.Workers`，默认 64），先发出的 Push 完全可能后落地。要顺序就自己
在 payload 里带 seq，这是设计第九节配方里 client 去重那一步本来就要做的事。

## 运维要点

**分组在线索引**：每个（应用, 分组, 节点）一个 set `fp:im:{<app>:grp:<group>:<node>}:idx`，
成员是裸 uid，只给非默认分组建。每个节点只写自己那份：连接数 0↔1 时标脏，单个写协程写当前
状态（SADD/SREM，每次都续 `EXPIRE`，取 conn field TTL），失败 1s 起翻倍、封顶 30s 退避
重试；每个续期周期（10 分钟）和每次节点频道 Gap 时再整份重写一次
（`MULTI{DEL; SADD…; EXPIRE}`），兜底 Redis 重启、主从切换丢掉的数据。ListGroup 只读存活
节点的那份再用连接表核实，所以崩溃节点留下的索引不影响结果，最多一个 TTL 后自己消失。

Redis 最低 8.0（`HEXPIRE`/`HTTL`/分片订阅）；心跳 3s、判死 10s；两张心跳表（`fp:im:node`、
`fp:im:srv:{app}`）的字段带 100 秒过期（判死阈值的 10 倍，每次心跳刷满），优雅关闭时还会主动
删掉自己的条目；conn 元数据 field TTL 默认 30 分钟、每 10 分钟续期；写管道默认立即发，可配
攒批；单机/Cluster 由 `INFO cluster` 自动探测。

`conn.idle_timeout` 有 50 秒下界（client SDK 每 25 秒发一次心跳，`fpim.PingInterval`
的两倍），低于它启动直接失败：配成 20s 会让全网 client 每 20 秒被以 4005 踢一次并立即重连
（4005 的契约就是不退避），形成稳定的重连风暴。

**优雅关闭（发版、缩容）**：收到 SIGTERM/SIGINT 后依次做五件事——关 HTTP 监听（不再接受新
握手）→ 以 **4004**、reason `shutdown` 主动关掉本地全部 ws 并等拆连接走完 → 把分组索引剩下的
脏集合写完 → 停 gRPC → 删自己的心跳条目；写分组索引那步预算 3 秒（写不完只是本节点那份
索引等 TTL 过期，ListGroup 结果不受影响），其余每步各有 10 秒预算。client 看到 4004 会退避后重连到别的节点；业务方会收到 reason
为 `shutdown` 的断开事件（与 `client`/`timeout` 的区别：与用户行为无关，这条连接马上会回来）。
关 ws 必须排在停 gRPC 之前，否则断开事件没有出口——改动这段顺序前先看
`cmd/fp-im/main.go` 里 `shutdown` 的注释和 `TestServeGracefulShutdownClosesWebSockets`。

**client 地址（不用配置）**：直连网关的一端是内网地址（回环、私网、链路本地、`100.64.0.0/10`）
时，说明前面是自家反代，才看 `X-Forwarded-For`：从**最右**往左跳过内网跳，取第一个公网地址；
直连端是公网地址说明网关被直接暴露，转发头一律不认、取直连地址。所以挂不挂反代、挂几层都不用改
配置，直接暴露公网时 client 也没法自报 IP。从右取而不是从左：代理是追加，client 自己写的那段在
最左边。仍要求网关端口只对反代开放——同一内网里绕过反代直连的机器可以伪造。nginx/apisix 用默认
的追加写法即可：

```nginx
proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;  # 追加，最右一跳就是它看到的来源
proxy_set_header Upgrade $http_upgrade;
proxy_set_header Connection "upgrade";
proxy_read_timeout 3600s;   # 大于 conn.idle_timeout，别让代理抢在网关前面断 ws
```

`biz_auth` 的验证接口是该应用业务方令牌的强依赖，它不可用时对应的新连接会全部被拒
（fp 令牌与访客不受影响）。

## 升级注意

**业务方主体分组分两个 fp-im 版本上线，不能一步到位**：

| 步骤 | fp-im 行为 | 为什么 |
|---|---|---|
| 第一步（当前版本） | 认 `b.<group>:` 写法、接 ListGroup；回调**不带** `X-Fp-Im-Features` | 业务 server 的 gRPC 流可能落在任意节点上，旧节点的 `imgrpc` 会拒掉对分组主体的 Push / Kick / Sessions |
| 第二步 | 回调带 `X-Fp-Im-Features: group` | 等全部节点都升到第一步之后再发；滚动期间每个节点都认得两种写法 |

fp-im 的参数除三个环境变量外都写死在代码里，这一项也不例外：第二步是一个把 `bizauth` 的
`SendFeatures` 默认改为 `true` 的新版本（发特性头的代码在第一步已经写好），不是改配置。业务方这边：

- 先把 server SDK 升到认分组主体的版本（旧 SDK 解析不了，事件和上行会被丢弃），再让回调返回
  `group`。多实例滚动发布时不能一次发布同时改两样，要加一个配置开关：全部实例升级完再打开，
  并且只在"开关已开且请求带了 `X-Fp-Im-Features: group`"时返回 `group`。
- 过渡期同一个主体会有两种写法（例如 `b:r-<id>` 与 `b.r:<id>`），它们是两个主体、互不顶号：
  推送先发新写法、`NotOnline` 再发旧写法；Kick 与查连接两种都做；判在线以 ListGroup 加旧写法的
  `SessionsMany` 合起来为准。
- ListGroup 打到旧 fp-im 节点时 SDK 返回 `ErrUnsupported`，回退到原来的做法。

**ws 协议改为数字帧类型 + 统一鉴权结果（不兼容旧版本）**：外层 `t` 由字符串改为
1–5，`hello` 换成 t=2 鉴权结果帧，握手拒绝也先发 t=2 再关闭；业务方验证接口改为一律 200
+ Result，`user_id` 更名为 `uid`，401 不再表示令牌无效（拒绝改用非 success 的 code）。
fp-im、业务方验证接口、所有 client（Go SDK 与各端自写的 ws 客户端）必须一起升级。

**批量推送与摘流不分升级顺序**：新 SDK 连旧 fp-im 时 `Supports` 为 false、`PushBatch`/`Drain`
返回 `ErrUnsupported`，业务方退回逐条 `Push` 并跳过摘流即可；旧 SDK 不认识 Ready 里的新字段，
直接忽略。fp-im 滚动升级期间，业务 server 的不同流可能落在新旧不同的节点上，要按每次调用的返回
处理，不能在启动时查一次 `Supports` 就定死。

**消息信封线路格式变过两次**（插入转发候选列表、游标 1→2 字节），新旧节点互相
解不出对方的信封。**升级必须整批替换，不能滚动。**

**`conn.idle_timeout` 现在有 50 秒下界，低于它进程直接启动失败**（不是警告、不是取
默认值）。这是破坏性变更：升级前先检查现网这一项的取值，配得比 50s 小的部署会起不来。原因
见运维要点那一节。

**断开事件多了一个 reason 取值 `shutdown`**（本节点优雅关闭时发出）。业务方若对 reason 做
了穷举匹配（switch 没有 default），升级前要先补上这一支。

## 已知不足

- `renewLoop` 无自动测试（重登记 `reregistrar` 已有测试，见 `cmd/fp-im/main_test.go`）。
- 业务 server 一直挂着 `Connect` 长流时，关闭第三步的 `GracefulStop` 会用满 10 秒预算才硬停
  ——ws 与注册表在第二步就已经处理干净，只是进程多活 10 秒。
- `cmd/fp-im` 只有第一批测试（甲一的启动事件、乙一的优雅关闭、Gap 重登记四条），装配里其它
  顺序（先订阅后心跳、同步 Refresh 在监听之前）仍然只有注释守着。
- **fp 不可达时业务 server 接不进来**——凭据校验现在要转给 fp。这是配置改由 fp 下发之后
  新增的依赖。`imgrpc` 那层只缓存成功的凭据校验结果（默认 5 分钟）把 fp 的短暂抖动挡在
  外面，但冷启动或缓存过期时撞上 fp 停机就是接不进来。访客与业务方令牌两条路仍然不碰 fp。
- **不存在的 app 每次握手都会回源一次**：`fpappcfg` 只缓存成功，失败不入缓存（缓存键来自
  未认证的握手帧，缓存失败等于把 map 大小交给攻击者）。靠 fp 侧限流兜底。
- 优雅关闭有一个残留窗口：收到终止信号到某条连接真正被拆掉之间，本节点的节点频道订阅可能
  已经断了（`serve` 的 ctx 一取消，`bus.Subscribe` 那条订阅就开始收摊），而它的注册表条目
  还在。这段时间里别的节点给这个 subject 发推送，会算出目标是本节点、`SPUBLISH` 返回 0 个
  订阅者、把本节点剔出本地视图后去试下一个候选——而这条连接就在本节点上，没有别的候选能送
  到，这些推送静默丢失。窗口本批已经从"直到进程退出"（连接根本不拆）压到"关 ws 到拆完"的
  几十毫秒量级，属于改善但没有消除。要消除得在拆连接全部走完之后才停订阅，或者关闭第一步
  就先把自己从注册表/存活表里摘掉再拆连接——都涉及重排关闭流程，本批没做。
- Cluster 无真机集成测试，上线前建议对真实 Cluster 跑一遍 `im_e2e_test.go`。
- **ListGroup 不分页**，一次最多 10000 个主体；ListGroup 读各节点索引的那一条管道跨多个槽，
  Cluster 下由客户端按槽拆分，同样没有真机 Cluster 测试。分组数上限（每节点每应用 32）的判断
  与随后的登记不在同一个临界区，并发握手可能略超，它是防回调失控的护栏，不求精确。
- `internal/integration/im_e2e_test.go` 的 `startNode` 仍然是**手抄**的装配顺序，与
  `cmd/fp-im` 的 `serve()` 各写一份，只能靠人工保持同步。

设计：`docs/superpowers/specs/2026-09-03-fp-im-design.md`；实施：
`docs/superpowers/plans/2026-09-03-fp-im-gateway.md`。
