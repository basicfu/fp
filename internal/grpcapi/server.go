package grpcapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"

	"github.com/basicfu/fp/internal/domain"
	"github.com/basicfu/fp/internal/service"
	"github.com/basicfu/fp/internal/store"
	fpv1 "github.com/basicfu/fp/sdk/gen/fp/v1"
)

// Deps 是 gRPC 服务需要的全部依赖。
type Deps struct {
	Auth *service.AuthService
	Apps *service.ApplicationService
	// Limits 只用来给 fp-im 下发连接限频档位，可为 nil。
	Limits  *service.Limits
	Pub     *store.RevokePublisher
	Authz   *service.AuthzService
	Configs *service.ConfigService
	// ConfigPub 是配置变更的 Redis 广播订阅源，ConfigHub 靠它把配置变更
	// 中继给所有 Watch 流。与 Pub（撤销）是并列的两条独立中继。
	ConfigPub *store.ConfigPublisher

	// AppSecretCacheTTL 是应用凭据验证结果的缓存时长，也是 appSecret
	// 轮换的生效上限。为 0 时取 5 分钟。
	AppSecretCacheTTL time.Duration

	// IMCreds 校验 fp-im 网关的凭据。为 nil 时任何 fp-caller-type: im 的
	// 调用都会被拒——这让测试里绕开 New 直接构造 Server 的既有用法不受影响。
	IMCreds IMCredentialVerifier
	// IMSecretCacheTTL 为 0 时取 DefaultIMSecretCacheTTL（10 秒）。
	IMSecretCacheTTL time.Duration

	// AccessKeys 提供访问密钥的校验材料与使用时间记录。为 nil 时两个 RPC 返回 Unimplemented。
	AccessKeys *service.AccessKeyService

	// Notify 提供通知发送。为 nil 时 NotifyService 不注册（调用得到 Unimplemented）。
	Notify *service.NotifyService
	// WechatMP 提供服务号订阅。为 nil 时三个微信订阅 RPC 返回 Unimplemented。
	WechatMP *service.WechatMPService

	// Users 提供用户资料与头像的读写。为 nil 时 UserService 不注册（调用得到 Unimplemented）。
	Users *service.UserService
	// Accounts 承载提交注销（撤销会话、写审计）。为 nil 时 RequestDeletion 返回 Unimplemented。
	Accounts *service.AccountService

	// Events 经 Watch 流投递业务事件。为 nil 时不投递（业务事件留在事件表里，等有投递的实例）。
	Events *EventDispatcher
	// LoginCheck 经 Watch 流承接登录校验与跨实例转发。为 nil 时本实例的流不接登录校验。
	LoginCheck *LoginCheckRelay
}

// deniedIMCreds 在没有配置 IM 凭据校验器时拒绝一切 im 调用。
// 用一个恒失败的实现而不是把 nil 判断散在各调用点：调用路径只有一条。
type deniedIMCreds struct{}

func (deniedIMCreds) Verify(context.Context, string) error {
	return domain.Failf(domain.ErrInvalidCredential, domain.CodeAppCredentialInvalid, "IM 凭据无效")
}

// Server 是 fp 面向 SDK 的 gRPC 服务。
type Server struct {
	grpc *grpc.Server
	hub  *RevokeHub
	// configHub 承担配置变更中继，与 hub（撤销）并列、生命周期编排完全对称。
	// 经 New 构造的 Server 上恒非 nil；测试里绕开 New、直接构造 &Server{}
	// 只填 hub 字段的用法（server_test.go 里那些只关心撤销中继时序的测试）
	// 会让它保持零值 nil——Run/Ready/Shutdown 都据此把"没有配置中继"当成
	// 合法状态，不参与编排，行为与本任务之前完全一致。
	configHub *ConfigHub
	// events 为 nil 表示本实例不投递业务事件。
	events *EventDispatcher
	// loginCheck 为 nil 表示本实例不承接登录校验。
	loginCheck *LoginCheckRelay
}

// KeepaliveMinTime 是服务端能容忍的最短客户端 ping 间隔。
//
// 必须**小于** SDK 客户端的 fpsdk.KeepaliveTime（30 秒），否则服务端会
// 认为客户端 ping 过频，回一个 ENHANCE_YOUR_CALM 的 GOAWAY 把连接掐掉。
// 这是 gRPC 最经典的自伤配置：双方都"配了 keepalive"，结果连接反而被
// 周期性掐断。这条配对关系由 internal/integration 里的
// TestKeepaliveTimingIsCompatible 守护——sdk 不得 import internal/，
// 两边只能在能同时看到彼此的地方核对。
const KeepaliveMinTime = 10 * time.Second

