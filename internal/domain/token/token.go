package token

import (
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// 下游令牌：每客户每用途一个 key，勾选分组。库里只存哈希+前缀，明文只在创建时显示一次。
type Token struct {
	ID                int64
	CustomerID        int64
	Name              string
	Prefix            string // 前缀索引定位
	Hash              string // SHA-256 hex，绝不存明文
	GroupIDs          []int64
	ConcurrencyMax    int   // 0 = 继承分组默认
	ArrearsLimitMicro int64 // -1 = 继承分组默认
	Revoked           bool
	RevokedAt         *time.Time
	LastUsedAt        *time.Time
	CreatedAt         time.Time
}

// HashSecret 对明文令牌做 SHA-256 摘要用于库内存储和比对。
func HashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// AllowsGroup 校验令牌是否被授权访问目标分组。
func (t Token) AllowsGroup(groupID int64) bool {
	for _, id := range t.GroupIDs {
		if id == groupID {
			return true
		}
	}
	return false
}

// EffectiveConcurrency 返回生效并发上限（令牌未覆盖时继承分组）。
func (t Token) EffectiveConcurrency(groupDefault int) int {
	if t.ConcurrencyMax > 0 {
		return t.ConcurrencyMax
	}
	return groupDefault
}

// EffectiveArrearsLimit 返回生效欠费上限（令牌未覆盖时继承分组）。
func (t Token) EffectiveArrearsLimit(groupDefault int64) int64 {
	if t.ArrearsLimitMicro >= 0 {
		return t.ArrearsLimitMicro
	}
	return groupDefault
}
