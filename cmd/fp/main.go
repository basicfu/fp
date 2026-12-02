// Command fp 是 Foundation Platform 的服务端进程。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/basicfu/fp/internal/accountapi"
	"github.com/basicfu/fp/internal/accountapi/captcha"
	"github.com/basicfu/fp/internal/cluster"
	"github.com/basicfu/fp/internal/config"
	"github.com/basicfu/fp/internal/connector"
	"github.com/basicfu/fp/internal/domain"
	"github.com/basicfu/fp/internal/grpcapi"
	"github.com/basicfu/fp/internal/httpapi"
	"github.com/basicfu/fp/internal/logging"
	"github.com/basicfu/fp/internal/notify"
	"github.com/basicfu/fp/internal/objstore"
	"github.com/basicfu/fp/internal/ratelimit"
	"github.com/basicfu/fp/internal/service"
	"github.com/basicfu/fp/internal/store"
	"github.com/basicfu/fp/web"
)

// deletionSweepInterval 是注销清理任务的周期。冷静期按天计，一小时的延迟对"7 天后删除"无关紧要，
// 而更密的周期只是在多数时候空跑一条查询。
const deletionSweepInterval = time.Hour

// appEventPruneInterval 是清理已确认业务事件的周期。保留期按天计，每小时一次足够。
const appEventPruneInterval = time.Hour

// objectGCInterval 是待删对象的清理周期。
const objectGCInterval = time.Minute

func main() {
	if len(os.Args) > 1 {
		os.Exit(runSubcommand(os.Args[1:], os.Stdout, os.Stderr))
	}
	if err := run(); err != nil {
		slog.Error("fp 启动失败", "err", err)
		os.Exit(1)
	}
}

// resolveBootstrapAdmin 两项都为空时落到内置默认值 admin/admin。系统
// 配置表首次启动必然是空的，不给默认值会导致数据库里一个管理员都没有、
// 谁都登不进控制台去创建这张表的第一条记录——见
// docs/superpowers/specs/2026-09-21-fp-system-config-design.md 第六节。
// EnsureBootstrap 靠 WHERE NOT EXISTS 判空（ON CONFLICT 只兜两实例同时首启的
// 竞态），这个默认值只在"库里还没有任何管理员"时才真正生效。
func resolveBootstrapAdmin(cfg config.BootstrapAdmin) config.BootstrapAdmin {
	if cfg.User == "" && cfg.Password == "" {
		return config.BootstrapAdmin{User: service.DefaultAdminUsername, Password: service.DefaultAdminPassword}
	}
	return cfg
}

// seedDefaultsYAML 在系统配置表还没有任何版本（cur.Seq == 0）时，把 cfg
// 序列化成 YAML 原文，供调用方存成第一版；已经有版本时返回
// ok=false，调用方不该覆盖管理员可能已经改过的内容。
//
// 拆成纯函数是为了不经过真实数据库也能测——真正的写库动作
// （SystemConfigService.Save）留在 run() 里，那一步本身不值得单独测，
// service 层已经测过 Save 自己的行为。
func seedDefaultsYAML(cur domain.SystemConfig, cfg *config.Config) (yamlText string, ok bool, err error) {
	if cur.Seq != 0 {
		return "", false, nil
	}
	yamlText, err = config.ToYAML(cfg)
	if err != nil {
		return "", false, err
	}
	return yamlText, true, nil
}

