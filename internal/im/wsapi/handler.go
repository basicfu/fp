// Package wsapi 是 client 一侧的传输层：ws 升级、握手、读写循环、连接生命周期。
package wsapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/basicfu/fp/internal/im/auth"
	"github.com/basicfu/fp/internal/im/bus"
	"github.com/basicfu/fp/internal/im/hub"
	"github.com/basicfu/fp/internal/im/model"
	"github.com/basicfu/fp/internal/im/registry"
	"github.com/basicfu/fp/internal/ratelimit"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

type Handshaker interface {
	Handshake(ctx context.Context, app, subject, connID string, meta model.ConnMeta, policy model.Policy, limit int, live []string) (registry.HandshakeResult, error)
	Remove(ctx context.Context, app, subject, connID string) error
}

type Liveness interface {
	NodeID() string
	LiveNodes() []string
}

type Config struct {
	AuthTimeout time.Duration // 连接后等第一帧的时间
	IdleTimeout time.Duration // 无任何帧则关闭
	SendQueue   int
	MaxFrame    int64
}

type Deps struct {
	Hub   *hub.Hub
	Conns Handshaker
	Live  Liveness
	Auth  auth.Authenticator
	Apps  auth.AppConfigSource
	// ConnectLimit 在读第一帧之前按 IP 判一次，token 与访客都算。nil 表示不限。
	ConnectLimit func(ctx context.Context, ip string) (*ratelimit.Blocked, error)
	Cfg          Config
}

type server struct{ Deps }

