package token

import (
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"strings"
	"time"

	"github.com/monikalnbo/relay-gateway/internal/domain/money"
)

// 下游令牌：每客户每用途一个 key，支持分组绑定、独立额度上限、过期时间、模型白名单与 IP 白名单。
// 库里只存哈希+前缀，明文只在创建时显示一次。
type Token struct {
	ID                int64
	CustomerID        int64
	Name              string
	Prefix            string // 前缀索引定位
	Hash              string // SHA-256 hex，绝不存明文
	Enabled           bool
	GroupIDs          []int64
	ConcurrencyMax    int             // 0 = 继承分组默认
	ArrearsLimitMicro int64           // -1 = 继承分组默认
	QuotaLimitMicro   int64           // -1 = 不限制独立额度；>= 0 为单令牌消耗上限
	UsedMicro         money.MicroYuan // 单令牌累计消耗微元
	ExpiredAt         *time.Time      // nil = 永不过期
	Models            []string        // 空 = 继承分组模型；非空 = 仅允许指定模型
	AllowIPs          []string        // 空 = 不限制来源 IP；非空 = CIDR 或精确 IP 白名单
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

// IsExpired 检查令牌是否已过期。
func (t Token) IsExpired(now time.Time) bool {
	return t.ExpiredAt != nil && !now.Before(*t.ExpiredAt)
}

// RemainingQuota 返回令牌剩余可用微元额度（< 0 表示无独立上限）。
func (t Token) RemainingQuota() int64 {
	if t.QuotaLimitMicro < 0 {
		return -1
	}
	rem := t.QuotaLimitMicro - t.UsedMicro.Int64()
	if rem < 0 {
		return 0
	}
	return rem
}

// AllowsModel 检查令牌是否允许调用指定模型（白名单为空表示放行全部所属分组模型）。
func (t Token) AllowsModel(model string) bool {
	if len(t.Models) == 0 {
		return true
	}
	for _, m := range t.Models {
		if m == model || m == "*" {
			return true
		}
	}
	return false
}

// AllowsIP 检查客户端 IP 是否命中令牌 IP/CIDR 白名单（白名单为空表示不限制）。
func (t Token) AllowsIP(rawIP string) bool {
	if len(t.AllowIPs) == 0 {
		return true
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(rawIP))
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, rule := range t.AllowIPs {
		rule = strings.TrimSpace(rule)
		if rule == "" {
			continue
		}
		if strings.Contains(rule, "/") {
			if pfx, err := netip.ParsePrefix(rule); err == nil && pfx.Contains(addr) {
				return true
			}
			continue
		}
		if allowed, err := netip.ParseAddr(rule); err == nil && allowed.Unmap() == addr {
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
