package channel

import "time"

// 上游渠道。BaseURL 与加密密钥只在服务端内部使用，永不返回下游。
type Protocol string

const (
	ProtocolAnthropic Protocol = "anthropic"
	ProtocolOpenAI    Protocol = "openai"
)

type Channel struct {
	ID                  int64
	Name                string
	Protocol            Protocol
	BaseURL             string // 仅服务端内部使用，永不返回下游
	Models              []string
	SupportsUsage       bool   // 正式计费渠道必须返回 usage，否则不得进正式分组
	Healthy             bool
	Priority            int    // 数值越小优先级越高
	KeyVersion          int    // C2: 当前密文使用的 Master Key 版本
	EncryptedKey        []byte // AEAD 密文（带版本头）
	ConsecutiveFailures int
	CooldownUntil       *time.Time
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// SupportsModel 检查渠道是否声明支持指定模型（空列表表示不限制）。
func (c Channel) SupportsModel(model string) bool {
	if len(c.Models) == 0 {
		return true
	}
	for _, m := range c.Models {
		if m == model {
			return true
		}
	}
	return false
}

// IsAvailable 判定渠道在给定时间点是否可用于路由（健康或熔断冷却已到期）。
func (c Channel) IsAvailable(now time.Time) bool {
	if c.Healthy {
		return true
	}
	return c.CooldownUntil != nil && !now.Before(*c.CooldownUntil)
}
