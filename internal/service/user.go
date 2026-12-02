package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/basicfu/fp/internal/domain"
	"github.com/basicfu/fp/internal/objstore"
)

// minPasswordLength 是密码最小长度（按 rune 计）。第一阶段只做长度校验，
// 完整密码策略随 password connector 的配置项在后续阶段落地。
const minPasswordLength = 8

// maxPasswordBytes 是 bcrypt 的硬上限：超过 72 字节它直接返回 ErrPasswordTooLong。
// 必须在调用 bcrypt 之前自己拦住，否则那个错误会被包成普通 error、匹配不上任何
// 哨兵，最终变成 500——而触发它只需要一个 73 字符的密码管理器口令，或者约 25 个汉字。
const maxPasswordBytes = 72

const userColumns = `
	id, password_hash, nickname, avatar_url, avatar_hash, gender, status,
	coalesce((extract(epoch from delete_submitted_at) * 1000)::bigint, 0),
	(extract(epoch from created_at) * 1000)::bigint,
	(extract(epoch from updated_at) * 1000)::bigint`

// userColumnsPrefixed 与 userColumns 列顺序完全一致，仅加上 u. 前缀，
// 因此可以复用同一个 scanUser。
const userColumnsPrefixed = `
	u.id, u.password_hash, u.nickname, u.avatar_url, u.avatar_hash, u.gender, u.status,
	coalesce((extract(epoch from u.delete_submitted_at) * 1000)::bigint, 0),
	(extract(epoch from u.created_at) * 1000)::bigint,
	(extract(epoch from u.updated_at) * 1000)::bigint`

const identityColumns = `
	id, user_id, type, subject, union_key, credential,
	coalesce((extract(epoch from last_login_at) * 1000)::bigint, 0),
	(extract(epoch from created_at) * 1000)::bigint, nickname`

// UserService 管理用户、登录标识与应用注册关系。
type UserService struct {
	pool *pgxpool.Pool
	// objects 为 nil 表示没配对象存储：头像上传返回 OBJECT_STORE_UNAVAILABLE。
	objects objstore.Store
	// avatarMax 是头像上限（字节）。
	avatarMax int64
	// events 为 nil 时资料变更不发 profile_changed（测试、子命令）。
	events *AppEvents
}

// SetProfileEvents 让资料变更发 profile_changed 事件。不做成 UserOption：事件表依赖的应用服务
// 要先拿到 UserService（密码连接器），构造时还没有事件表。只在启动时、开始服务前调用。
func (s *UserService) SetProfileEvents(e *AppEvents) { s.events = e }

// profileChanged 在资料变更提交后发事件，给同账号别的设备即时跟上（业务方收到即重取资料）。
// 不进变更的事务、写失败只记日志：这只是提示，丢了业务方下次重取资料时照样跟上，
// 不能因为它把已经生效的修改报成失败。
func (s *UserService) profileChanged(ctx context.Context, userID uuid.UUID) {
	if s.events == nil {
		return
	}
	if err := s.events.AppendForUserApps(context.WithoutCancel(ctx), userID, domain.EventProfileChanged, struct{}{}); err != nil {
		slog.Warn("service: 写资料变更事件失败", "userId", userID, "err", err)
	}
}

// UserOption 是 NewUserService 的可选依赖。用变参选项而不是加形参：
// 构造点有二十多处，绝大多数（测试）不碰头像。
type UserOption func(*UserService)

// WithObjectStore 注入头像所在的对象存储。
func WithObjectStore(st objstore.Store) UserOption {
	return func(s *UserService) { s.objects = st }
}

// WithAvatarMaxBytes 换掉默认的头像上限（domain.AvatarMaxBytes）。
func WithAvatarMaxBytes(n int64) UserOption {
	return func(s *UserService) { s.avatarMax = n }
}

// AvatarMaxBytes 是头像上限（字节），HTTP 与 gRPC 入口共用。
func (s *UserService) AvatarMaxBytes() int64 { return s.avatarMax }

