package channel

import "time"

// 上游渠道。BaseURL 与加密密钥只在服务端内部使用，永不返回下游。
type Protocol string

const (
	ProtocolAnthropic Protocol = "anthropic"
	ProtocolOpenAI    Protocol = "openai"
	ProtocolGemini    Protocol = "gemini"
)

type Channel struct {
	ID                  int64
	Name                string
	Protocol            Protocol
	BaseURL             string // 仅服务端内部使用，永不返回下游
	Models              []string
	Weight              int               // 同优先级加权负载均衡权重（默认 10）
	ModelMapping        map[string]string // 下游模型名 -> 上游实际模型名
	SupportsUsage       bool              // 正式计费渠道必须返回 usage，否则不得进正式分组
	Healthy             bool
	Priority            int    // 数值越小优先级越高
	KeyVersion          int    // C2: 当前密文使用的 Master Key 版本
	EncryptedKey        []byte // AEAD 密文（带版本头）
	ConsecutiveFailures int
	CooldownUntil       *time.Time
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// EffectiveWeight 返回正整数调度权重（默认 10）。
func (c Channel) EffectiveWeight() int {
	if c.Weight <= 0 {
		return 10
	}
	return c.Weight
}

// ResolveModel 将客户请求的模型名通过渠道映射转换；未配置映射则原样返回。
func (c Channel) ResolveModel(requested string) string {
	if len(c.ModelMapping) > 0 {
		if mapped, ok := c.ModelMapping[requested]; ok && mapped != "" {
			return mapped
		}
	}
	return requested
}

// SupportsModel 检查渠道是否声明支持指定模型（空列表且无映射表示不限制）。
func (c Channel) SupportsModel(model string) bool {
	if len(c.Models) == 0 && len(c.ModelMapping) == 0 {
		return true
	}
	if _, ok := c.ModelMapping[model]; ok {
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