// MaxConnectionAge 让每条连接活满这么久后被优雅回收：服务端发 GOAWAY，客户端不再往这条连接上开新请求，
// 下一个请求会自动拨一条新 TCP 连接（L4 负载均衡因此重新挑实例），在途的请求和流不受影响、继续用旧连接跑完。
//
// 没有它的话，**fp 扩容后普通请求不会分摊到新实例**：gRPC 连接是长连接，L4 LB 按连接分流，
// 存量 SDK 连接会永远钉在老实例上。为 0 意味着这条回收机制被整个关掉。
//
// grpc-go 会自动给 MaxConnectionAge 加 ±10% 抖动，避免所有连接同时到期造成重连风暴。
const MaxConnectionAge = 30 * time.Minute

// MaxConnectionAgeGrace 是 MaxConnectionAge 触发 GOAWAY 之后，旧连接最多再撑多久就被强制关闭。
// 取"无限"(grpc-go 的默认值，这里显式写出，免得被当成没配、或哪天默认值变了)。
//
// **不能设成有限值**：Watch 是永不结束的长流，没有任何代码会在宽限期内让它收尾，有限宽限一到，
// 服务端就把连接硬关、流被切断(经代理时表现为 RST_STREAM INTERNAL_ERROR)，SDK 重连后还要清空缓存。
// 曾设过 5 分钟，线上每 32~38 分钟(30 分钟±10% 加 5 分钟)断一次推送流，和有没有发版无关。
// 注意 0 在 grpc-go 里也是"无限"，不是"立刻切断"。
//
// 代价：Watch 流不跟着换连接，会一直钉在原实例上，直到流自己断开(实例重启、网络故障)；
// 这条流只有心跳与偶发推送，开销很小，撤销与配置变更本来就由 Redis 广播给所有实例。
const MaxConnectionAgeGrace = time.Duration(math.MaxInt64)

// New 装配 gRPC 服务。
func New(d Deps) *Server {
	ttl := d.AppSecretCacheTTL
	if ttl == 0 {
		ttl = 5 * time.Minute
	}
	imTTL := d.IMSecretCacheTTL
	if imTTL == 0 {
		imTTL = DefaultIMSecretCacheTTL
	}
	imCreds := d.IMCreds
	if imCreds == nil {
		imCreds = deniedIMCreds{}
	}
	verifier := newAppVerifier(d.Apps, ttl, imCreds, imTTL)
	hub := NewRevokeHub(d.Pub)
	configHub := NewConfigHub(d.ConfigPub)

	srv := grpc.NewServer(
		grpc.ChainUnaryInterceptor(verifier.UnaryInterceptor, logFailedUnary),
		grpc.StreamInterceptor(verifier.StreamInterceptor),

		// MinTime 必须**小于**客户端的 keepalive Time，否则服务端会认为
		// 客户端 ping 过频，回一个 ENHANCE_YOUR_CALM 的 GOAWAY 把连接掐掉。
		// 配对关系与为什么必须靠测试守护，见 KeepaliveMinTime 的注释。
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             KeepaliveMinTime,
			PermitWithoutStream: true,
		}),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    30 * time.Second,
			Timeout: 10 * time.Second,

			// 见 MaxConnectionAge / MaxConnectionAgeGrace 的注释。
			MaxConnectionAge:      MaxConnectionAge,
			MaxConnectionAgeGrace: MaxConnectionAgeGrace,
		}),
	)
	fpv1.RegisterAuthServiceServer(srv, NewAuthServer(AuthServerDeps{
		Auth: d.Auth,
		Apps: d.Apps, Authz: d.Authz,
		Hub: hub, ConfigHub: configHub,
		AccessKeys: d.AccessKeys,
		Events:     d.Events,
		EventsOn:   d.Apps,
		LoginCheck: d.LoginCheck,
	}))
	fpv1.RegisterConfigServiceServer(srv, newConfigServer(d.Configs, d.Apps))
	fpv1.RegisterIMGatewayServiceServer(srv, newIMServer(d.Apps, d.Limits))
	if d.Notify != nil {
		fpv1.RegisterNotifyServiceServer(srv, newNotifyServer(d.Notify, d.WechatMP, d.Apps))
	}
	if d.Users != nil {
		fpv1.RegisterUserServiceServer(srv, newUserServer(d.Users, d.Accounts, d.Auth, d.Apps))
	}

	return &Server{grpc: srv, hub: hub, configHub: configHub, events: d.Events, loginCheck: d.LoginCheck}
}

