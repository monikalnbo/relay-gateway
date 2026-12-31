package channel

// 上游渠道。BaseURL 与加密密钥只在服务端内部使用，永不返回下游。
type Protocol string

const (
	ProtocolAnthropic Protocol = "anthropic"
	ProtocolOpenAI    Protocol = "openai"
)

type Channel struct {
	ID             int64
	Protocol       Protocol
	Models         []string
	SupportsUsage  bool // 正式计费渠道必须返回 usage，否则不得进正式分组
	Healthy        bool
	EncryptedKeyID string // 指向加密存储的密钥引用，非明文
}
