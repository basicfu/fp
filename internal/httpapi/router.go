package httpapi

import (
	"io/fs"
	"net/http"

	"github.com/basicfu/fp/sdk/resp"
	"github.com/go-chi/chi/v5"

	"github.com/basicfu/fp/internal/connector"
	"github.com/basicfu/fp/internal/domain"
	"github.com/basicfu/fp/internal/notify"
	"github.com/basicfu/fp/internal/service"
)

// Deps 是管理 API 需要的全部依赖。
type Deps struct {
	Admin    *service.AdminService
	Apps     *service.ApplicationService
	Users    *service.UserService
	Accounts *service.AccountService
	Sessions *service.SessionService
	Logs     *service.LoginLogService
	Registry *connector.Registry
	Authz    *service.AuthzService
	Configs  *service.ConfigService
	// RateLimits 是「限频规则」页的读写。
	RateLimits *service.RateLimitAdmin
	// SystemConfigs 管理 fp 自身启动配置的版本化存取，供控制台「系统配置」
	// 页面使用。
	SystemConfigs *service.SystemConfigService
	// IMCreds 管理 fp-im 网关的凭据。为 nil 时那两条路由不挂载。
	IMCreds *service.IMCredentialService
	// AccessKeys 管理控制台的访问密钥增删改查。为 nil 时整组路由不挂载。
	AccessKeys *service.AccessKeyService
	// Notify 管理通知的供应商、模板与发送记录。为 nil 时整组路由不挂载。
	Notify *service.NotifyService
	// Auth 处理三方扫码登录的回调（GET /oauth/callback，对公网）。为 nil 时不挂载。
	Auth *service.AuthService
	// WechatMP 处理服务号的事件推送（/wechat/mp/callback，对公网）。为 nil 时不挂载。
	WechatMP *service.WechatMPService
	// Account 是终端用户的账号接口（accountapi.NewRouter），挂在 /api/account 下。为 nil 时不挂载。
	// 由调用方构造而不是这里 import：它有自己的一套依赖（滑块题库、登录校验），与管理 API 无关。
	Account http.Handler

	// SecureCookies 决定管理端会话 cookie 是否带 Secure 属性。
	//
	// 生产必须为 true（cmd/fp 用 config.Config.IsProd() 填），否则那个有效期
	// 两小时、能开关应用/冻结账号/重置密码的平台管理员凭据会在任何一段明文
	// HTTP 上原样出现——反代前面掉了 TLS、内网跳板、有人手滑访问 http:// 都算。
	// 本地开发拿不到 TLS，所以不能无脑写死 true，只能由启动配置决定。
	SecureCookies bool

	// Console 是管理控制台的前端构建产物。为 nil（或其中没有 index.html）
	// 时，非 API 路径统一返回 503 加一句"请先构建前端"，而不是空白页。
	Console fs.FS
}

// AccountPrefix 是终端用户账号接口的前缀，见 Deps.Account。
const AccountPrefix = "/api/account"