// NewUserService 构造 UserService。
func NewUserService(pool *pgxpool.Pool, opts ...UserOption) *UserService {
	s := &UserService{pool: pool, avatarMax: domain.AvatarMaxBytes}
	for _, o := range opts {
		o(s)
	}
	return s
}

// EnsureIdentityInput 描述一次"确保某个登录标识存在"的请求。
type EnsureIdentityInput struct {
	Type    string
	Subject string
	// UnionKey 非空时参与跨 Type 归并（微信 unionId）。
	UnionKey string
	// Credential 存第三方 token 等。密码不走这里。
	Credential string
	// Nickname 仅在需要新建用户时用作初始昵称。
	Nickname string
	// AvatarURL 仅在需要新建用户时用作初始头像（三方头像地址）。
	AvatarURL string
}

func (in EnsureIdentityInput) validate() error {
	if in.Type == "" {
		return domain.Failf(domain.ErrInvalidArgument, domain.CodeInvalidArgument, "identity 类型不能为空")
	}
	if in.Subject == "" {
		return domain.Failf(domain.ErrInvalidArgument, domain.CodeInvalidArgument, "identity subject 不能为空")
	}
	return nil
}

// normalize 把 subject 规整成唯一形式。
//
// 归并靠的是 (type, subject) 的字面相等，所以"同一个人的两种写法"必须在**进入
// 归并之前**收敛成一个值，否则 Alice@Example.com 与 alice@example.com 会变成两个账号。
// 规整只能有一处实现：放在各 connector 里的话，两个 connector 规整方式不一致就会
// 破坏归并不变式。
//
// 手机号刻意不做规整：登录方式那层只认光秃秃的 11 位号码，"+86..." 根本
// 不会被判成 phone。完整的 E.164 处理需要国际号码策略，属于后续阶段。
func normalizeSubject(identityType, subject string) string {
	switch identityType {
	case domain.IdentityTypeEmail, domain.IdentityTypeUsername:
		return strings.ToLower(strings.TrimSpace(subject))
	default:
		return strings.TrimSpace(subject)
	}
}

func (in EnsureIdentityInput) normalize() EnsureIdentityInput {
	in.Subject = normalizeSubject(in.Type, in.Subject)
	in.UnionKey = strings.TrimSpace(in.UnionKey)
	return in
}

// EnsureUserWithIdentity 按归并规则找到或创建用户，并确保该登录标识挂在其名下。
//
// 归并规则（设计文档 4.3）：
//  1. (type, subject) 已存在 → 直接复用其 user，不新建任何行
//  2. UnionKey 非空且已有同 union_key 的 identity → 复用该 user，新建一行 identity
//  3. 否则新建 user + identity
//
// 返回的 created 表示是否新建了用户。
func (s *UserService) EnsureUserWithIdentity(ctx context.Context, in EnsureIdentityInput) (*domain.User, *domain.Identity, bool, error) {
	// 先规整再校验，顺序不能反。validate 只拦空串，而 "   " 能通过 validate、
	// 却会被 normalize 削成空串落库；再叠加 UNIQUE (type, subject)，
	// 所有空白 subject 会折叠成同一行——两个毫不相干的人共用一个账号。
	in = in.normalize()
	if err := in.validate(); err != nil {
		return nil, nil, false, err
	}

	user, identity, created, err := s.ensureOnce(ctx, in)
	// 并发的"首次登录"会双双走到规则 3，其中一个撞上 UNIQUE (type, subject)。
	// 这不是冲突，是竞争——重试一次必然命中规则 1。不重试的话，用户在登录按钮上
	// 双击就会看到"已被其他账号占用"这种既错误又吓人的提示。
	if errors.Is(err, domain.ErrConflict) {
		return s.ensureOnce(ctx, in)
	}
	return user, identity, created, err
}