// Run 并行启动撤销事件与配置事件两条中继，阻塞到 ctx 取消，或其中一条
// 中继提前失败退出。在独立 goroutine 里调用。
//
// 两条中继完全独立（各自的 Redis 订阅、各自的 Ready、各自的分发循环），
// 谁都不等谁、谁失败都不拖累另一条继续尝试——但 ServeWhenReady 只能靠
// Run 的单个返回值判断"启动是否失败"，所以这里把两次失败合并成一次：
// 谁先返回非 nil 错误，Run 就立即返回那个错误，不等另一条。
//
// 提前返回时另一条中继的 goroutine 可能仍在运行，直到调用方的 ctx 被
// 取消——这是刻意的：等它一起退出的话，一条已确认失败、另一条尚未失败
// 也尚未超时的中继会让 Run 挂到 ctx 取消为止，"哪条先坏就该让启动立刻
// 失败"这条 fail-fast 语义（TestServeWhenReadyReportsSubscribeFailure
// 等既有测试守着）反而没了。调用方（ServeWhenReady 继而 main.go）在
// 收到失败后总会很快取消顶层 ctx，遗留 goroutine 的生命窗口因此很短。
//
// configHub 为 nil 时（测试直接构造 &Server{} 只填 hub，不经过 New，
// 只关心撤销这一条中继的时序）视为"没有配置中继"，只跑撤销这一条，
// 行为与本任务之前完全一致。
func (s *Server) Run(ctx context.Context) error {
	// 业务事件的唤醒订阅不参与就绪判定：它挂了投递还有轮询兜底，不该拖住整个服务启动。
	if s.events != nil {
		go s.events.Run(ctx)
	}
	// 登录校验的节点频道同理：订阅不上只是转发不过来，本实例自己的流照常能问。
	if s.loginCheck != nil {
		go s.loginCheck.Run(ctx)
	}
	if s.configHub == nil {
		return s.hub.Run(ctx)
	}
	errCh := make(chan error, 2)
	go func() { errCh <- s.hub.Run(ctx) }()
	go func() { errCh <- s.configHub.Run(ctx) }()
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			return err
		}
	}
	return nil
}

// Ready 在撤销与配置两条中继都确认完成各自的 Redis 订阅后关闭。
//
// 调用方必须在开始 Serve 之前等待它：Watch 一旦被 gRPC 分发到就会给
// 客户端发 ready，SDK 把 ready 当作"此后的撤销/配置变更不会漏推"的
// 承诺（proto WatchReady 的注释）。两条中继缺任何一条还没订阅上 Redis，
// 这份承诺对那一条就是假的——期间发布的事件永久丢失且没有任何信号提示
// SDK 收紧缓存窗口或重拉配置。fp 重启时全部 SDK 同时重连，这个窗口最
// 容易被撞上。完整推导见 RevokeHub.Ready 与 ConfigHub.Ready。
//
// configHub 为 nil 时只等 hub 这一条，兼容测试直接构造 &Server{} 的用法
// （见 Run 的注释）。
//
// Serve 自己不等这个信号：它的职责只是"接受连接"。等不等、等多久超时、
// 失败了怎么办，是 ServeWhenReady 的职责——直接调 Serve 的调用方要自己
// 负责先等这个信号，或者干脆用 ServeWhenReady。
func (s *Server) Ready() <-chan struct{} {
	if s.configHub == nil {
		return s.hub.Ready()
	}
	ready := make(chan struct{})
	go func() {
		<-s.hub.Ready()
		<-s.configHub.Ready()
		close(ready)
	}()
	return ready
}

// Serve 开始接受连接，阻塞到服务停止。
func (s *Server) Serve(lis net.Listener) error {
	return s.grpc.Serve(lis)
}

