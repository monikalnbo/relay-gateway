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
// IO 边界硬规则：只做纯结构体/事件切片映射，禁止 http.ResponseWriter/
// bufio.Reader/io.Reader 等 IO 类型进入 domain；SSE 读流在
// infrastructure/upstream，刷写在 interfaces/httpapi。
type Converter interface {
	Convert(from, to Kind, payload []byte) ([]byte, error)
}
