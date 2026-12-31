package protocol

// 协议边界：Chat Completions <-> Anthropic Messages 双向转换；
// Responses v1 只同协议透传。无法可靠转换的字段明确报错，不静默丢弃。
type Kind string

const (
	KindAnthropicMessages Kind = "anthropic_messages"
	KindOpenAIChat        Kind = "openai_chat"
	KindOpenAIResponses   Kind = "openai_responses"
)

// Converter 跨协议转换接口，纯逻辑无 IO。
type Converter interface {
	Convert(from, to Kind, payload []byte) ([]byte, error)
}
