// 与后端 internal/httpapi 里的 DTO 一一对应。
// 字段名必须与 Go 结构体的 json tag 完全一致。

export interface SessionPolicy {
  idleTimeoutSeconds: number
  idleTimeoutMobileSeconds: number
  maxLifetimeSeconds: number
  rotateIntervalSeconds: number
  extendIntervalSeconds: number
  tokenCacheTtlSeconds: number
}

export type ApplicationStatus = 'ACTIVE' | 'DISABLED'

export interface Application {
  id: string
  name: string
  code: string
  appId: string
  status: ApplicationStatus
  cookieDomain: string
  /** 这个应用里每个人自动拥有的角色 key。空串表示不设。 */
  defaultRoleKey: string
  session: SessionPolicy
  im: IMConfig
  /** 对外域名，终端用户账号接口按请求 Host 识别应用。 */
  domains: string[]
  account: AccountConfig
  createdAt: number
  updatedAt: number
}

/** 连接策略：新连顶旧连 / 已有连接就拒新 / 限制并发条数。 */
export type IMConnPolicy = 'replace' | 'reject' | 'limit'

/** 业务方自有认证的回调配置。null 表示这个应用不支持业务方令牌。 */
export interface IMBizAuth {
  verifyUrl: string
  timeoutMs: number
  cacheSize: number
}

/** 应用在 fp-im 里的接入配置。enabled 关着时这个应用连不上 fp-im。 */
export interface IMConfig {
  enabled: boolean
  connPolicy: IMConnPolicy
  connLimit: number
  allowGuest: boolean
  bizAuth: IMBizAuth | null
}

/** 应用对终端用户开放的账号接口配置。登记了域名即对外开放。 */
export interface AccountConfig {
  /** 验签：会话绑定设备，每个请求都校验设备签名。 */
  deviceBinding: boolean
  /** 只读：应用的 Watch 流声明接收业务事件后自动开启。 */
  events: boolean
}

export interface IMCredentialStatus {
  exists: boolean
}

export interface CreateApplicationResponse {
  application: Application
  /** 明文密钥，只在创建时返回这一次，之后无法读回。 */
  appSecret: string
}

export type FieldType = 'string' | 'int' | 'bool' | 'secret'

/** 与 internal/domain/field.go 的 Field 对应。管理 UI 靠它自动生成表单。 */
export interface Field {
  key: string
  label: string
  type: FieldType
  required: boolean
  default?: unknown
  help?: string
}

export interface ConnectorSchema {
  type: string
  fields: Field[]
}

export interface ConnectorConfig {
  type: string
  enabled: boolean
  config: Record<string, unknown>
}

export type UserStatus = 'ACTIVE' | 'FROZEN' | 'PENDING_DELETE' | 'DELETED'

export interface Identity {
  type: string
  subject: string
  lastLoginAt: number
}

export interface User {
  id: string
  nickname: string
  avatarUrl: string
  /** 存在 fp 里的头像的内容哈希，没有头像时为空串。图片经 /admin/api/avatars/{hash} 取。 */
  avatarHash: string
  gender: string
  status: UserStatus
  hasPassword: boolean
  identities: Identity[]
  createdAt: number
  /** 注册来源应用。只有详情接口返回；管理员手动建的号、或来源应用已删除时没有。 */
  registeredApp?: { appId: string; name: string }
}

export interface UserListResponse {
  items: User[]
  total: number
}

export interface UserSession {
  id: string
  appId: string
  ip: string
  ua: string
  mobile: boolean
  firstAuthAt: number
  idleExpiresAt: number
}

export interface LoginLog {
  id: string
  identityType: string
  subject: string
  event: string
  success: boolean
  reason: string
  ip: string
  ua: string
  createdAt: number
}

// --- 授权 ---------------------------------------------------------------

/** 角色是**全局**的，不属于某个应用。应用归属靠它挂了哪些应用的权限点。 */
export interface Role {
  id: string
  /** code 是身份，创建后不可修改（user_role.roles[] 与已签发会话都按它引用）。 */
  code: string
  name: string
  /** 空串表示没有父角色。 */
  parentId: string
  createdAt: number
}

export type PermissionStatus = 'normal' | 'stale' | 'manual'
export type PermissionSource = 'app' | 'manual'

export interface PermissionPoint {
  id: string
  /** 形如 GET:/orders/{id}。app 上报的由路由自动生成，manual 的由人填。 */
  key: string
  name: string
  kind: string
  source: PermissionSource
  /** 算出来的，不存库：normal / stale（过渡中）/ manual。 */
  status: PermissionStatus
  /** "过渡中"已经持续了多久，毫秒。其余状态为 0。 */
  staleForMs: number
  lastSeenAt: number
  createdAt: number
}

/** 授权的效果。空串表示没有授权（收回时也传空串）。 */
export type Effect = 'allow' | 'deny' | ''

/** 某个角色**直接**持有的一条授权，不含从父角色继承来的。 */
export interface RoleGrant {
  permissionId: string
  effect: Exclude<Effect, ''>
}

// --- 配置中心 -------------------------------------------------------------

/**
 * 配置分区。同名 key 在两个分区下是两个独立的配置项，各有各的值与版本
 * 序列。不再局限于 DEFAULT/WEB 两个固定值——管理端可以给一个应用建
 * 任意名字的分区（后端 domain.IsConfigType 只挡明显不合法的字符集），
 * 'DEFAULT' 是唯一保留名：应用天然就有，UI 上永远展示它这个标签页。
 */
