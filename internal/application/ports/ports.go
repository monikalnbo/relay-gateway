package ports

import (
	"context"
	"time"

	"github.com/monikalnbo/relay-gateway/internal/domain/billing"
	"github.com/monikalnbo/relay-gateway/internal/domain/channel"
	"github.com/monikalnbo/relay-gateway/internal/domain/customer"
	"github.com/monikalnbo/relay-gateway/internal/domain/group"
	"github.com/monikalnbo/relay-gateway/internal/domain/money"
	"github.com/monikalnbo/relay-gateway/internal/domain/protocol"
	"github.com/monikalnbo/relay-gateway/internal/domain/requestid"
	"github.com/monikalnbo/relay-gateway/internal/domain/token"
)

// LedgerItem 资金流水视图。
type LedgerItem struct {
	ID           int64           `json:"ledger_id"`
	RequestID    string          `json:"request_id,omitempty"`
	CustomerID   int64           `json:"customer_id"`
	Kind         string          `json:"kind"` // gift|recharge|consumption|refund
	Amount       money.MicroYuan `json:"amount_micro"`
	BalanceAfter money.MicroYuan `json:"balance_after_micro"`
	IsEstimated  bool            `json:"is_estimated"`
	Note         string          `json:"note"`
	OperatorID   int64           `json:"operator_id,omitempty"`
	CreatedAt    time.Time       `json:"created_at"`
}