func run() error {
	pgURL, err := config.RequireEnv("FP_POSTGRES_URL")
	if err != nil {
		return err
	}
	redisURL, err := config.RequireEnv("FP_REDIS_URL")
	if err != nil {
		return err
	}
	// FP_ENV 有默认值（不像上面两个连接串那样缺了就不能启动）：一是决定
	// SecureCookies 这类 prod 专属校验，二是决定日志要不要同时落盘（见
	// logging.Setup），两者都在 Postgres 连上、系统配置读到之前就要知道，
	// 所以跟连接串一样在最前面读，不等系统配置。
	env := config.EnvOr("FP_ENV", "DEV")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := store.OpenPostgres(ctx, pgURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := store.Migrate(ctx, pool); err != nil {
		return err
	}
	if err := store.EnsureBuiltinRoles(ctx, pool); err != nil {
		return err
	}

	rdb, err := store.OpenRedis(ctx, redisURL)
	if err != nil {
		return err
	}
	defer rdb.Close()

	// 系统配置必须在 Postgres 连上之后才能读——它本身就存在数据库里。
	// 见 docs/superpowers/specs/2026-09-21-fp-system-config-design.md 第三节。
	systemConfigs := service.NewSystemConfigService(pool)
	sysCfg, err := systemConfigs.Current(ctx)
	if err != nil {
		return err
	}
	cfg, err := config.Parse(sysCfg.Value, env)
	if err != nil {
		return err
	}
	cfg.BootstrapAdmin = resolveBootstrapAdmin(cfg.BootstrapAdmin)

	// 系统配置表还没有任何版本（全新库）时，把刚解析出来的默认值（含
	// bootstrap_admin 的 admin/admin 兜底）写成第一版——「系统配置」页面
	// 第一次打开就有真实内容可以直接改，不是一个空编辑框加一段 placeholder。
	// 已经有人存过版本时不碰，不能覆盖管理员可能已经改过的内容。
	if yamlText, ok, err := seedDefaultsYAML(sysCfg, cfg); err != nil {
		return err
	} else if ok {
		if _, err := systemConfigs.Save(ctx, yamlText); err != nil {
			return err
		}
	}

	log := logging.Setup(cfg.Log.Level, cfg.Env)
	log.Info("数据库迁移完成")

	sessionStore := store.NewSessionStore(rdb)
	revokePub := store.NewRevokePublisher(rdb)
	epochStore := store.NewEpochStore(rdb)
	// configPub 要在 appSvc 之前构造：应用的 IM 接入配置变更也走这条广播
	// （见 service.WithIMConfigPublisher）。
	configPub := store.NewConfigPublisher(rdb)

	objects := openObjectStore(cfg.OSS)
	userSvc := service.NewUserService(pool, service.WithObjectStore(objects),
		service.WithAvatarMaxBytes(cfg.AccountAPI.AvatarMaxMB.Bytes()))
	if objects != nil {
		go service.NewObjectGC(pool, objects).Run(ctx, objectGCInterval)
	}
	loginCodes := service.NewLoginCodeService(rdb)

	registry := connector.NewRegistry()
	if err := registry.Register(connector.NewPassword(userSvc)); err != nil {
		return err
	}
	if err := registry.Register(connector.NewSMSCode(loginCodes)); err != nil {
		return err
	}
	if err := registry.Register(connector.NewWechatWeb()); err != nil {
		return err
	}
	if err := registry.Register(connector.NewWechatApp()); err != nil {
		return err
	}

	appSvc := service.NewApplicationService(pool, registry, service.WithIMConfigPublisher(configPub))

	// 业务事件表要在会话、登录、注销、微信订阅之前建好：它们都要先写事件再改状态。
	appEventSignal := store.NewAppEventSignal(rdb)
	appEvents := service.NewAppEvents(pool, appSvc, appEventSignal)
	userSvc.SetProfileEvents(appEvents)
	go appEvents.RunPrune(ctx, appEventPruneInterval)

	sessionSvc := service.NewSessionService(sessionStore, revokePub, epochStore,
		service.WithSessionEvents(appEvents), service.WithSessionApps(appSvc))

	adminSvc := service.NewAdminService(pool, rdb)
	if err := adminSvc.EnsureBootstrap(ctx, cfg.BootstrapAdmin.User, cfg.BootstrapAdmin.Password); err != nil {
		return err
	}

	logSvc := service.NewLoginLogService(pool)
	authzSvc := service.NewAuthzService(pool, service.WithAuthzPublisher(revokePub))

	imCredSvc := service.NewIMCredentialService(pool)
	accessKeySvc := service.NewAccessKeyService(pool, revokePub)

	configSvc := service.NewConfigService(pool, configPub,
		service.WithConfigPushHook(func(ctx context.Context, appID uuid.UUID, typ string) {
			if typ != domain.ConfigTypeDefault {
				return
			}
			app, err := appSvc.GetByID(ctx, appID)
			if err == nil && app.IM.Enabled {
				err = configPub.PublishIM(ctx, app.ID, app.AppID)
			}
			if err != nil {
				log.Warn("通知 fp-im 刷新连接限频失败,要等它下次加载该应用才生效", "appId", appID, "err", err)
			}
		}))

	// 发码收件人规则的默认值来自系统配置，控制台「限频规则」页配了的以页面为准。
	guard := ratelimit.NewGuard(rdb,
		ratelimit.WithDefault(ratelimit.SMSSendTarget, rateTiers(cfg.VerifyCode.RateLimit.SMS)),
		ratelimit.WithDefault(ratelimit.EmailSendTarget, rateTiers(cfg.VerifyCode.RateLimit.Email)))
	rateRules := service.NewRateRules(configSvc)
	go rateRules.Run(ctx, configPub)
	limits := service.NewLimits(guard, rateRules, appSvc)

	// 供应商类型写死在代码里；log 类型只在非 prod 环境可建，本机不用真实凭据就能走通整条通知链路。
	// 只认 DEV：staging 之类的非 prod 环境未必连得到这台代理。
	if strings.EqualFold(cfg.Env, "dev") {
		if err := notify.UseProxy(notify.DevProxy); err != nil {
			return err
		}
		log.Info("通知模块走开发代理", "proxy", notify.DevProxy)
	}
	wechatMPSvc := service.NewWechatMPService(pool, rdb, service.WithWechatMPPublisher(revokePub),
		service.WithWechatMPEvents(appEvents), service.WithWechatMPLimits(limits))
	notifySvc := service.NewNotifyService(pool, rdb, notify.DefaultRegistry(), service.WithNotifyProd(cfg.IsProd()),
		service.WithNotifyRecipients(domain.NotifyChannelWechatMP, wechatMPSvc.ResolveRecipient))

	authSvc := service.NewAuthService(service.AuthDeps{
		Apps:     appSvc,
		Users:    userSvc,
		Sessions: sessionSvc,
		Logs:     logSvc,
		Registry: registry,
		Limits:   limits,
		Codes:    loginCodes,
		Notifier: notifySvc,
		// 短信验证码模板固定是 verify_code，邮件的可在系统配置里改。
		EmailCodeTemplate: cfg.VerifyCode.EmailTemplate,
		Authz:             authzSvc,
		OAuth:             service.NewOAuthStore(rdb),
		PublicURL:         cfg.PublicURL,
		Events:            appEvents,
	})

	accountSvc := service.NewAccountService(userSvc, sessionSvc, epochStore, logSvc,
		service.WithDeletionCoolingOff(time.Duration(cfg.AccountDeletion.CoolingOffDays)*24*time.Hour),
		service.WithAccountEvents(appEvents), service.WithAccountLimits(limits))
	// 每个实例都跑：领取用行锁跳过，多实例并发不会重复处理，也不需要选主。
	go accountSvc.RunDeletionSweep(ctx, deletionSweepInterval)

	// 登录校验的跨实例转发：fp 核心自己一套节点心跳与节点频道（fp:core:*），与 fp-im 的键不重叠。
	// 不攒批：转发是请求-应答，攒批只会把 3 秒预算吃掉一截。
	coreNodes := cluster.NewLiveness(rdb, cluster.Keys{Prefix: "fp:core"}, uuid.Must(uuid.NewV7()).String(),
		3*time.Second, 10*time.Second)
	coreRunner, err := cluster.NewRunner(rdb, 0, 0)
	if err != nil {
		return err
	}
	loginCheckRelay := grpcapi.NewLoginCheckRelay(coreNodes, cluster.NewBus(rdb, coreRunner, cluster.Keys{Prefix: "fp:core"}))

	// 滑块题库每个实例一份,只有 Pool.Run 一个协程出图,CPU 占用封顶一个核。
	captchaSvc, err := captcha.NewService(ctx, rdb)
	if err != nil {
		return err
	}
	go captchaSvc.Pool.Run(ctx)
	accountAPI := accountapi.NewRouter(accountapi.Deps{
		Apps: appSvc, Auth: authSvc, Users: userSvc, Accounts: accountSvc, WechatMP: wechatMPSvc,
		Sessions: sessionSvc, Guard: service.NewDeviceGuard(store.NewNonceStore(rdb)),
		Check:   service.NewLoginCheck(loginCheckRelay, service.LoginCheckOptions{}),
		Captcha: captchaSvc, Redis: rdb, TrustedProxies: cfg.AccountAPI.Proxies(),
		Avatars: service.NewAvatarUploads(userSvc, limits),
	})

	httpSrv := &http.Server{
		Addr: cfg.HTTP.Addr,
		Handler: httpapi.NewRouter(httpapi.Deps{
			Admin:         adminSvc,
			Apps:          appSvc,
			Users:         userSvc,
			Accounts:      accountSvc,
			Sessions:      sessionSvc,
			Logs:          logSvc,
			Registry:      registry,
			Authz:         authzSvc,
			Configs:       configSvc,
			RateLimits:    service.NewRateLimitAdmin(appSvc, configSvc, guard),
			SystemConfigs: systemConfigs,
			IMCreds:       imCredSvc,
			AccessKeys:    accessKeySvc,
			Notify:        notifySvc,
			Auth:          authSvc,
			WechatMP:      wechatMPSvc,
			Account:       accountAPI,
			// 生产环境的管理端 cookie 必须带 Secure。
			SecureCookies: cfg.IsProd(),
			Console:       web.Dist(),
		}),
	}

	// fatalErr 收后台服务（HTTP、gRPC）的致命错误。带缓冲，保证两个
	// goroutine 都不会因为没人接收而卡在发送上；容量给到二者各投一次。
	//
	// 存在的理由：下面两个 goroutine 失败时都只是 stop() 触发关闭流程，
	// 不会让 run() 直接返回错误——如果只记日志、不让退出码也反映这类
	// 失败，"fp 重启时 Redis 恰好抖动导致 gRPC 撤销中继一直连不上"这种
	// 场景，从进程管理器的角度看会和一次干净的 SIGTERM 优雅关闭没有任何
	// 区别（都是退出码 0）。systemd/k8s 之类只看退出码决定要不要告警、
	// 要不要重启，这正是"等 Ready 再 Serve"这整套设计要防的场景里最容易
	// 被漏判的一种。
	fatalErr := make(chan error, 2)

	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fatalErr <- fmt.Errorf("HTTP 服务异常退出: %w", err)
			stop()
		}
	}()

	go coreNodes.Run(ctx)
	defer func() {
		// 正常退出立刻摘掉登记，别的实例不必等判死阈值才不选本实例。
		dctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := coreNodes.Deregister(dctx); err != nil {
			log.Warn("摘除节点登记失败，等它过期", "err", err)
		}
	}()

	grpcSrv := grpcapi.New(grpcapi.Deps{
		Auth:       authSvc,
		Apps:       appSvc,
		IMCreds:    imCredSvc,
		Pub:        revokePub,
		Authz:      authzSvc,
		Configs:    configSvc,
		Limits:     limits,
		ConfigPub:  configPub,
		AccessKeys: accessKeySvc,
		Notify:     notifySvc,
		WechatMP:   wechatMPSvc,
		Users:      userSvc,
		Accounts:   accountSvc,
		Events:     grpcapi.NewEventDispatcher(appEvents, store.NewLease(rdb), appEventSignal, grpcapi.DispatchConfig{}),
		LoginCheck: loginCheckRelay,
	})

	grpcLis, err := net.Listen("tcp", cfg.GRPC.Addr)
	if err != nil {
		return fmt.Errorf("监听 gRPC 地址 %s: %w", cfg.GRPC.Addr, err)
	}

	// ServeWhenReady 内部会先等撤销中继订阅上 Redis 才开始接受连接——这条
	// 编排本身连同"为什么顺序不能反"的完整推导见 grpcapi.Server.ServeWhenReady
	// 的注释。
	go func() {
		if err := grpcSrv.ServeWhenReady(ctx, grpcLis, 10*time.Second); err != nil {
			fatalErr <- fmt.Errorf("gRPC 服务异常退出: %w", err)
			stop()
		}
	}()
	// 会话过期扫描等服务就绪再起：刚启动、还没对外服务的实例不必抢着领取。多实例都跑，领取是原子的。
	sessionExpiry := service.NewSessionExpiry(sessionStore, epochStore, appEvents, appSvc, service.SessionExpiryOptions{})
	go func() {
		select {
		case <-grpcSrv.Ready():
			_ = sessionExpiry.Run(ctx)
		case <-ctx.Done():
		}
	}()
	log.Info("fp 启动", "env", cfg.Env, "http", cfg.HTTP.Addr, "grpc", cfg.GRPC.Addr)

	<-ctx.Done()
	log.Info("fp 收到退出信号，正在关闭")

	// gRPC 与 HTTP 各给独立的 10 秒关闭预算，不共用一个 ctx：gRPC 那边要等
	// 存活的 Watch 长流退出，关闭复杂度比 HTTP（只需等存量请求跑完）更高，
	// 更容易把预算用满。共用一个 ctx 的话，gRPC 一用满，HTTP 拿到的就是
	// 一个已经过期的 ctx，Shutdown 立刻返回超时错误——排障会被引去查 HTTP，
	// 而 HTTP 本身其实毫无问题，真正的原因在 gRPC 那边。两边各给满额 10
	// 秒，而不是对半分：这两个子系统原本各自的预期就是"10 秒关闭窗口"，
	// 对半分会让两边的容忍度都比设计时缩水一半，且不解决"谁误报"的问题，
	// 只是把误报的门槛都拉低了。
	grpcShutdownCtx, grpcCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer grpcCancel()
	grpcSrv.Shutdown(grpcShutdownCtx)

	httpShutdownCtx, httpCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer httpCancel()
	if err := httpSrv.Shutdown(httpShutdownCtx); err != nil {
		log.Error("HTTP 优雅关闭超时", "err", err)
	}

	// 区分"收到外部信号的正常退出"与"后台服务把自己搞挂了、靠 stop()
	// 间接触发的退出"：前者返回 nil（退出码 0），后者把错误传出去，
	// main() 会打印"fp 启动失败"并以退出码 1 结束。不能让这两种情况在
	// 退出码上无法区分。
	//
	// 排空而不是只读一次：HTTP 与 gRPC 若同时失败（比如系统性资源耗尽
	// 同时打到两个监听），只读一次会让先写入之外的另一个错误永久丢失——
	// 退出码依然正确，但双重故障恰恰是最需要完整诊断信息的场景。
	//
	// 用非阻塞 select 排空，而不是 close(fatalErr) 再 range：想 close 得
	// 先确定两个 goroutine 都不可能再往里写了——直觉上"两个 Shutdown 都
	// 已经返回"应该意味着这一点，但 grpc-go 的 Serve() 返回与 Shutdown()
	// 内部 GracefulStop()/Stop() 返回，是被同一个内部信号唤醒的两个独立
	// goroutine，彼此谁先返回到自己的调用方没有保证；虽然两者的公开契约
	// 都保证优雅停止后 Serve 返回 nil（这条路径根本不会往 fatalErr 发送，
	// 所以实践中不会真的因为这个时序问题丢错误或 panic），但没有任何
	// 机制能让这里 100% 确信"此刻两个 goroutine 都已经执行过它们的发送
	// 语句"。贸然 close 一个理论上可能还有人在发送的 channel，代价是
	// panic（send on closed channel）——用非阻塞 select 排空，即使真的
	// 漏读了一个理论上极罕见的迟发错误，后果也只是"少了一条诊断信息"，
	// 比"关闭阶段直接 panic 整个进程"安全得多。
	//
	// errors.Join 对空切片返回 nil，正常退出路径的返回值不受影响。
	var errs []error
drain:
	for {
		select {
		case err := <-fatalErr:
			errs = append(errs, err)
		default:
			break drain
		}
	}
	return errors.Join(errs...)
}

// openObjectStore 按配置建对象存储。没配（bucket 为空）或配错时返回 nil：头像上传返回不可用，其余功能不受影响。
// 配错不让 fp 起不来——登录、会话这些核心功能不该被一个头像配置拖下线。
func openObjectStore(cfg config.OSS) objstore.Store {
	objects, err := objstore.New(cfg)
	if err != nil {
		slog.Error("对象存储配置有误，按未配置处理：头像上传不可用", "err", err)
		return nil
	}
	return objects
}

// rateTiers 把系统配置里的发码频率规则换成限频档位。
func rateTiers(rules []config.RateRule) []ratelimit.Tier {
	out := make([]ratelimit.Tier, 0, len(rules))
	for _, r := range rules {
		out = append(out, ratelimit.Tier{Window: ratelimit.FormatWindow(r.Window), Limit: int64(r.Limit)})
	}
	return out
}