// New 建 wsapi 的 http.Handler。Cfg 里没显式配置的字段给出保守但可用的
// 默认值，而不是让零值直接生效——这几个零值不是"关闭某个功能"这种无害
// 的默认，是能直接把网关跑废的地雷：SendQueue=0 会建出无缓冲的发送队列，
// 一条连接能不能收到第一条推送取决于写协程此刻是否正好卡在 select 上
// 等着接，失败了 hub 会立刻以背压关掉这条连接，等效于"随机踢人"；
// AuthTimeout=0 会让 readAuthFrame 里的定时器立刻到期，所有连接握手都
// 秒拒；IdleTimeout=0 同理会让所有连接秒断。目前测不出这几条是因为唯一
// 的调用方是本包自己的测试，测试自己已经把这三个字段填好了——一旦接线
// 任务（cmd 那边组装 Deps）漏填任何一项，会得到"服务起来了但一条连接
// 都活不下来"这种极难定位的现象，所以在这里兜底而不是等到线上再排查。
func New(d Deps) http.Handler {
	if d.Cfg.MaxFrame == 0 {
		d.Cfg.MaxFrame = 1 << 20
	}
	if d.Cfg.AuthTimeout == 0 {
		d.Cfg.AuthTimeout = 5 * time.Second
	}
	if d.Cfg.IdleTimeout == 0 {
		d.Cfg.IdleTimeout = 60 * time.Second
	}
	if d.Cfg.SendQueue == 0 {
		d.Cfg.SendQueue = 256
	}
	return &server{Deps: d}
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 不校验 Origin：身份靠第一帧里的 token，不靠 cookie，跨站 ws 拿不到 token 也就没有 CSRF 面。
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	ws.SetReadLimit(s.Cfg.MaxFrame)
	ctx := r.Context()

	// 放在读认证帧之前：未认证的洪水尽早拒绝，不让它占住读协程和认证回调。
	ip := clientIP(r)
	if s.ConnectLimit != nil {
		b, err := s.ConnectLimit(ctx, ip)
		if err != nil {
			slog.Error("wsapi: 连接限频不可用，拒绝握手", "err", err)
			s.reject(ctx, ws, unavailable())
			return
		}
		if b != nil {
			s.reject(ctx, ws, fail(model.CloseAuthFailed, model.CodeRateLimited, b.Msg))
			return
		}
	}

	af, rawFrame, st := s.readAuthFrame(ctx, ws)
	switch st {
	case frameBroken:
		// 连接已经读不了，写一帧结果也到不了 client，直接关。
		_ = ws.Close(websocket.StatusCode(model.CloseAuthFailed), "auth frame")
		return
	case frameBad:
		s.reject(ctx, ws, fail(model.CloseAuthFailed, model.CodeBadRequest, "请求格式错误"))
		return
	}
	// 先确保这个 app 的配置在本地缓存里。冷路径，可能回源到 fp；
	// 之后的 Get 是纯内存读。
	//
	// 应用不存在 / 已停用 / 没打开 IM 接入都在这里失败，给的是
	// **4002 策略拒绝**而不是 4001 认证失败——token 可能完全有效，把
	// client 指去重新登录是错的方向：它登录完还是连不上，变成死循环。
	if err := s.Apps.Load(ctx, af.App); err != nil {
		s.reject(ctx, ws, fail(model.ClosePolicyRejected, model.CodeAppUnavailable, "应用不可用"))
		return
	}
	appCfg, ok := s.Apps.Get(af.App)
	if !ok {
		s.reject(ctx, ws, fail(model.ClosePolicyRejected, model.CodeAppUnavailable, "应用不可用"))
		return
	}
	// 握手帧里的 app 可以是应用 code；从这里起一律换成规范 app_id——连接表、路由、
	// 撤销都按它做键，不归一的话 code 与 app_id 会变成两个互不相通的应用。
	af.App = appCfg.AppID
	id, rej := s.resolveIdentity(ctx, af, rawFrame, appCfg, ip)
	if rej != nil {
		s.reject(ctx, ws, rej)
		return
	}
	sub := id.Subject
	if sub.Group != "" && !s.Hub.GroupAdmit(af.App, sub.Group) {
		// 必须在握手脚本之前拒：脚本按 replace 跑完，别处的旧连接已经被顶掉了。
		// 这是业务方回调的问题，按不可用处理让 client 退避，并留日志给运维。
		slog.Warn("wsapi: 本节点该应用的分组数已达上限", "app", af.App, "group", sub.Group, "max", hub.MaxGroupsPerApp)
		s.reject(ctx, ws, unavailable())
		return
	}
	osName, mobile := af.OS, af.Mobile != nil && *af.Mobile
	if osName == "" {
		osName, mobile = model.ParseUA(af.UA)
	}
	connID, err := uuid.NewV7()
	if err != nil {
		s.reject(ctx, ws, unavailable())
		return
	}
	meta := model.ConnMeta{Node: s.Live.NodeID(), OS: osName, Mobile: mobile, At: time.Now().UnixMilli()}
	// 分组策略按这一次握手生效：脚本本来就是每次现传策略，换的只是来源。
	// 再判一次 Group：默认分组只认应用级策略，不能只靠认证器不给它带策略。
	policy, limit := appCfg.ConnPolicy, appCfg.ConnLimit
	if id.Subject.Group != "" && id.Policy != "" {
		policy, limit = id.Policy, id.Limit
	}
	res, err := s.Conns.Handshake(ctx, af.App, sub.String(), connID.String(), meta, policy, limit, s.Live.LiveNodes())
	if err != nil {
		slog.Warn("wsapi: 握手脚本失败", "app", af.App, "err", err)
		s.reject(ctx, ws, unavailable())
		return
	}
	if res.Rejected {
		s.reject(ctx, ws, fail(model.ClosePolicyRejected, model.CodeConnLimited, "连接数超出限制"))
		return
	}
	// 顺序：先跑握手脚本拿到裁决，再顶掉旧连接，再登记进路由器，最后回鉴权结果帧。
	s.Hub.Evict(ctx, af.App, sub, res.Kicked, model.ReasonReplaced)

	c := newWsConn(connID.String(), af.Token, ws, s.Cfg.SendQueue)
	s.Hub.AddConn(ctx, af.App, sub, c, meta, af.UA)
	success, _ := json.Marshal(model.NewResult(model.CodeSuccess, ""))
	// 这一次 ws.Write 是安全的：writeLoop 还没启动（下面才 go c.writeLoop），
	// 此刻只有当前协程会碰这条 ws，不存在两个协程同时写的风险。
	if err := ws.Write(ctx, websocket.MessageText, authResultFrame(c.id, success)); err != nil {
		s.teardown(af.App, sub, c, model.ReasonClient)
		return
	}
	wctx, cancelWrite := context.WithCancel(ctx)
	go c.writeLoop(wctx)

	reason := s.readLoop(ctx, af.App, sub, c)
	cancelWrite()
	s.teardown(af.App, sub, c, reason)
}