// CallRecord 调用元数据（只存元数据，绝不存提示词/回复原文）。
type CallRecord struct {
	RequestID      string          `json:"request_id"`
	CustomerID     int64           `json:"customer_id"`
	TokenID        int64           `json:"token_id"`
	Protocol       protocol.Kind   `json:"protocol"`
	Model          string          `json:"model"`
	GroupID        int64           `json:"group_id"`
	ChannelID      int64           `json:"channel_id"`
	EstimatedMicro money.MicroYuan `json:"estimated_micro"`
	ActualMicro    money.MicroYuan `json:"actual_micro"`
	InputTokens    int64           `json:"input_tokens"`
	OutputTokens   int64           `json:"output_tokens"`
	IsEstimated    bool            `json:"is_estimated"`
	ClientIP       string          `json:"client_ip,omitempty"`
	Status         string          `json:"status"` // ok|failed|disconnected|insufficient_balance|busy|invalid_request
	ErrorCode      string          `json:"error_code,omitempty"`
	FirstByteMS    int             `json:"first_byte_ms,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	FinishedAt     *time.Time      `json:"finished_at,omitempty"`
}

// BillFilter 管理员与客户账单查询过滤条件。
type BillFilter struct {
	CustomerID int64
	GroupID    int64
	ChannelID  int64
	TokenID    int64
	Model      string
	Protocol   string
	Status     string
	RequestID  string
	From       *time.Time
	To         *time.Time
	Limit      int
	Offset     int
}

// PendingSettlement A3 待结算队列持久化记录（PG 失败时落盘 fsync）。
type PendingSettlement struct {
	RequestID     requestid.ID    `json:"request_id"`
	CustomerID    int64           `json:"customer_id"`
	TokenID       int64           `json:"token_id"`
	CostMicro     money.MicroYuan `json:"cost_micro"`
	IsEstimated   bool            `json:"is_estimated"`
	Note          string          `json:"note,omitempty"`
	Record        *CallRecord     `json:"record,omitempty"`
	EnqueuedAt    time.Time       `json:"enqueued_at"`
	Attempts      int             `json:"attempts"`
	NeedRedisOnly bool            `json:"need_redis_only,omitempty"`
}

// ResponseRoute B1 Responses previous_response_id 归属路由。
type ResponseRoute struct {
	ResponseID string
	CustomerID int64
	GroupID    int64
	ChannelID  int64
	CreatedAt  time.Time
}

// AuditEntry 审计日志记录。
type AuditEntry struct {
	ID         int64     `json:"audit_id"`
	ActorID    int64     `json:"actor_id,omitempty"`
	ActorRole  string    `json:"actor_role"`
	Action     string    `json:"action"`
	TargetType string    `json:"target_type"`
	TargetID   string    `json:"target_id"`
	DetailJSON string    `json:"detail_json"`
	ClientIP   string    `json:"client_ip,omitempty"`
	RequestID  string    `json:"request_id,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// ---------------------------------------------------------------------------
// 细粒度统计与统筹管理数据结构
// ---------------------------------------------------------------------------

type StatsFilter struct {
	From       time.Time
	To         time.Time
	CustomerID int64
	GroupID    int64
	ChannelID  int64
	TokenID    int64
	Model      string
	Protocol   string
}

type StatsSummary struct {
	TotalCalls               int64           `json:"total_calls"`
	OKCalls                  int64           `json:"ok_calls"`
	FailedCalls              int64           `json:"failed_calls"`
	DisconnectedCalls        int64           `json:"disconnected_calls"`
	InsufficientBalanceCalls int64           `json:"insufficient_balance_calls"`
	BusyCalls                int64           `json:"busy_calls"`
	InvalidRequestCalls      int64           `json:"invalid_request_calls"`
	EstimatedCalls           int64           `json:"estimated_calls"`
	TotalInputTokens         int64           `json:"total_input_tokens"`
	TotalOutputTokens        int64           `json:"total_output_tokens"`
	TotalActualMicro         money.MicroYuan `json:"total_actual_micro"`
	TotalActualYuan          string          `json:"total_actual_yuan"`
	TotalEstimatedMicro      money.MicroYuan `json:"total_estimated_micro"`
	TotalRechargeMicro       money.MicroYuan `json:"total_recharge_micro"`
	TotalRechargeYuan        string          `json:"total_recharge_yuan"`
	AvgFirstByteMS           int             `json:"avg_first_byte_ms"`
	P95FirstByteMS           int             `json:"p95_first_byte_ms"`
}

type DailyStat struct {
	Day          string          `json:"day"`
	TotalCalls   int64           `json:"total_calls"`
	OKCalls      int64           `json:"ok_calls"`
	ErrorCalls   int64           `json:"error_calls"`
	InputTokens  int64           `json:"input_tokens"`
	OutputTokens int64           `json:"output_tokens"`
	ActualMicro  money.MicroYuan `json:"actual_micro"`
	ActualYuan   string          `json:"actual_yuan"`
}

type GroupStat struct {
	GroupID        int64           `json:"group_id"`
	GroupName      string          `json:"group_name"`
	MemberCount    int64           `json:"member_count"`
	TotalCalls     int64           `json:"total_calls"`
	OKCalls        int64           `json:"ok_calls"`
	Disconnected   int64           `json:"disconnected_calls"`
	InputTokens    int64           `json:"input_tokens"`
	OutputTokens   int64           `json:"output_tokens"`
	ActualMicro    money.MicroYuan `json:"actual_micro"`
	ActualYuan     string          `json:"actual_yuan"`
	AvgFirstByteMS int             `json:"avg_first_byte_ms"`
}

type CustomerStat struct {
	CustomerID   int64           `json:"customer_id"`
	CustomerName string          `json:"customer_name"`
	Status       string          `json:"status"`
	BalanceMicro money.MicroYuan `json:"balance_micro"`
	BalanceYuan  string          `json:"balance_yuan"`
	GroupIDs     []int64         `json:"group_ids"`
	TokenCount   int64           `json:"token_count"`
	TotalCalls   int64           `json:"total_calls"`
	OKCalls      int64           `json:"ok_calls"`
	ErrorCalls   int64           `json:"error_calls"`
	Disconnected int64           `json:"disconnected_calls"`
	InputTokens  int64           `json:"input_tokens"`
	OutputTokens int64           `json:"output_tokens"`
	ActualMicro  money.MicroYuan `json:"actual_micro"`
	ActualYuan   string          `json:"actual_yuan"`
	LastCallAt   *time.Time      `json:"last_call_at,omitempty"`
}

type TokenStat struct {
	TokenID      int64           `json:"token_id"`
	CustomerID   int64           `json:"customer_id"`
	CustomerName string          `json:"customer_name,omitempty"`
	TokenName    string          `json:"token_name"`
	Prefix       string          `json:"prefix"`
	Revoked      bool            `json:"revoked"`
	TotalCalls   int64           `json:"total_calls"`
	OKCalls      int64           `json:"ok_calls"`
	ErrorCalls   int64           `json:"error_calls"`
	InputTokens  int64           `json:"input_tokens"`
	OutputTokens int64           `json:"output_tokens"`
	ActualMicro  money.MicroYuan `json:"actual_micro"`
	ActualYuan   string          `json:"actual_yuan"`
	LastUsedAt   *time.Time      `json:"last_used_at,omitempty"`
}

type ModelStat struct {
	Model          string          `json:"model"`
	TotalCalls     int64           `json:"total_calls"`
	OKCalls        int64           `json:"ok_calls"`
	ErrorCalls     int64           `json:"error_calls"`
	InputTokens    int64           `json:"input_tokens"`
	OutputTokens   int64           `json:"output_tokens"`
	ActualMicro    money.MicroYuan `json:"actual_micro"`
	ActualYuan     string          `json:"actual_yuan"`
	AvgFirstByteMS int             `json:"avg_first_byte_ms"`
}

type ChannelStat struct {
	ChannelID      int64           `json:"channel_id"`
	ChannelName    string          `json:"channel_name"`
	Protocol       string          `json:"protocol"`
	Healthy        bool            `json:"healthy"`
	TotalCalls     int64           `json:"total_calls"`
	OKCalls        int64           `json:"ok_calls"`
	ErrorCalls     int64           `json:"error_calls"`
	InputTokens    int64           `json:"input_tokens"`
	OutputTokens   int64           `json:"output_tokens"`
	ActualMicro    money.MicroYuan `json:"actual_micro"`
	ActualYuan     string          `json:"actual_yuan"`
	AvgFirstByteMS int             `json:"avg_first_byte_ms"`
}

type ProtocolStat struct {
	Protocol     string          `json:"protocol"`
	TotalCalls   int64           `json:"total_calls"`
	OKCalls      int64           `json:"ok_calls"`
	InputTokens  int64           `json:"input_tokens"`
	OutputTokens int64           `json:"output_tokens"`
	ActualMicro  money.MicroYuan `json:"actual_micro"`
	ActualYuan   string          `json:"actual_yuan"`
}

type StatsOverview struct {
	Summary    StatsSummary   `json:"summary"`
	Daily      []DailyStat    `json:"daily"`
	ByGroup    []GroupStat    `json:"by_group"`
	ByCustomer []CustomerStat `json:"by_customer"`
	ByToken    []TokenStat    `json:"by_token"`
	ByModel    []ModelStat    `json:"by_model"`
	ByChannel  []ChannelStat  `json:"by_channel"`
	ByProtocol []ProtocolStat `json:"by_protocol"`
}

// LedgerRepository PostgreSQL 账本与调用元数据仓储（参数化 SQL，短事务，固定加锁顺序）。
type LedgerRepository interface {
	AppendConsumption(ctx context.Context, id requestid.ID, customerID int64, cost money.MicroYuan, isEstimated bool, note string) (balanceAfter money.MicroYuan, err error)
	AppendConsumptionForToken(ctx context.Context, id requestid.ID, customerID, tokenID int64, cost money.MicroYuan, isEstimated bool, note string) (balanceAfter money.MicroYuan, err error)
	AppendCredit(ctx context.Context, customerID int64, amount money.MicroYuan, kind, note string, operatorID int64) (balanceAfter money.MicroYuan, err error)
	ListLedger(ctx context.Context, customerID int64, limit, offset int) ([]LedgerItem, error)
	InsertCallRecord(ctx context.Context, rec CallRecord) error
	ListBills(ctx context.Context, customerID int64, status string, limit, offset int) ([]CallRecord, error)
	SearchBills(ctx context.Context, filter BillFilter) ([]CallRecord, error)
	GetBillByRequestID(ctx context.Context, customerID int64, reqID string) (CallRecord, error)
	EnsureMonthlyPartitions(ctx context.Context, months []time.Time) error
	DefaultPartitionCount(ctx context.Context) (int64, error)
}

// SystemOptions 全站动态运行参数（管理员后台热更新）。
type SystemOptions struct {
	SiteName              string `json:"site_name"`
	SiteNotice            string `json:"site_notice"`
	RegisterEnabled       bool   `json:"register_enabled"`
	RegisterRequireEmail  bool   `json:"register_require_email"`
	RegisterRequireInvite bool   `json:"register_require_invite"`
	RegisterDefaultGroup  int64  `json:"register_default_group_id"`
	RegisterGiftMicro     int64  `json:"register_gift_micro"`
	RegisterIPLimitPerHr  int    `json:"register_ip_limit_per_hour"`
	RegisterGiftMaxPerIP  int    `json:"register_gift_max_per_ip_day"`
	AffEnabled            bool   `json:"aff_enabled"`
	AffCommissionPermille int64  `json:"aff_commission_permille"`
}

func DefaultSystemOptions() SystemOptions {
	return SystemOptions{
		SiteName:              "Relay Gateway",
		SiteNotice:            "",
		RegisterEnabled:       true,
		RegisterRequireEmail:  true,
		RegisterRequireInvite: false,
		RegisterDefaultGroup:  0,
		RegisterGiftMicro:     100_000,
		RegisterIPLimitPerHr:  5,
		RegisterGiftMaxPerIP:  2,
		AffEnabled:            true,
		AffCommissionPermille: 100,
	}
}

// OptionsRepository 系统热配置仓储。
type OptionsRepository interface {
	GetOptions(ctx context.Context) (SystemOptions, error)
	SetOptions(ctx context.Context, opts SystemOptions) error
}

// RedemptionCode 卡密兑换码。
type RedemptionCode struct {
	ID          int64           `json:"code_id"`
	Name        string          `json:"name"`
	Code        string          `json:"code"`
	AmountMicro money.MicroYuan `json:"amount_micro"`
	AmountYuan  string          `json:"amount_yuan"`
	Status      string          `json:"status"` // unused|used|disabled
	CreatedBy   int64           `json:"created_by"`
	UsedBy      *int64          `json:"used_by,omitempty"`
	UsedAt      *time.Time      `json:"used_at,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
}

// RedemptionRepository 卡密兑换码仓储。
type RedemptionRepository interface {
	CreateBatch(ctx context.Context, items []RedemptionCode) ([]RedemptionCode, error)
	List(ctx context.Context, status string, limit, offset int) ([]RedemptionCode, error)
	Disable(ctx context.Context, id int64) error
	Redeem(ctx context.Context, code string, customerID int64, affEnabled bool, affPermille int64) (amount money.MicroYuan, balanceAfter money.MicroYuan, inviterID int64, affReward money.MicroYuan, err error)
}

// StatsRepository 细粒度多维统计查询仓储（纯聚合查询，仅管理员可看全局，客户只看自己的 customer_id）。
type StatsRepository interface {
	GetOverview(ctx context.Context, filter StatsFilter, includeAdminDimensions bool) (StatsOverview, error)
}

// CustomerRepository 客户与客户-分组归属仓储。
type CustomerRepository interface {
	GetByID(ctx context.Context, id int64) (customer.Customer, error)
	GetByName(ctx context.Context, name string) (customer.Customer, error)
	GetByLogin(ctx context.Context, identifier string) (customer.Customer, error)
	GetByAffCode(ctx context.Context, code string) (customer.Customer, error)
	Create(ctx context.Context, c customer.Customer, initialGift money.MicroYuan) (customer.Customer, error)
	List(ctx context.Context) ([]customer.Customer, error)
	ListInvited(ctx context.Context, inviterID int64, limit int) ([]customer.Customer, error)
	UpdateStatus(ctx context.Context, id int64, status customer.Status, bumpVersion bool) error
	UpdatePasswordHash(ctx context.Context, id int64, passwordHash string) error
	UpdateNote(ctx context.Context, id int64, note string) error
	UpdateProfile(ctx context.Context, id int64, note, email string) error
	UpdateGroup(ctx context.Context, id int64, groupID int64) error
	SetCustomerGroups(ctx context.Context, customerID int64, groupIDs []int64, primaryGroupID int64, assignedBy int64) error
	ListCustomerIDsByGroup(ctx context.Context, groupID int64) ([]int64, error)
	SetGroupMembers(ctx context.Context, groupID int64, customerIDs []int64, assignedBy int64) (affectedCustomerIDs []int64, err error)
	SetSyncDirty(ctx context.Context, id int64, dirty bool) error
	GrantAffReward(ctx context.Context, inviterID int64, amount money.MicroYuan, note string, fromCustomerID int64) (balanceAfter money.MicroYuan, err error)
	CountRegisterGiftsByIPSince(ctx context.Context, ip string, since time.Time) (int, error)
}

// TokenRepository 下游令牌仓储。
type TokenRepository interface {
	GetByPrefix(ctx context.Context, prefix string) (token.Token, error)
	GetByID(ctx context.Context, id int64) (token.Token, error)
	ListByCustomer(ctx context.Context, customerID int64) ([]token.Token, error)
	Create(ctx context.Context, t token.Token) (token.Token, error)
	Update(ctx context.Context, t token.Token) error
	Revoke(ctx context.Context, id int64) (prefix string, customerID int64, err error)
	TouchLastUsed(ctx context.Context, id int64, at time.Time) error
}

// GroupRepository 分组仓储。
type GroupRepository interface {
	GetByID(ctx context.Context, id int64) (group.Group, error)
	List(ctx context.Context) ([]group.Group, error)
	ListByIDs(ctx context.Context, ids []int64) ([]group.Group, error)
	Create(ctx context.Context, g group.Group) (group.Group, error)
	Update(ctx context.Context, g group.Group) error
	ReplaceModels(ctx context.Context, groupID int64, models []group.ModelRate) error
	ReplaceChannels(ctx context.Context, groupID int64, channelIDs []int64) error
}

// ChannelSecretRow C2 Master Key 轮换专用密文行。
type ChannelSecretRow struct {
	ChannelID    int64
	KeyVersion   int
	EncryptedKey []byte
}

// ChannelRepository 上游渠道仓储。
type ChannelRepository interface {
	GetByID(ctx context.Context, id int64) (channel.Channel, error)
	List(ctx context.Context) ([]channel.Channel, error)
	ListByIDs(ctx context.Context, ids []int64) ([]channel.Channel, error)
	Create(ctx context.Context, ch channel.Channel) (channel.Channel, error)
	Update(ctx context.Context, ch channel.Channel) error
	UpdateEncryptedKey(ctx context.Context, id int64, keyVersion int, encryptedKey []byte) error
	UpdateHealth(ctx context.Context, id int64, healthy bool, consecutiveFailures int, cooldownUntil *time.Time) error
	ListGroupsForChannel(ctx context.Context, channelID int64) ([]int64, error)
	ListAllEncryptedKeys(ctx context.Context) ([]ChannelSecretRow, error)
	BatchUpdateEncryptedKeys(ctx context.Context, rows []ChannelSecretRow) error
}

// ResponseRouteRepository B1 Responses previous_response_id 归属映射仓储。
type ResponseRouteRepository interface {
	Save(ctx context.Context, route ResponseRoute) error
	Lookup(ctx context.Context, responseID string) (ResponseRoute, error)
}

// AuditRepository 管理与安全审计仓储。
type AuditRepository interface {
	Append(ctx context.Context, e AuditEntry) error
	List(ctx context.Context, limit, offset int) ([]AuditEntry, error)
}

// TokenCacheEntry C1 Redis 令牌缓存结构（绝不包含明文密钥；含客户所属分组防越权与单令牌限额/白名单）。
type TokenCacheEntry struct {
	TokenID           int64           `json:"token_id"`
	CustomerID        int64           `json:"customer_id"`
	Hash              string          `json:"hash"`
	Enabled           bool            `json:"enabled"`
	GroupIDs          []int64         `json:"group_ids"`
	CustomerGroupIDs  []int64         `json:"customer_group_ids"`
	ConcurrencyMax    int             `json:"concurrency_max"`
	ArrearsLimitMicro int64           `json:"arrears_limit_micro"`
	QuotaLimitMicro   int64           `json:"quota_limit_micro"`
	UsedMicro         money.MicroYuan `json:"used_micro"`
	ExpiredAt         *time.Time      `json:"expired_at,omitempty"`
	Models            []string        `json:"models,omitempty"`
	AllowIPs          []string        `json:"allow_ips,omitempty"`
	Revoked           bool            `json:"revoked"`
	CustomerStatus    string          `json:"customer_status"`
	CustomerVersion   int             `json:"customer_version"`
}

// AdmissionResult Redis Lua 原子准入结果。
type AdmissionResult int

const (
	AdmitOK                AdmissionResult = 1
	AdmitInsufficientFunds AdmissionResult = 0
	AdmitConcurrencyFull   AdmissionResult = -1
	AdmitArrearsProjected  AdmissionResult = -2
	AdmitPaused            AdmissionResult = -3
	AdmitBalanceMissing    AdmissionResult = -4
	AdmitDuplicate         AdmissionResult = -5
)

// Admission Redis 实时准入、扣减、缓存失效接口（纯整数微元，Lua 原子执行）。
type Admission interface {
	TryAdmit(ctx context.Context, reqID requestid.ID, customerID, tokenID int64, estimated money.MicroYuan, concurrencyMax int, arrearsLimitMicro int64) (AdmissionResult, error)
	TryAdmitWithToken(ctx context.Context, reqID requestid.ID, customerID, tokenID int64, estimated money.MicroYuan, concurrencyMax int, arrearsLimitMicro, tokenRemainMicro int64) (AdmissionResult, error)
	Release(ctx context.Context, reqID requestid.ID, customerID, tokenID int64) error
	Deduct(ctx context.Context, reqID requestid.ID, customerID, tokenID int64, cost money.MicroYuan) (applied bool, after money.MicroYuan, err error)
	Credit(ctx context.Context, customerID int64, amount money.MicroYuan) (after money.MicroYuan, err error)
	SetBalance(ctx context.Context, customerID int64, balance money.MicroYuan) error
	Balance(ctx context.Context, customerID int64) (money.MicroYuan, error)
	ReservedTotal(ctx context.Context, customerID int64) (money.MicroYuan, error)
	ClearStaleLeases(ctx context.Context, customerID int64) error
	SetSyncDirty(ctx context.Context, customerID int64, dirty bool) error
	IsSyncDirty(ctx context.Context, customerID int64) (bool, error)
	SetGlobalPaused(ctx context.Context, paused bool) error
	IsGlobalPaused(ctx context.Context) (bool, error)
	GetTokenCache(ctx context.Context, prefix string) (TokenCacheEntry, bool, error)
	SetTokenCache(ctx context.Context, prefix string, entry TokenCacheEntry, ttl time.Duration) error
	InvalidateToken(ctx context.Context, prefix string) error
	SetCustomerVersion(ctx context.Context, customerID int64, version int) error
	GetCustomerVersion(ctx context.Context, customerID int64) (int, bool, error)
	Ping(ctx context.Context) error
}

// PendingQueue A3 持久化待结算队列（Docker 命名卷 + fsync）。
type PendingQueue interface {
	Enqueue(item PendingSettlement) error
	Peek() ([]PendingSettlement, error)
	ReplaceAll(remaining []PendingSettlement) error
	Count() int
	Close() error
}

// UpstreamRequest 上游调用请求参数。
type UpstreamRequest struct {
	Channel        channel.Channel
	TargetProtocol protocol.Kind
	TargetModel    string
	Payload        []byte
	Stream         bool
	RequestID      requestid.ID
}

// UpstreamEvent 上游流式回调事件片。
type UpstreamEvent struct {
	EventName string
	Data      []byte
	Raw       []byte
}

// UpstreamResult 上游调用结果。
type UpstreamResult struct {
	StatusCode   int
	Body         []byte
	Usage        billing.Usage
	HasUsage     bool
	FirstByteHit bool
	OutputBytes  int64
	ResponseID   string
	FirstByteMS  int
	Disconnected bool
}

// Upstream 上游调用。密钥在 infrastructure 内解密并清零，永不经 application 明文传递。
type Upstream interface {
	Call(ctx context.Context, req UpstreamRequest, onEvent func(ev UpstreamEvent, class protocol.EventClass) error) (UpstreamResult, error)
	ValidateBaseURL(ctx context.Context, rawURL string) error
	Probe(ctx context.Context, ch channel.Channel) error
}

// KeyCipher C2 版本化 AEAD 密钥加解密接口（支持轮换期新旧双解）。
type KeyCipher interface {
	ActiveVersion() int
	VerifyWritable() error
	Encrypt(plaintext []byte) (version int, ciphertext []byte, err error)
	Decrypt(version int, ciphertext []byte) ([]byte, error)
	BeginRotation() (newVersion int, err error)
	CommitRotation(newVersion int) error
}

// PasswordHasher 密码哈希接口（bcrypt）。
type PasswordHasher interface {
	Hash(password string) (string, error)
	Compare(hash, password string) error
}

// SessionClaims 控制台会话声明。
type SessionClaims struct {
	CustomerID   int64         `json:"cid"`
	Role         customer.Role `json:"role"`
	TokenVersion int           `json:"ver"`
	ExpiresAt    int64         `json:"exp"`
}

// SessionSigner 控制台签名会话接口（由 infrastructure/crypto 实现）。
type SessionSigner interface {
	Sign(claims SessionClaims) (string, error)
	Verify(token string) (SessionClaims, error)
}

// IDGenerator 生成 request_id（密码学随机）。
type IDGenerator interface {
	NewID() (requestid.ID, error)
}

// Logger 统一结构化日志接口。
type Logger interface {
	Info(module, reqID, msg string, fields map[string]any)
	Warn(module, reqID, msg string, fields map[string]any)
	Error(module, reqID, msg string, fields map[string]any)
}