export type ConfigPartition = string

export const DEFAULT_PARTITION: ConfigPartition = 'DEFAULT'

export interface ConfigSnapshot {
  /** 0 表示该分区还没有任何版本。 */
  seq: number
  /** 管理端提交的 YAML 原文，原样存取——注释就是备注，不再单独有 desc 字段。 */
  value: string
}

/** 与 internal/httpapi/config.go 的 configVersionDTO 对应，供 Task 14 的版本历史页使用。 */
export interface ConfigVersion {
  seq: number
  createdAt: number
}

export interface SaveConfigResponse {
  seq: number
}

// --- 访问密钥 -------------------------------------------------------------

export type AccessKeyStatus = 'ACTIVE' | 'DISABLED'
/** 算出来的展示状态：停用优先于过期。 */
export type AccessKeyState = 'active' | 'disabled' | 'expired'

export interface AccessKey {
  id: string
  accessKeyId: string
  remark: string
  /** 空串表示未绑定角色。 */
  roleKey: string
  allowedIps: string[]
  status: AccessKeyStatus
  state: AccessKeyState
  /** 0 表示永不过期。 */
  expiresAt: number
  /** 0 表示从未使用，精确到分钟。 */
  lastUsedAt: number
  createdAt: number
  updatedAt: number
}

export interface CreateAccessKeyResponse {
  accessKey: AccessKey
  /** SK 明文，只在创建时返回这一次。 */
  secret: string
}

/** 某个应用里这把 key 能调用的接口（角色继承已展开）。 */
export interface AppPermissions {
  appId: string
  appName: string
  points: { key: string; name: string }[]
}

// ---------------------------------------------------------------------------
// 通知中心（与 internal/httpapi/notify.go 的 DTO 一一对应）
// ---------------------------------------------------------------------------

export type NotifyChannel = 'sms' | 'email' | 'telegram' | 'wecom_bot' | 'dingtalk_bot' | 'webhook' | 'wechat_mp'

/** vendor：供应商侧已审核的模板，fp 只存原文供核对；custom：fp 自己渲染。 */
export type NotifyMode = 'vendor' | 'custom'

/** 供应商类型：代码里写死的实现。channel 为空表示由实例配置里的 channel 决定（log 类型）。 */
export interface NotifyProviderType {
  type: string
  channel: NotifyChannel | ''
  fields: Field[]
}

/** 供应商实例。config 里的 secret 字段已被后端脱敏成 ********，写回时原样传回表示保持原值。 */
export interface NotifyProvider {
  id: string
  type: string
  channel: NotifyChannel | ''
  description: string
  enabled: boolean
  config: Record<string, unknown>
  createdAt: number
  updatedAt: number
  /** 仅列表接口返回。 */
  templateCount?: number
}

/** 模板内容，各渠道只用其中一部分字段。 */
export interface NotifyContent {
  subject?: string
  content: string
  contentType?: string
  method?: string
  variables: string[]
  mentionedList?: string[]
  mentionedMobileList?: string[]
  atMobiles?: string[]
  isAtAll?: boolean
  /** 仅服务号：点开消息后跳转的网页。 */
  link?: string
}

export interface NotifyTemplateRow {
  code: string
  channel: NotifyChannel
  mode: NotifyMode
  description: string
  enabled: boolean
  providerCount: number
  updatedAt: number
}

/** 模板与供应商实例的关联。 */
export interface NotifyLink {
  providerId: string
  providerType: string
  providerDescription: string
  providerEnabled: boolean
  /** 该实例在供应商那边审核通过的模板 ID，仅 vendor 模式有值。 */
  providerTemplateId: string
  enabled: boolean
  priority: number
}

export interface NotifyTemplateDetail {
  code: string
  channel: NotifyChannel
  mode: NotifyMode
  content: NotifyContent
  description: string
  enabled: boolean
  createdAt: number
  updatedAt: number
  providers: NotifyLink[]
}

/** 供应商详情页里"被哪个模板引用"的一行。 */
export interface NotifyProviderUsage {
  code: string
  channel: NotifyChannel
  templateEnabled: boolean
  providerTemplateId: string
  enabled: boolean
  priority: number
}

export interface NotifyLog {
  id: string
  channel: string
  target: string
  code: string
  provider: string
  providerId: string
  appId: string
  success: boolean
  error: string
  createdAt: number
}

// --- 限频规则 -------------------------------------------------------------

export interface RateTier {
  /** 正整数 + s/m/h/d，例如 15m。 */
  window: string
  limit: number
}

/** 与 GET /applications/{id}/rate-limits 的 rules[] 对应。tiers 为空表示用 defaults。 */
export interface RateRule {
  key: string
  group: string
  label: string
  dim: string
  dimLabel: string
  kind: 'request' | 'fail'
  resetOnSuccess: boolean
  executor: 'fp' | 'kkdesk' | 'host'
  engine: 'redis' | 'memory' | 'local'
  observe: boolean
  msg: string
  defaults: RateTier[]
  tiers: RateTier[]
}

export interface RateLimitsResponse {
  seq: number
  rules: RateRule[]
}