// readAuthFrame 等第一帧。超过 AuthTimeout 没等到、或帧不合格返回 frameBad
// （连接还能写，要先回 bad_request 再关）；读本身出错返回 frameBroken。
//
// 没有直接把 AuthTimeout 套在 ws.Read 的 ctx 上：coder/websocket 对"ctx
// 到期"的实现是 setupReadTimeout 里注册的 context.AfterFunc(ctx, c.close)
// ——到期时直接把整条底层连接强制关掉（不发送任何关闭帧），而不是只让
// 这一次 Read 调用返回错误、连接本身还活着。真给它套一个会到期的 ctx，
// 一旦真的超时，ServeHTTP 里紧接着那次"优雅关闭并带上 4001"的 ws.Close
// 调用就已经晚了：底层连接已经被强制断开，Close 会因为
// c.isClosed()==true 直接短路成 no-op，client 只会看到连接被硬中断，
// 读不到任何状态码——这个和"握手超时要以 4001 拒绝"的要求直接冲突。
//
// 改成:用不带 deadline 的 ctx 在后台读，这里只是等一个定时器；定时器先到
// 就直接返回"没读到"，回结果帧与真正的关闭（带 4001）交给 ServeHTTP 里的
// reject 去做——那次 Close 本身会让还卡着的
// 后台读 goroutine 解除阻塞退出，不会泄漏，也不会有第二个协程抢着关闭
// 同一条 ws（读 goroutine 只读不写/不关）。
// readAuthFrame 读第一帧并解析。第二个返回值是原始字节：业务方的验证
// 回调要把它逐字节转发过去，client 塞的自定义字段（设备指纹之类）才能到
// 业务方手里；解析后再重新序列化会丢掉网关不认识的字段，所以这里必须
// 把 ws.Read 读到的那份字节原样带出去，不能在别处重新 Marshal 一份。
func (s *server) readAuthFrame(ctx context.Context, ws *websocket.Conn) (model.AuthFrame, []byte, frameStatus) {
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		_, data, err := ws.Read(ctx)
		done <- result{data, err}
	}()

	select {
	case r := <-done:
		if r.err != nil {
			return model.AuthFrame{}, nil, frameBroken
		}
		var af model.AuthFrame
		// 握手帧必须带 app：fp 签发的 token 不透明，没有 claim，网关要先知道
		// 用哪个 app 的凭据去验它，缺 app 直接拒。
		if json.Unmarshal(r.data, &af) != nil || af.T != model.FrameAuth || af.App == "" {
			return model.AuthFrame{}, nil, frameBad
		}
		return af, r.data, frameOK
	case <-time.After(s.Cfg.AuthTimeout):
		return model.AuthFrame{}, nil, frameBad
	}
}

type frameStatus int

const (
	frameOK frameStatus = iota
	frameBad
	frameBroken
)

// rejection 是握手阶段的一次拒绝：先把 result 作为鉴权结果发给 client，再用 closeCode 关闭。
type rejection struct {
	closeCode int
	result    []byte
}

func fail(closeCode int, code, msg string) *rejection {
	b, _ := json.Marshal(model.NewResult(code, msg))
	return &rejection{closeCode: closeCode, result: b}
}

func unavailable() *rejection {
	return fail(model.CloseUnavailable, model.CodeAuthUnavailable, "服务器授权异常")
}

// reject 先发鉴权结果帧再关闭：client 发出首帧后收到的第一帧必须是 t=2，
// 拒绝也不例外，client 才能拿到可展示的原因，而不是只看到一个关闭码。
func (s *server) reject(ctx context.Context, ws *websocket.Conn, rej *rejection) {
	s.Hub.NoteRejected()
	// 写给个上限：写不出去说明连接已坏。coder/websocket 在 ctx 到期时直接
	// 断开底层连接，随后的 Close 成为空操作——正好是"没法写就直接关闭"。
	wctx, cancel := context.WithTimeout(ctx, rejectWriteTimeout)
	defer cancel()
	_ = ws.Write(wctx, websocket.MessageText, authResultFrame("", rej.result))
	_ = ws.Close(websocket.StatusCode(rej.closeCode), "auth")
}

const rejectWriteTimeout = 3 * time.Second

// authResultFrame 拼 {"t":2,"conn":…,"p":<result>}。result 可能是业务方响应体
// 的原始字节，经 json.Marshal 校验并压缩后原样放进 p。
func authResultFrame(conn string, result []byte) []byte {
	b, _ := json.Marshal(model.Frame{T: model.FrameAuthResult, Conn: conn, P: result})
	return b
}