// ServeWhenReady 等撤销与配置两条中继都就绪（或其中一条提前失败、或
// 超时、或 ctx 被取消）之后再开始接受连接，阻塞到服务停止。
//
// 顺序不能反：Serve 一旦开始接受连接，Watch 就会给新连上来的 SDK 发
// ready，而 ready 是"此后的撤销/配置变更不会漏推"的承诺（见 Ready 的
// 注释）。这个承诺只有在两条中继都已经真正订阅上 Redis 之后才成立——
// 任何一条没订阅上时提前开始接受连接，恰好落在那条中继窗口里的事件就
// 会无声丢失，SDK 却毫不知情、不会收紧本地缓存窗口或重拉配置。fp 重启
// 时全部 SDK 同时重连，这个窗口最容易被撞上。
//
// 这段编排原本直接写在 cmd/fp/main.go 里（起 Run 的 goroutine、等
// Ready()/Run 失败/超时三选一、再起 Serve 的 goroutine），但 cmd/fp 是
// package main，这个仓库里没有任何测试基础设施覆盖它——把它改回"两个
// goroutine 各自起、谁都不等谁"，build/vet/全量测试依然全绿，没有任何
// 信号能告诉任何人这条本任务新增的关键安全性质被静默破坏了。挪进
// grpcapi.Server 之后，这段编排落进了已经有完整 bufconn 测试设施的包里：
// TestServeWhenReadyDoesNotAcceptBeforeReady 用 fakeSubscriber 卡住
// Subscribe，确定性地断言 Ready() 关闭之前 lis 不会被 Accept。
//
// case <-ctx.Done() 必须和 Ready()/runFailed/超时同级放在 select 里，
// 不能省略：main.go 传进来的 ctx 是进程级的可取消 ctx（signal.NotifyContext
// 来的），如果没有这一条，SIGTERM 恰好落在"订阅确认还没收到"这个窗口内
// （网络慢、Redis 抖动时能拉长到接近 timeout 前的任意时刻）就会有两个
// 后果：一是 Run 的 ctx 取消会经 h.subscribe 的失败分支被当成"订阅失败"
// 报给 runFailed（RevokeHub.Run 已经把这类失败统一成返回 nil，但如果
// 调用方自己不等 ctx.Done()，这个"nil"跟"ctx 还没到超时前一直没收到
// 任何信号"没有区别，只能傻等到 timeout 才返回），二是即使 Run 已经在
// ctx 取消后返回了 nil（不往 runFailed 送任何东西），ServeWhenReady
// 还是会一直卡到 timeout 才返回——一次本该毫秒级的关闭被拖成 10 秒。
// 加上这一条，两个问题一起解决：ctx 一旦结束就立刻返回 nil，不等
// timeout，也不会被误判成失败。
func (s *Server) ServeWhenReady(ctx context.Context, lis net.Listener, timeout time.Duration) error {
	// runFailed 只在 Run 未能撑到 ctx 取消、提前带错误退出时才会收到一个
	// 值（缓冲为 1，不会阻塞这个 goroutine）。Run 正常结束（ctx 取消，
	// 或 ctx 在订阅确认之前就被取消）永远返回 nil，什么都不会往这个
	// channel 里送——"一切正常"这件事已经由 Ready() 或者上面新加的
	// ctx.Done() 分支表达了，不需要 runFailed 重复表达一遍。
	runFailed := make(chan error, 1)
	go func() {
		if err := s.Run(ctx); err != nil {
			runFailed <- err
		}
	}()

	select {
	case <-ctx.Done():
		return nil
	case <-s.Ready():
	case err := <-runFailed:
		return fmt.Errorf("事件中继启动失败: %w", err)
	case <-time.After(timeout):
		return errors.New("等待事件中继就绪超时")
	}

	return s.Serve(lis)
}

// Shutdown 优雅关闭。
//
// 顺序不能变：先关 hub 与 configHub，让所有 Watch handler 返回，
// GracefulStop 才可能结束。反过来的话 GracefulStop 会等一条永不结束的
// 长流，进程永远停不下来。
//
// configHub 为 nil（测试直接构造 &Server{} 只填 hub）时跳过——没有这条
// 中继，也就没有什么需要关闭，行为与本任务之前完全一致。
func (s *Server) Shutdown(ctx context.Context) {
	s.hub.Close()
	if s.configHub != nil {
		s.configHub.Close()
	}
	// 交出投递租约：别的实例不必等租约过期就能接手。
	if s.events != nil {
		s.events.Close()
	}

	done := make(chan struct{})
	go func() {
		s.grpc.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		slog.Warn("grpcapi: 优雅关闭超时，强制停止")
		s.grpc.Stop()
	}
}
