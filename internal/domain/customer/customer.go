package customer

import (
	"time"

	"github.com/monikalnbo/relay-gateway/internal/domain/money"
)

type Status string

const (
	StatusActive  Status = "active"
	StatusFrozen  Status = "frozen"
	StatusArrears Status = "arrears" // 欠费：余额 < 0，止损禁调用
)

type Role string

const (
	RoleCustomer Role = "customer"
	RoleAdmin    Role = "admin"
)

type Customer struct {
	ID           int64
	Name         string
	Email        string
	PasswordHash string // bcrypt，永不明文
	Role         Role
	Balance      money.MicroYuan
	GroupID      int64   // 主分组 ID
	GroupIDs     []int64 // 所属全部分组 ID（customer_groups）
	Note         string
	Status       Status
	TokenVersion int             // C1: 冻结/改密/改分组递增，立即作废旧会话与缓存
	SyncDirty    bool            // A2: PG 成功而 Redis 扣减失败，暂停新准入
	AffCode      string          // 邀请码
	InviterID    *int64          // 邀请人客户 ID
	AffTotal     money.MicroYuan // 累计返利微元
	InvitedCount int             // 已邀请人数
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// CanCall 余额 >= 0、未冻结且无同步异常标记才允许发起调用；单笔调用可扣成负数。
func (c Customer) CanCall() bool {
	return c.Status != StatusFrozen && !c.Balance.Negative() && !c.SyncDirty
}

// IsAdmin 判定是否为管理员角色。
func (c Customer) IsAdmin() bool {
	return c.Role == RoleAdmin
}

// BelongsToGroup 校验客户是否归属指定分组。
func (c Customer) BelongsToGroup(groupID int64) bool {
	if c.GroupID == groupID {
		return true
	}
	for _, gid := range c.GroupIDs {
		if gid == groupID {
			return true
		}
	}
	return false
}

// StatusFromBalance 根据新余额推导客户状态（冻结态不会被充值自动解除）。
func StatusFromBalance(current Status, balance money.MicroYuan) Status {
	if current == StatusFrozen {
		return StatusFrozen
	}
	if balance.Negative() {
		return StatusArrears
	}
	return StatusActive
}