// resolveIdentity 返回身份，或一次拒绝。raw 是 readAuthFrame 读到的
// 原始帧字节，只有走 token 分支时才会用到；访客分支不经过认证器，用不上它。
func (s *server) resolveIdentity(ctx context.Context, af model.AuthFrame, raw []byte, cfg model.AppConfig, ip string) (auth.Identity, *rejection) {
	switch {
	case af.Token != "":
		id, err := s.Auth.Verify(ctx, auth.VerifyRequest{App: af.App, Kind: af.Kind, Token: af.Token, Raw: raw, IP: ip})
		var biz *auth.RejectedError
		switch {
		case err == nil:
			return id, nil
		case errors.As(err, &biz):
			return auth.Identity{}, &rejection{closeCode: model.CloseAuthFailed, result: biz.Result}
		case errors.Is(err, auth.ErrUnavailable):
			return auth.Identity{}, unavailable()
		}
		return auth.Identity{}, fail(model.CloseAuthFailed, model.CodeAuthFailed, "身份验证失败")
	case af.Guest != "":
		if !cfg.AllowGuest {
			return auth.Identity{}, fail(model.CloseAuthFailed, model.CodeAuthFailed, "不允许访客")
		}
		if !model.IsUUIDv4(af.Guest) {
			return auth.Identity{}, fail(model.CloseAuthFailed, model.CodeAuthFailed, "访客标识非法")
		}
		return auth.Identity{Subject: model.Guest(af.Guest)}, nil
	}
	return auth.Identity{}, fail(model.CloseAuthFailed, model.CodeBadRequest, "缺少令牌")
}