// NewRouter 装配管理 UI 的 HTTP 路由。
//
// 这套 API 只服务管理控制台。SDK 走 gRPC（计划二）。对公网的有两个回调：三方扫码登录的
// /oauth/callback（终端用户浏览器）与服务号事件推送的 /wechat/mp/callback（微信服务器）；
// 终端用户账号接口 /api/account 经业务方网关转来，见 Deps.Account。
func NewRouter(d Deps) http.Handler {
	r := chi.NewRouter()
	// 响应格式协商(X-Resp-Format)、请求编号 rid、panic 兜底统一由 sdk/resp 负责, 取代 chi 的 RequestID / Recoverer:
	// 本进程里 /admin/api 与 /api/account 共用这一层, fp 与 kkdesk 的响应约定必须一致(见 sdk/resp 包注释)。
	r.Use(func(next http.Handler) http.Handler { return resp.Middleware(next, resp.Options{}) })
	// 管理控制台第一次给 fp 带来浏览器 UI：没有这个头，已登录管理员访问
	// 一个恶意页面就可能被 iframe 嵌套后 clickjack 成一次"停用应用"之类的
	// 点击。放在最前面而不是只加在 /admin/api 或静态兜底其中一支，保证
	// 三类响应（/healthz、/admin/api/*、静态兜底）都带上。
	r.Use(xFrameOptionsDeny)

	ah := &adminHandler{svc: d.Admin, secureCookies: d.SecureCookies}
	appH := &applicationHandler{svc: d.Apps}
	userH := &userHandler{users: d.Users, accounts: d.Accounts, sessions: d.Sessions, logs: d.Logs}
	connH := &connectorHandler{registry: d.Registry}
	authzH := &authzHandler{svc: d.Authz, apps: d.Apps}
	cfgH := &configHandler{svc: d.Configs}
	rateH := &rateLimitHandler{svc: d.RateLimits}
	sysCfgH := &systemConfigHandler{svc: d.SystemConfigs}
	imCredH := &imCredentialHandler{svc: d.IMCreds}
	akH := &accessKeyHandler{svc: d.AccessKeys, authz: d.Authz}
	nH := &notifyHandler{svc: d.Notify}

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	// /health 是给探活探针（LB、k8s 之类）用的：body 就是纯文本 "ok"，
	// 不是 JSON——探针一般只认状态码和字面量，不解析 JSON。/healthz
	// 是给人/脚本看的既有接口，两者并存，谁也不替代谁。
	r.Get("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	if d.Auth != nil {
		r.Get(service.OAuthCallbackPath, oauthCallback(d.Auth))
	}
	if d.WechatMP != nil {
		r.HandleFunc(notify.WechatMPCallbackPath, wechatMPCallback(d.WechatMP))
	}

	if d.Account != nil {
		r.Mount(AccountPrefix, d.Account)
	}

	r.Route("/admin/api", func(r chi.Router) {
		// API 的 404 必须是 JSON。少了这行，chi 会用它默认的纯文本 404，
		// 前端的 res.json() 会抛一个与真实原因无关的解析错误。
		r.NotFound(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusNotFound, errorBody{
				Code: domain.CodeRouteNotFound,
				Msg:  "接口不存在",
			})
		})

		r.Post("/login", ah.login)

		r.Group(func(r chi.Router) {
			r.Use(requireAdmin(d.Admin))

			r.Post("/logout", ah.logout)
			r.Get("/me", ah.me)
			r.Put("/me", ah.changeAccount)

			r.Get("/connectors", connH.list)

			r.Get("/applications", appH.list)
			r.Post("/applications", appH.create)
			r.Get("/applications/{id}", appH.get)
			// PATCH 而不是 PUT：这两个接口都是**局部更新**，只碰自己那几列，
			// 且 /applications/{id} 允许只传其中一个字段——省略或传 null 表示
			// 不改，显式传空字符串才是把 cookieDomain 清空。与下面 /session
			// 的全量替换语义刻意不同。
			r.Patch("/applications/{id}", appH.update)
			r.Patch("/applications/{id}/status", appH.setStatus)
			// 只允许删除已停用的应用，见 ApplicationService.Delete 的注释。
			r.Delete("/applications/{id}", appH.delete)
			// PUT 而不是 PATCH：这个接口是整份会话策略的**全量替换**。
			// decodeJSON 开了 DisallowUnknownFields、sessionPolicyDTO 六个字段
			// 都是非指针、SessionPolicy.Validate 又要求六项全部有值——只发其中
			// 一两项的"局部更新"必然 400。用 PATCH 命名等于承诺了一个做不到的
			// 语义。趁还没有任何消费方，先把动词改对。
			r.Put("/applications/{id}/session", appH.updateSession)
			// PUT 而不是 PATCH：这是 IM 接入配置的**全量替换**（关掉 bizAuth
			// 就是把它设成 null），与上面 /session 同一语义。
			r.Put("/applications/{id}/im", appH.updateIM)
			// 同为全量替换：域名列表与终端用户账号接口配置。
			r.Put("/applications/{id}/account", appH.updateAccount)
			r.Get("/applications/{id}/connectors", appH.listConnectors)
			r.Put("/applications/{id}/connectors/{type}", appH.putConnector)

			r.Get("/applications/{id}/config", cfgH.get)
			// PUT 而不是 PATCH：这是该分区配置的**全量替换**（新建、改值、
			// 改类型、删除都走它），与 /applications/{id}/session 同一语义。
			r.Put("/applications/{id}/config", cfgH.save)
			// DELETE 删的是**整个分区**的全部历史版本，不是清空当前值——
			// 与 PUT 一份空 value 是两件事（PUT 空值还会留一条"空"的新版本，
			// DELETE 是把这个分区从数据库里彻底抹掉）。
			r.Delete("/applications/{id}/config", cfgH.deleteType)
			r.Get("/applications/{id}/config/types", cfgH.listTypes)
			r.Get("/applications/{id}/config/versions", cfgH.listVersions)
			r.Get("/applications/{id}/config/versions/{seq}", cfgH.getVersion)
			r.Post("/applications/{id}/config/rollback", cfgH.rollback)
			r.Get("/applications/{id}/rate-limits", rateH.get)
			r.Put("/applications/{id}/rate-limits", rateH.save)

			r.Get("/system-config", sysCfgH.get)
			// PUT 而不是 PATCH：整份系统配置的全量替换，与
			// /applications/{id}/config 同一语义。
			r.Put("/system-config", sysCfgH.save)
			r.Get("/system-config/versions", sysCfgH.listVersions)
			r.Get("/system-config/versions/{seq}", sysCfgH.getVersion)
			r.Post("/system-config/rollback", sysCfgH.rollback)

			// IM 网关凭据。全库只有一份，所以不带 id。IMCreds 为 nil 时
			// （只测别的东西的装配）整组不挂载，而不是挂上去再空指针。
			if d.IMCreds != nil {
				r.Get("/im-credential", imCredH.status)
				r.Post("/im-credential/rotate", imCredH.rotate)
			}

			// 访问密钥。全局，不带应用 id。AccessKeys 为 nil 时整组不挂载；
			// 同时要求 Authz 非 nil——akH.permissions 内部会调
			// h.authz.RolePermissionsByApp，只给 AccessKeys 不给 Authz 的装配会在
			// 那个接口空指针 panic，防御性判空。
			if d.AccessKeys != nil && d.Authz != nil {
				r.Get("/access-keys", akH.list)
				r.Post("/access-keys", akH.create)
				r.Get("/access-keys/{id}", akH.get)
				r.Get("/access-keys/{id}/permissions", akH.permissions)
				r.Patch("/access-keys/{id}", akH.update)
				r.Patch("/access-keys/{id}/status", akH.setStatus)
				r.Delete("/access-keys/{id}", akH.remove)
			}

			// 通知中心。供应商与模板全局共享，不带应用 id。Notify 为 nil 时整组不挂载。
			// PATCH：provider 与 template 的更新都是局部更新；关联的 PUT 是全量替换。
			if d.Notify != nil {
				r.Get("/notify/provider-types", nH.providerTypes)
				r.Get("/notify/providers", nH.listProviders)
				r.Post("/notify/providers", nH.createProvider)
				r.Get("/notify/providers/{id}", nH.getProvider)
				r.Patch("/notify/providers/{id}", nH.updateProvider)
				r.Delete("/notify/providers/{id}", nH.deleteProvider)
				r.Get("/notify/providers/{id}/templates", nH.providerTemplates)
				r.Get("/notify/templates", nH.listTemplates)
				r.Post("/notify/templates", nH.createTemplate)
				r.Get("/notify/templates/{code}", nH.getTemplate)
				r.Patch("/notify/templates/{code}", nH.updateTemplate)
				r.Delete("/notify/templates/{code}", nH.deleteTemplate)
				r.Put("/notify/templates/{code}/providers/{providerId}", nH.setLink)
				r.Delete("/notify/templates/{code}/providers/{providerId}", nH.removeLink)
				r.Post("/notify/templates/{code}/test", nH.testSend)
				r.Get("/notify/logs", nH.listLogs)
			}

			r.Get("/users", userH.list)
			r.Post("/users", userH.create)
			r.Get("/users/{id}", userH.get)
			r.Patch("/users/{id}/status", userH.setStatus)
			r.Put("/users/{id}/password", userH.setPassword)
			r.Delete("/users/{id}/avatar", userH.clearAvatar)
			r.Get("/avatars/{hash}", userH.avatar)
			r.Get("/users/{id}/sessions", userH.listSessions)
			r.Delete("/users/{id}/sessions", userH.revokeAllSessions)
			r.Delete("/users/{id}/sessions/{sid}", userH.revokeSession)
			r.Get("/users/{id}/login-logs", userH.listLoginLogs)
			r.Get("/users/{id}/roles", authzH.getUserRoles)
			r.Put("/users/{id}/roles", authzH.setUserRoles)

			// 授权：角色是全局的，权限点属于应用。
			r.Get("/roles", authzH.listRoles)
			r.Post("/roles", authzH.createRole)
			// PATCH 而不是 PUT：只改 name 与 parentId，key 是身份、不可改。
			r.Patch("/roles/{id}", authzH.updateRole)
			r.Delete("/roles/{id}", authzH.deleteRole)
			// 授权编辑器回显用：这个角色直接持有哪些权限点。
			r.Get("/roles/{id}/permissions", authzH.roleGrants)
			// 授予/收回：effect 为空串表示收回。
			r.Put("/roles/{id}/permissions/{pid}", authzH.setRolePermission)

			r.Get("/applications/{id}/permissions", authzH.listPermissions)
			r.Post("/applications/{id}/permissions", authzH.createPermission)
			r.Patch("/applications/{id}/default-role", authzH.setDefaultRole)
			r.Patch("/permissions/{pid}", authzH.updatePermission)
			r.Delete("/permissions/{pid}", authzH.deletePermission)
			// 删除前必须先调它并提示"当前有 N 个角色持有它"——没有可逆的
			// 停用态，删除就是真删（连带删授权关系）。
			r.Get("/permissions/{pid}/holders", authzH.permissionHolders)
		})
	})

	// 放在最后：chi 的路由匹配偏好更具体的模式，/healthz 与 /admin/api/*
	// 都比 /* 具体，不会被这条吃掉。
	//
	// 【终审】只对 GET/HEAD 注册，不能用 r.Handle（对全部方法生效）。
	// 前端某处如果漏写 /admin/api 前缀，DELETE/PATCH/PUT 这类写请求会落到
	// 这条通配；如果不管方法一律回 200 + index.html，前端 api.ts 会在
	// res.json() 上抛一个和"URL 前缀写错"毫无关系的解析错误，事故排查
	// 会被带偏。GET/HEAD 之外的方法交给 chi 的默认行为（找不到匹配方法时
	// 405，路径本身也未知时 404），都不是 200。
	console := newStaticHandler(d.Console)
	r.Get("/*", console.ServeHTTP)
	r.Head("/*", console.ServeHTTP)

	return r
}