func (s *UserService) ensureOnce(ctx context.Context, in EnsureIdentityInput) (*domain.User, *domain.Identity, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, nil, false, fmt.Errorf("service: 开启事务: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // 提交成功后 Rollback 是 no-op

	// 规则 1：标识已存在
	user, identity, err := findByIdentityTx(ctx, tx, in.Type, in.Subject)
	if err == nil {
		if err := tx.Commit(ctx); err != nil {
			return nil, nil, false, fmt.Errorf("service: 提交事务: %w", err)
		}
		return user, identity, false, nil
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return nil, nil, false, err
	}

	// 规则 2：unionKey 归并
	var userID uuid.UUID
	createdUser := false
	if in.UnionKey != "" {
		if err := lockUnionKeyTx(ctx, tx, in.UnionKey); err != nil {
			return nil, nil, false, err
		}
		err := tx.QueryRow(ctx,
			`SELECT user_id FROM identity WHERE union_key = $1 LIMIT 1`, in.UnionKey).Scan(&userID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, false, fmt.Errorf("service: 按 unionKey 查询: %w", err)
		}
	}

	// 规则 3：新建用户
	if userID == uuid.Nil {
		row := tx.QueryRow(ctx,
			`INSERT INTO app_user (nickname, avatar_url) VALUES ($1, $2) RETURNING `+userColumns, in.Nickname, in.AvatarURL)
		u, err := scanUser(row)
		if err != nil {
			return nil, nil, false, fmt.Errorf("service: 创建用户: %w", err)
		}
		userID = u.ID
		createdUser = true
	}

	newIdentity, err := insertIdentityTx(ctx, tx, userID, in)
	if err != nil {
		return nil, nil, false, err
	}

	finalUser, err := getUserTx(ctx, tx, userID)
	if err != nil {
		return nil, nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, false, fmt.Errorf("service: 提交事务: %w", err)
	}
	return finalUser, newIdentity, createdUser, nil
}

// AttachIdentity 给已存在的用户挂上一个新的登录标识。
// 该标识已被别的用户占用时返回 domain.ErrConflict。
func (s *UserService) AttachIdentity(ctx context.Context, userID uuid.UUID, in EnsureIdentityInput) (*domain.Identity, error) {
	// 必须和 EnsureUserWithIdentity 用同一套规整，且同样是先规整再校验。
	// 写入路径有两条，只规整其中一条等于没规整：通过这里存进去的 Alice@X.com，
	// 之后用 alice@x.com 查就找不到，照样裂成两个账号。
	in = in.normalize()
	if err := in.validate(); err != nil {
		return nil, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("service: 开启事务: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// union_key 的不变式是"同一 union_key 下的所有 identity 指向同一个 user"。
	// 单列唯一索引表达不了它——同一 union_key 本来就允许多行（一个微信用户的
	// 公众号 openid 与小程序 openid 共享 unionId）——所以只能在这里守住。
	// EnsureUserWithIdentity 天然满足该不变式（它就是按 union_key 找用户），
	// AttachIdentity 是唯一能把它打破的入口。
	if in.UnionKey != "" {
		if err := lockUnionKeyTx(ctx, tx, in.UnionKey); err != nil {
			return nil, err
		}
		var owner uuid.UUID
		err := tx.QueryRow(ctx,
			`SELECT user_id FROM identity WHERE union_key = $1 LIMIT 1`, in.UnionKey).Scan(&owner)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("service: 按 unionKey 查询归属: %w", err)
		}
		if err == nil && owner != userID {
			return nil, domain.Failf(domain.ErrConflict, domain.CodeUnionKeyConflict, "该 unionKey 已归属其他账号")
		}
	}

	id, err := insertIdentityTx(ctx, tx, userID, in)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("service: 提交事务: %w", err)
	}
	return id, nil
}

// FindByIdentity 按 (type, subject) 查用户与该标识。
//
// 读侧必须和写侧用同一套规整，否则写入时被规整成 alice@example.com 的行，
// 用原始输入 Alice@Example.com 就查不到——connector 拿到的正是用户原始输入。
func (s *UserService) FindByIdentity(ctx context.Context, identityType, subject string) (*domain.User, *domain.Identity, error) {
	return findByIdentityTx(ctx, s.pool, identityType, normalizeSubject(identityType, subject))
}

// FindByUnionKey 按 union_key 查用户。
func (s *UserService) FindByUnionKey(ctx context.Context, unionKey string) (*domain.User, error) {
	unionKey = strings.TrimSpace(unionKey)
	if unionKey == "" {
		return nil, domain.Failf(domain.ErrInvalidArgument, domain.CodeInvalidArgument, "unionKey 不能为空")
	}
	var userID uuid.UUID
	err := s.pool.QueryRow(ctx,
		`SELECT user_id FROM identity WHERE union_key = $1 LIMIT 1`, unionKey).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.Failf(domain.ErrNotFound, domain.CodeUnionKeyNotFound, "未找到该 unionKey 对应的用户")
	}
	if err != nil {
		return nil, fmt.Errorf("service: 按 unionKey 查询: %w", err)
	}
	return s.GetByID(ctx, userID)
}