// readLoop 读到连接结束，返回断开原因。
//
// 读操作放在后台 goroutine 里连续进行，不给 c.ws.Read 的 ctx 加 deadline：
// 和 readAuthFrame 踩过的坑一样，coder/websocket 对 ctx 到期的实现是
// setupReadTimeout 里注册的 context.AfterFunc(ctx, c.close)——到期时直接把
// 整条底层连接强制关掉，不发送任何关闭帧。空闲超时如果直接套在这次 Read
// 的 ctx 上，client 只会看到连接被硬中断，读不到任何状态码，和"被踢
// 4003/策略拒绝 4002"等其它几条拒绝路径比起来语义不自洽。
//
// 改成:空闲计时器到期时，走和 hub 触发的踢人/撤销/背压完全一样的机制——
// 调用 c.Close(CloseIdleTimeout, ReasonTimeout) 发信号给写协程，由写协程
// 去做真正的、优雅的 ws.Close（见 conn.go），读循环借着这次真正的关闭
// 解除阻塞。这样"读循环退出后区分断开原因"完全收敛成一条路径：查
// c.closure()——不管是 hub 从外部踢的，还是这里自己判定空闲超时，都是
// 同一个信号、同一次真正的关闭、同一次 closure() 读取。
func (s *server) readLoop(ctx context.Context, app string, sub model.Subject, c *wsConn) string {
	type readResult struct {
		data []byte
		err  error
	}
	reads := make(chan readResult)
	// done 是后台读协程的退出出口（乙四）。没有它会有一处永久泄漏：
	// 空闲计时器到期与一帧成功读取同时就绪时，select 可能选中计时器分支，
	// 那个分支里的 `<-reads` 消费掉的是那条**成功**的数据而不是错误；
	// 读协程于是继续循环、再读一次、这次拿到关闭带来的错误，然后卡在
	// 对无缓冲 channel 的发送上——readLoop 早已返回，没有任何人会再接收，
	// 这个协程连同它持有的连接对象永久留在内存里。触发窗口是微秒级，
	// 但泄漏是永久的、没有上限：一个跑几个月的节点会攒下不确定的一堆。
	//
	// 不改成带缓冲的 channel：缓冲只是把窗口挪走（连续两帧同样能填满），
	// 而且会让"读到的帧一定被处理"这件事变得含糊。给发送加一条退出分支
	// 才是真正把出口补上。
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			_, data, err := c.ws.Read(ctx)
			select {
			case reads <- readResult{data, err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	timer := time.NewTimer(s.Cfg.IdleTimeout)
	defer timer.Stop()
	for {
		select {
		case r := <-reads:
			if r.err != nil {
				if _, reason, ok := c.closure(); ok {
					return reason // 被 hub 主动关闭（踢、撤销、背压），或本函数自己判定的空闲超时
				}
				return model.ReasonClient
			}
			// 收到一帧，空闲计时器重新计时。标准的 Timer.Reset 用法：先
			// Stop，Stop 返回 false 说明 timer 已经触发过或者正好在触发，
			// 这种情况下要把 C 里可能已经放进去的值排空，否则下一轮
			// select 会立刻在 <-timer.C 上误判超时。
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(s.Cfg.IdleTimeout)

			var f model.Frame
			if json.Unmarshal(r.data, &f) != nil {
				continue
			}
			switch f.T {
			case model.FrameMsg:
				if len(f.P) == 0 {
					continue
				}
				s.Hub.Deliver(ctx, bus.Envelope{Type: bus.TypeUp, App: app, Subject: sub.String(), ConnID: c.id, Payload: []byte(f.P)})
			case model.FramePing:
				// pongFrame 已经是完整帧，走 enqueue 而不是 Send：Send 会再用
				// msgFrame 包一层，把 {"t":5} 变成 {"t":3,"p":{"t":5}}，
				// client 就认不出这是心跳回复了。
				c.enqueue(pongFrame)
			}
		case <-timer.C:
			c.Close(model.CloseIdleTimeout, model.ReasonTimeout)
			<-reads // 等后台读 goroutine 因为写协程做的那次真正关闭而解除阻塞退出，避免泄漏
			// c.Close 是幂等的：如果 hub 在本地计时器到期的这个极窄窗口里
			// 恰好先一步用别的原因（踢/撤销/背压）关闭了这条连接，上面那次
			// 调用就是空操作，实际生效的仍然是 hub 那次的 code/reason。这里
			// 不能沿用写死的 model.ReasonTimeout，必须和读分支一样重新查一次
			// closure() 记录的真实原因，否则业务方会收到一条原因写错的
			// 断开事件（明明是被踢却报成 timeout）。
			_, reason, _ := c.closure()
			return reason
		}
	}
}

// teardown 的顺序：先从注册表删（别的节点尽早停止喊我），再从 hub 删并发事件，最后关 ws。
func (s *server) teardown(app string, sub model.Subject, c *wsConn, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Conns.Remove(ctx, app, sub.String(), c.id); err != nil {
		slog.Warn("wsapi: 注册表删除失败", "app", app, "conn", c.id, "err", err)
	}
	s.Hub.RemoveConn(ctx, app, sub, c.id, reason)
	// 这里的 ws.Close 多数情况下是第二次调用（写协程已经在 conn.go 里替
	// hub 触发的关闭做过一次真正的 ws.Close 了）：coder/websocket 的 Close
	// 对重复调用是幂等的（"Additional calls to Close are no-ops"），
	// 忽略它的返回值是有意的，不是漏掉了错误处理。空闲超时现在也走
	// c.Close(...) 这条信号路径（见 readLoop 的注释），所以只有 client
	// 自己断开/协议错误这一种场景下 c.closure() 的 ok 会是 false，这次
	// 调用才是这条连接第一次、也是唯一一次真正的 ws.Close。
	code, _, ok := c.closure()
	if !ok {
		code = int(websocket.StatusNormalClosure)
	}
	_ = c.ws.Close(websocket.StatusCode(code), reason)
}

// clientIP 取 client 地址:访客限流的键、biz_auth 回调里的 X-Fp-Client-Ip。
//
// 不用"信任代理"开关, 按直连端自动判断(同 Caddy 的 trusted_proxies private_ranges):
// 直连本网关的一端是内网地址, 说明前面是自家反代, 才看 X-Forwarded-For;是公网地址说明
// 网关被直接暴露, client 写的转发头一律不认。这样哪天直接暴露公网、忘了改配置也不会让
// client 自报 IP;反之只开代理不开开关时拿到的是代理内网地址, 业务方按 IP 查省份全落空。
//
// 转发头从**右**往左看(乙二):nginx/apisix 都是追加, client 自己写的那段在最左边, 取最左
// 等于把限流键交给被限流的人。跳过内网跳(多层自家代理)取第一个公网地址;遇到解析不了的
// 跳就停在它右边那一跳——再往左的内容可能是 client 伪造的。
func clientIP(r *http.Request) string {
	peer := r.RemoteAddr
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		peer = host
	}
	pa, err := netip.ParseAddr(peer)
	if err != nil || !internalAddr(pa.Unmap()) {
		return peer
	}
	hops := forwardedHops(r.Header.Values("X-Forwarded-For"))
	got := pa.Unmap()
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(hops[i])
		if err != nil {
			break
		}
		got = a.Unmap()
		if !internalAddr(got) {
			break
		}
	}
	return got.String()
}

// cgnat 是 100.64.0.0/10:阿里云 SLB 等转发到后端时的源地址就在这段, 和私网一样算自家代理。
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func internalAddr(a netip.Addr) bool {
	return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || cgnat.Contains(a)
}

// forwardedHops 把若干个 X-Forwarded-For 头按顺序拼起来拆成各跳, 丢掉空白项。
// HTTP 允许同名头出现多次, 语义等价于按顺序逗号拼接, 所以用 Values 而不是 Get。
func forwardedHops(values []string) []string {
	var hops []string
	for _, v := range values {
		for _, h := range strings.Split(v, ",") {
			if h = strings.TrimSpace(h); h != "" {
				hops = append(hops, h)
			}
		}
	}
	return hops
}