// GetByID 按用户 ID 查用户。
func (s *UserService) GetByID(ctx context.Context, id uuid.UUID) (*domain.User, error) {
	return getUserTx(ctx, s.pool, id)
}

// ListIdentities 返回某个用户的全部登录标识。永不返回 nil 切片。
func (s *UserService) ListIdentities(ctx context.Context, userID uuid.UUID) ([]domain.Identity, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+identityColumns+` FROM identity WHERE user_id = $1 ORDER BY created_at`, userID)
	if err != nil {
		return nil, fmt.Errorf("service: 查询 identity 列表: %w", err)
	}
	defer rows.Close()

	out := []domain.Identity{}
	for rows.Next() {
		id, err := scanIdentity(rows)
		if err != nil {
			return nil, fmt.Errorf("service: 扫描 identity: %w", err)
		}
		out = append(out, *id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("service: 遍历 identity: %w", err)
	}
	return out, nil
}

// SetPassword 设置或重置用户密码。
func (s *UserService) SetPassword(ctx context.Context, userID uuid.UUID, plain string) error {
	if len([]rune(plain)) < minPasswordLength {
		return domain.Failf(domain.ErrInvalidArgument, domain.CodePasswordTooShort, "密码长度不能少于 %d 位", minPasswordLength)
	}
	if len(plain) > maxPasswordBytes {
		return domain.Failf(domain.ErrInvalidArgument, domain.CodePasswordTooLong,
			"密码过长（超过 %d 字节，约 %d 个汉字）", maxPasswordBytes, maxPasswordBytes/3)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(plain), bcryptCost)
	if err != nil {
		return fmt.Errorf("service: 计算密码哈希: %w", err)
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE app_user SET password_hash = $2, updated_at = now() WHERE id = $1`, userID, string(hash))
	if err != nil {
		return fmt.Errorf("service: 更新密码: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.Failf(domain.ErrNotFound, domain.CodeUserNotFound, "用户不存在")
	}
	s.profileChanged(ctx, userID)
	return nil
}

// dummyPasswordHash 是一个固定的 bcrypt 哈希，只用来消耗时间。
//
// 它存在的唯一理由是抹平时序差异：见 VerifyPassword 的说明。进程启动时算一次。
var dummyPasswordHash = func() []byte {
	h, err := bcrypt.GenerateFromPassword([]byte("fp-timing-equalizer"), bcryptCost)
	if err != nil {
		panic("service: 生成哑密码哈希失败: " + err.Error())
	}
	return h
}()

// VerifyPassword 校验用户密码。
//
// 用户不存在、或存在但没设过密码时，**仍然执行一次等价开销的 bcrypt 比对**再返回失败。
//
// 为什么必须这样：password 登录靠"三种失败返回同一个错误"来防账号枚举，但如果
// 账号不存在时直接返回、账号存在时才跑 bcrypt（cost 10，几十到上百毫秒），
// 两者的**响应时间**差一到两个数量级——攻击者根本不用看响应内容，掐表就能问出
// "这个手机号注册过没有"。返回同一个错误却在时序上泄露，比不做防枚举更糟：
// 它给出的是虚假的安全感。
func (s *UserService) VerifyPassword(ctx context.Context, userID uuid.UUID, plain string) error {
	var hash string
	err := s.pool.QueryRow(ctx, `SELECT password_hash FROM app_user WHERE id = $1`, userID).Scan(&hash)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("service: 读取密码哈希: %w", err)
	}
	if errors.Is(err, pgx.ErrNoRows) || hash == "" {
		// 用户不存在，或存在但未设密码。消耗等量时间后统一失败。
		// 比对结果必然不成立，这里刻意丢弃。
		_ = bcrypt.CompareHashAndPassword(dummyPasswordHash, []byte(plain))
		return domain.Failf(domain.ErrInvalidCredential, domain.CodeCredentialInvalid, "账号或密码不正确")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(plain)); err != nil {
		return domain.Failf(domain.ErrInvalidCredential, domain.CodeCredentialInvalid, "账号或密码不正确")
	}
	return nil
}

// SetStatus 迁移用户状态，非法迁移返回 domain.ErrInvalidArgument。
func (s *UserService) SetStatus(ctx context.Context, userID uuid.UUID, status string) (*domain.User, error) {
	current, err := s.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if current.Status == status {
		return current, nil
	}
	if !domain.CanTransitionUserStatus(current.Status, status) {
		return nil, domain.Failf(domain.ErrInvalidArgument, domain.CodeInvalidArgument,
			"不允许的状态迁移 %s → %s", current.Status, status)
	}

	// 进入注销保护期时记录提交时间；迁移到其他状态时清空，
	// 这样"保护期内登录撤销注销"之后不会残留一个误导性的时间戳。
	//
	// WHERE 带上读到的旧状态：注销清理会在行锁里把 PENDING_DELETE 置成 DELETED，
	// 与它并发的那次登录若无条件写回 ACTIVE，就把一个标识已删光的墓碑复活了。
	var row pgx.Row
	if status == domain.UserStatusPendingDelete {
		row = s.pool.QueryRow(ctx,
			`UPDATE app_user SET status = $2, delete_submitted_at = now(), updated_at = now()
			 WHERE id = $1 AND status = $3 RETURNING `+userColumns, userID, status, current.Status)
	} else {
		row = s.pool.QueryRow(ctx,
			`UPDATE app_user SET status = $2, delete_submitted_at = NULL, updated_at = now()
			 WHERE id = $1 AND status = $3 RETURNING `+userColumns, userID, status, current.Status)
	}
	u, err := scanUser(row)
	if errors.Is(err, pgx.ErrNoRows) {
		// 读与写之间状态被别人改了：已是目标状态就当成功（两次并发提交注销），否则按最新状态拒绝。
		fresh, gerr := s.GetByID(ctx, userID)
		if gerr != nil {
			return nil, gerr
		}
		if fresh.Status == status {
			return fresh, nil
		}
		return nil, domain.Failf(domain.ErrInvalidArgument, domain.CodeInvalidArgument,
			"不允许的状态迁移 %s → %s", fresh.Status, status)
	}
	if err != nil {
		return nil, fmt.Errorf("service: 更新用户状态: %w", err)
	}
	return u, nil
}

// TouchIdentityLogin 记录该登录标识的最后使用时间。
func (s *UserService) TouchIdentityLogin(ctx context.Context, identityID uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `UPDATE identity SET last_login_at = now() WHERE id = $1`, identityID)
	if err != nil {
		return fmt.Errorf("service: 更新 identity 登录时间: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.Failf(domain.ErrNotFound, domain.CodeIdentityNotFound, "identity 不存在")
	}
	return nil
}

// EnsureRegistration 确保用户在该应用下有注册关系。可重复调用。
//
// 角色不在这张表上——它落在 user_role（全局，每人一行）。设计文档 5.5 那条
// 「严禁添加 role 列」防的是授权模块交付之前的过渡态，现在授权已交付，
// 其意图（不留过渡态、直接接 casbin）由 user_role 满足。
//
// registered 为 true 表示这次登录刚刚自动建了这个用户，这个应用就是他的注册来源。只在建号
// 那一刻写一次：之后登录别的应用只插入普通行。它仅供展示与统计，不参与任何权限判断。
func (s *UserService) EnsureRegistration(ctx context.Context, userID, appID uuid.UUID, registered bool) error {
	// ON CONFLICT 不指定目标：「一个用户至多一个注册来源」的部分唯一索引也在兜底范围内，
	// 撞上它时宁可这次不写，也不能让登录失败。
	_, err := s.pool.Exec(ctx, `
		INSERT INTO user_extra (user_id, application_id, is_registration)
		VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING`, userID, appID, registered)
	if err != nil {
		return fmt.Errorf("service: 写入注册关系: %w", err)
	}
	return nil
}

// UserListQuery 是管理端的用户查询条件。
type UserListQuery struct {
	// Keyword 同时匹配昵称与任意登录标识（手机号 / 用户名 / 邮箱 / openid），前缀与子串均可。
	Keyword string
	Status  string
	// ID 非空时只查这个用户（与其他条件取交集）。
	ID     *uuid.UUID
	Limit  int
	Offset int
}

// UserListItem 是列表中的一行：用户本体加上他的全部登录标识。
type UserListItem struct {
	User       domain.User
	Identities []domain.Identity
}

// List 分页查询用户。total 是符合条件的总数，不受分页影响。
func (s *UserService) List(ctx context.Context, q UserListQuery) ([]UserListItem, int, error) {
	if q.Limit <= 0 || q.Limit > 200 {
		q.Limit = 20
	}
	if q.Offset < 0 {
		q.Offset = 0
	}

	// EXISTS 子查询而非 JOIN：一个用户有多条 identity 命中关键词时，
	// JOIN 会产生重复行，还得再套一层 DISTINCT 才能算对 total。
	const where = `
		WHERE ($1 = '' OR u.nickname ILIKE '%' || $1 || '%'
		       OR EXISTS (SELECT 1 FROM identity i
		                  WHERE i.user_id = u.id AND i.subject ILIKE '%' || $1 || '%'))
		  AND ($2 = '' OR u.status = $2)
		  AND ($3::uuid IS NULL OR u.id = $3)`

	var total int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM app_user u`+where, q.Keyword, q.Status, q.ID).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("service: 统计用户数: %w", err)
	}
	if total == 0 {
		return []UserListItem{}, 0, nil
	}

	rows, err := s.pool.Query(ctx,
		`SELECT `+userColumnsPrefixed+` FROM app_user u`+where+
			// id 是 uuidv7（时间有序），作为 tiebreak 是免费且一致的。
			// 只按 created_at 排序不安全：它默认 now()，而 now() 取的是**事务**时间戳，
			// 批量导入/播种时同一事务里的多行取值完全相同，LIMIT/OFFSET 翻页会
			// 让并列的行重复出现在两页、或者一页都不出现。
			` ORDER BY u.created_at DESC, u.id DESC LIMIT $4 OFFSET $5`,
		q.Keyword, q.Status, q.ID, q.Limit, q.Offset)
	if err != nil {
		return nil, 0, fmt.Errorf("service: 查询用户列表: %w", err)
	}
	defer rows.Close()

	items := []UserListItem{}
	ids := []uuid.UUID{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("service: 扫描用户: %w", err)
		}
		items = append(items, UserListItem{User: *u, Identities: []domain.Identity{}})
		ids = append(ids, u.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("service: 遍历用户: %w", err)
	}

	// 一次性把这一页所有用户的 identity 捞回来，避免每行一次查询。
	byUser, err := s.identitiesFor(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	for i := range items {
		if list, ok := byUser[items[i].User.ID]; ok {
			items[i].Identities = list
		}
	}
	return items, total, nil
}

// identitiesFor 批量查询多个用户的登录标识。
func (s *UserService) identitiesFor(ctx context.Context, userIDs []uuid.UUID) (map[uuid.UUID][]domain.Identity, error) {
	out := map[uuid.UUID][]domain.Identity{}
	if len(userIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+identityColumns+` FROM identity WHERE user_id = ANY($1) ORDER BY created_at`, userIDs)
	if err != nil {
		return nil, fmt.Errorf("service: 批量查询 identity: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		id, err := scanIdentity(rows)
		if err != nil {
			return nil, fmt.Errorf("service: 扫描 identity: %w", err)
		}
		out[id.UserID] = append(out[id.UserID], *id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("service: 遍历 identity: %w", err)
	}
	return out, nil
}

// querier 抽象 pgxpool.Pool 与 pgx.Tx 的公共查询能力，让辅助函数在事务内外都能用。
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// lockUnionKeyTx 串行化对同一个 unionKey 的并发绑定。
//
// 为什么需要：pgx 默认 READ COMMITTED，而"某个 unionKey 还不存在"是一个
// **不存在的行**——普通 SELECT 锁不住不存在的东西，两个并发事务会双双读到零行、
// 双双插入，于是同一个微信用户裂成两个账号。这个不变式没法用单列唯一索引表达
// （同 unionKey 本来就允许多行），只能靠显式串行化。
//
// 事务级 advisory lock 随提交/回滚自动释放，不需要手动解锁。
// hashtext 有碰撞概率，代价仅仅是两个无关的 unionKey 偶尔互相等一下，无正确性影响。
func lockUnionKeyTx(ctx context.Context, tx pgx.Tx, unionKey string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, unionKey); err != nil {
		return fmt.Errorf("service: 锁定 unionKey: %w", err)
	}
	return nil
}

func findByIdentityTx(ctx context.Context, q querier, identityType, subject string) (*domain.User, *domain.Identity, error) {
	row := q.QueryRow(ctx,
		`SELECT `+identityColumns+` FROM identity WHERE type = $1 AND subject = $2`,
		identityType, subject)
	identity, err := scanIdentity(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, domain.Failf(domain.ErrNotFound, domain.CodeIdentityNotFound, "登录标识不存在")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("service: 查询 identity: %w", err)
	}
	user, err := getUserTx(ctx, q, identity.UserID)
	if err != nil {
		return nil, nil, err
	}
	return user, identity, nil
}

func getUserTx(ctx context.Context, q querier, id uuid.UUID) (*domain.User, error) {
	row := q.QueryRow(ctx, `SELECT `+userColumns+` FROM app_user WHERE id = $1`, id)
	u, err := scanUser(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.Failf(domain.ErrNotFound, domain.CodeUserNotFound, "用户不存在")
	}
	if err != nil {
		return nil, fmt.Errorf("service: 查询用户: %w", err)
	}
	return u, nil
}

func insertIdentityTx(ctx context.Context, q querier, userID uuid.UUID, in EnsureIdentityInput) (*domain.Identity, error) {
	row := q.QueryRow(ctx, `
		INSERT INTO identity (user_id, type, subject, union_key, credential)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING `+identityColumns,
		userID, in.Type, in.Subject, in.UnionKey, in.Credential)

	id, err := scanIdentity(row)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
			return nil, domain.Failf(domain.ErrConflict, domain.CodeUnionKeyConflict,
				"登录标识 %s:%s 已被其他账号占用", in.Type, in.Subject)
		}
		return nil, fmt.Errorf("service: 创建 identity: %w", err)
	}
	return id, nil
}

func scanUser(r rowScanner) (*domain.User, error) {
	var u domain.User
	err := r.Scan(&u.ID, &u.PasswordHash, &u.Nickname, &u.AvatarURL, &u.AvatarHash, &u.Gender, &u.Status,
		&u.DeleteSubmittedAt, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func scanIdentity(r rowScanner) (*domain.Identity, error) {
	var i domain.Identity
	err := r.Scan(&i.ID, &i.UserID, &i.Type, &i.Subject, &i.UnionKey, &i.Credential,
		&i.LastLoginAt, &i.CreatedAt, &i.Nickname)
	if err != nil {
		return nil, err
	}
	return &i, nil
}
