package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/monikalnbo/relay-gateway/internal/domain/billing"
	"github.com/monikalnbo/relay-gateway/internal/shared"
)

// 协议边界：Chat Completions <-> Anthropic Messages 双向转换；
// Responses v1 只同协议透传。无法可靠转换的字段明确报错，不静默丢弃。
type Kind string

const (
	KindAnthropicMessages Kind = "anthropic_messages"
	KindOpenAIChat        Kind = "openai_chat"
	KindOpenAIResponses   Kind = "openai_responses"
	KindOpenAIEmbeddings  Kind = "openai_embeddings"
	KindGeminiGenerate    Kind = "gemini_generate"
)

// Valid 检查是否为受支持的协议入口。
func (k Kind) Valid() bool {
	return k == KindAnthropicMessages ||
		k == KindOpenAIChat ||
		k == KindOpenAIResponses ||
		k == KindOpenAIEmbeddings ||
		k == KindGeminiGenerate
}

// UpstreamProtocol 返回对应上游渠道协议名（anthropic|openai|gemini）。
func (k Kind) UpstreamProtocol() string {
	switch k {
	case KindAnthropicMessages:
		return "anthropic"
	case KindGeminiGenerate:
		return "gemini"
	default:
		return "openai"
	}
}

// EventClass B2 流式事件分类（纯逻辑，零 IO）。
type EventClass int

const (
	EventControl      EventClass = iota // keep-alive / ping / message_start / 空 chunk：不算首字节
	EventContentDelta                   // 文本/推理增量：算首字节
	EventToolDelta                      // 工具调用名或参数增量：算首字节
	EventMediaDelta                     // 图片/音频内容增量：算首字节
	EventUsage                          // 仅含 usage 汇总：不算首字节但记录计费
	EventDone                           // [DONE] / message_stop：结束标志
	EventError                          // 上游流内错误事件
)

// CountsAsFirstByte B2 硬规则：只有有效内容/工具/媒体增量才算首字节。
func (c EventClass) CountsAsFirstByte() bool {
	return c == EventContentDelta || c == EventToolDelta || c == EventMediaDelta
}

// RequestMeta 从下游请求 JSON 提取的路由与预估元数据。
type RequestMeta struct {
	Model              string
	MaxTokens          int64
	Stream             bool
	PreviousResponseID string
	InputBytes         int64
	ImageCount         int64
}

// Converter 跨协议转换接口，纯逻辑无 IO。
type Converter interface {
	Convert(from, to Kind, payload []byte) ([]byte, error)
	ConvertResponse(from, to Kind, payload []byte) ([]byte, error)
}

// DefaultConverter 标准协议转换器。
type DefaultConverter struct{}

func NewConverter() Converter { return DefaultConverter{} }

// ExtractMetadata 提取模型、max_tokens、stream、previous_response_id 及输入规模（供 A1 预估）。
func ExtractMetadata(kind Kind, payload []byte) (RequestMeta, error) {
	return ExtractMetadataFromRequest(kind, "", payload)
}

// ExtractMetadataFromRequest 支持由 URL 传入模型名的协议（如 Gemini /v1beta/models/{model}:generateContent）。
func ExtractMetadataFromRequest(kind Kind, modelHint string, payload []byte) (RequestMeta, error) {
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return RequestMeta{}, shared.NewSafeError(shared.ErrInvalidRequest, "请求体不是合法 JSON")
	}
	meta := RequestMeta{
		InputBytes: int64(len(payload)),
	}
	if m, ok := raw["model"].(string); ok {
		meta.Model = strings.TrimSpace(m)
	}
	if meta.Model == "" && modelHint != "" {
		meta.Model = strings.TrimSpace(modelHint)
	}
	if meta.Model == "" {
		return RequestMeta{}, shared.NewParamError("model", "缺少必填字段 model")
	}
	if s, ok := raw["stream"].(bool); ok {
		meta.Stream = s
	}
	switch kind {
	case KindAnthropicMessages:
		meta.MaxTokens = extractInt64(raw["max_tokens"])
	case KindOpenAIChat:
		if v := extractInt64(raw["max_completion_tokens"]); v > 0 {
			meta.MaxTokens = v
		} else {
			meta.MaxTokens = extractInt64(raw["max_tokens"])
		}
	case KindOpenAIResponses:
		meta.MaxTokens = extractInt64(raw["max_output_tokens"])
		if p, ok := raw["previous_response_id"].(string); ok {
			meta.PreviousResponseID = strings.TrimSpace(p)
		}
	case KindOpenAIEmbeddings:
		meta.MaxTokens = 1 // Embeddings 无输出 token，仅按输入规模预估
	case KindGeminiGenerate:
		genRaw := raw["generationConfig"]
		if genRaw == nil {
			genRaw = raw["generation_config"]
		}
		if gen, ok := genRaw.(map[string]any); ok {
			meta.MaxTokens = extractInt64(gen["maxOutputTokens"])
		}
	default:
		return RequestMeta{}, shared.NewSafeError(shared.ErrInvalidRequest, "不支持的协议类型")
	}
	meta.ImageCount = countImagesRecursive(raw["messages"]) + countImagesRecursive(raw["input"]) + countImagesRecursive(raw["contents"])
	return meta, nil
}

func countImagesRecursive(v any) int64 {
	var n int64
	switch t := v.(type) {
	case []any:
		for _, item := range t {
			n += countImagesRecursive(item)
		}
	case map[string]any:
		if typ, ok := t["type"].(string); ok {
			if typ == "image" || typ == "image_url" || typ == "input_image" {
				n++
			}
		}
		if _, ok := t["inlineData"]; ok {
			n++
		}
		if c, ok := t["content"]; ok {
			n += countImagesRecursive(c)
		}
		if p, ok := t["parts"]; ok {
			n += countImagesRecursive(p)
		}
	}
	return n
}

func extractInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		if n > 0 {
			return int64(n)
		}
	case json.Number:
		if i, err := n.Int64(); err == nil && i > 0 {
			return i
		}
	}
	return 0
}

// Convert 请求转换：同协议透传校验；OpenAI Chat / Anthropic Messages / Gemini GenerateContent 互通；Responses 与 Embeddings 仅同协议透传。
func (DefaultConverter) Convert(from, to Kind, payload []byte) ([]byte, error) {
	if !from.Valid() || !to.Valid() {
		return nil, shared.NewSafeError(shared.ErrInvalidRequest, "不支持的协议类型")
	}
	if from == to {
		if !json.Valid(payload) {
			return nil, shared.NewSafeError(shared.ErrInvalidRequest, "请求体不是合法 JSON")
		}
		return payload, nil
	}
	if from == KindOpenAIResponses || to == KindOpenAIResponses ||
		from == KindOpenAIEmbeddings || to == KindOpenAIEmbeddings {
		return nil, shared.NewSafeError(shared.ErrInvalidRequest, "当前协议仅支持同协议透传，不支持跨协议转换")
	}
	switch {
	case from == KindOpenAIChat && to == KindAnthropicMessages:
		return openAIChatReqToAnthropic(payload)
	case from == KindAnthropicMessages && to == KindOpenAIChat:
		return anthropicReqToOpenAIChat(payload)
	case from == KindOpenAIChat && to == KindGeminiGenerate:
		return openAIChatReqToGemini(payload)
	case from == KindGeminiGenerate && to == KindOpenAIChat:
		return geminiReqToOpenAIChat(payload)
	case from == KindAnthropicMessages && to == KindGeminiGenerate:
		oai, err := anthropicReqToOpenAIChat(payload)
		if err != nil {
			return nil, err
		}
		return openAIChatReqToGemini(oai)
	case from == KindGeminiGenerate && to == KindAnthropicMessages:
		oai, err := geminiReqToOpenAIChat(payload)
		if err != nil {
			return nil, err
		}
		return openAIChatReqToAnthropic(oai)
	default:
		return nil, shared.NewSafeError(shared.ErrInvalidRequest, "不支持的协议转换组合")
	}
}

// ConvertResponse 非流式响应转换。
func (DefaultConverter) ConvertResponse(from, to Kind, payload []byte) ([]byte, error) {
	if from == to {
		return payload, nil
	}
	switch {
	case from == KindAnthropicMessages && to == KindOpenAIChat:
		return anthropicRespToOpenAIChat(payload)
	case from == KindOpenAIChat && to == KindAnthropicMessages:
		return openAIChatRespToAnthropic(payload)
	case from == KindGeminiGenerate && to == KindOpenAIChat:
		return geminiRespToOpenAIChat(payload)
	case from == KindOpenAIChat && to == KindGeminiGenerate:
		return openAIChatRespToGemini(payload)
	case from == KindGeminiGenerate && to == KindAnthropicMessages:
		oai, err := geminiRespToOpenAIChat(payload)
		if err != nil {
			return nil, err
		}
		return openAIChatRespToAnthropic(oai)
	case from == KindAnthropicMessages && to == KindGeminiGenerate:
		oai, err := anthropicRespToOpenAIChat(payload)
		if err != nil {
			return nil, err
		}
		return openAIChatRespToGemini(oai)
	default:
		return nil, shared.NewSafeError(shared.ErrInvalidRequest, "不支持的响应协议转换组合")
	}
}

// ---------------------------------------------------------------------------
// OpenAI Chat -> Anthropic Messages (request)
// ---------------------------------------------------------------------------

var openAIAllowedFields = map[string]bool{
	"model": true, "messages": true, "max_tokens": true, "max_completion_tokens": true,
	"temperature": true, "top_p": true, "stop": true, "stream": true,
	"stream_options": true, "tools": true, "tool_choice": true, "user": true,
}

func openAIChatReqToAnthropic(payload []byte) ([]byte, error) {
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, shared.NewSafeError(shared.ErrInvalidRequest, "请求体不是合法 JSON")
	}
	for k, v := range raw {
		if !openAIAllowedFields[k] {
			if v == nil {
				continue
			}
			return nil, shared.NewParamError(k, fmt.Sprintf("字段 %q 无法可靠转换为 Anthropic Messages 协议", k))
		}
	}
	out := make(map[string]any)
	out["model"] = raw["model"]
	if st, ok := raw["stream"]; ok {
		out["stream"] = st
	}
	if t, ok := raw["temperature"]; ok {
		out["temperature"] = t
	}
	if tp, ok := raw["top_p"]; ok {
		out["top_p"] = tp
	}
	maxTok := extractInt64(raw["max_completion_tokens"])
	if maxTok <= 0 {
		maxTok = extractInt64(raw["max_tokens"])
	}
	if maxTok <= 0 {
		maxTok = billing.DefaultMaxTokens
	}
	out["max_tokens"] = maxTok

	if stop, ok := raw["stop"]; ok && stop != nil {
		switch s := stop.(type) {
		case string:
			out["stop_sequences"] = []string{s}
		case []any:
			out["stop_sequences"] = s
		default:
			return nil, shared.NewParamError("stop", "stop 字段格式不支持转换为 stop_sequences")
		}
	}

	var sysParts []string
	var anthMsgs []map[string]any
	msgs, _ := raw["messages"].([]any)
	for _, mAny := range msgs {
		m, ok := mAny.(map[string]any)
		if !ok {
			return nil, shared.NewParamError("messages", "messages 元素必须是对象")
		}
		role, _ := m["role"].(string)
		switch role {
		case "system", "developer":
			txt, err := extractTextContent(m["content"])
			if err != nil {
				return nil, shared.NewParamError("messages.content", "system 消息仅支持文本内容")
			}
			sysParts = append(sysParts, txt)
		case "tool":
			callID, _ := m["tool_call_id"].(string)
			txt, _ := extractTextContent(m["content"])
			anthMsgs = append(anthMsgs, map[string]any{
				"role": "user",
				"content": []map[string]any{{
					"type":        "tool_result",
					"tool_use_id": callID,
					"content":     txt,
				}},
			})
		case "user", "assistant":
			blocks, err := openAIContentToAnthropicBlocks(m["content"], m["tool_calls"])
			if err != nil {
				return nil, err
			}
			anthMsgs = append(anthMsgs, map[string]any{
				"role":    role,
				"content": blocks,
			})
		default:
			return nil, shared.NewParamError("messages.role", fmt.Sprintf("不支持的消息角色 %q", role))
		}
	}
	if len(sysParts) > 0 {
		out["system"] = strings.Join(sysParts, "\n")
	}
	out["messages"] = anthMsgs

	if tools, ok := raw["tools"].([]any); ok && len(tools) > 0 {
		anthTools := make([]map[string]any, 0, len(tools))
		for _, tAny := range tools {
			t, _ := tAny.(map[string]any)
			typ, _ := t["type"].(string)
			if typ != "function" {
				return nil, shared.NewParamError("tools", fmt.Sprintf("不支持的工具类型 %q", typ))
			}
			fn, _ := t["function"].(map[string]any)
			entry := map[string]any{
				"name": fn["name"],
			}
			if d, ok := fn["description"]; ok {
				entry["description"] = d
			}
			if p, ok := fn["parameters"]; ok {
				entry["input_schema"] = p
			} else {
				entry["input_schema"] = map[string]any{"type": "object"}
			}
			anthTools = append(anthTools, entry)
		}
		out["tools"] = anthTools
	}
	if tc, ok := raw["tool_choice"]; ok && tc != nil {
		converted, err := openAIToolChoiceToAnthropic(tc)
		if err != nil {
			return nil, err
		}
		if converted != nil {
			out["tool_choice"] = converted
		}
	}
	return json.Marshal(out)
}

func openAIContentToAnthropicBlocks(content any, toolCalls any) ([]map[string]any, error) {
	var blocks []map[string]any
	switch c := content.(type) {
	case nil:
	case string:
		if c != "" {
			blocks = append(blocks, map[string]any{"type": "text", "text": c})
		}
	case []any:
		for _, item := range c {
			b, ok := item.(map[string]any)
			if !ok {
				return nil, shared.NewParamError("messages.content", "内容块必须是对象")
			}
			typ, _ := b["type"].(string)
			switch typ {
			case "text":
				blocks = append(blocks, map[string]any{"type": "text", "text": b["text"]})
			case "image_url":
				iu, _ := b["image_url"].(map[string]any)
				u, _ := iu["url"].(string)
				if strings.HasPrefix(u, "data:") {
					mediaType, data, ok := parseDataURI(u)
					if !ok {
						return nil, shared.NewParamError("image_url", "无法解析 data URI 图片")
					}
					blocks = append(blocks, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": mediaType,
							"data":       data,
						},
					})
				} else {
					blocks = append(blocks, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type": "url",
							"url":  u,
						},
					})
				}
			default:
				return nil, shared.NewParamError("messages.content.type", fmt.Sprintf("内容块类型 %q 无法转换为 Anthropic Messages", typ))
			}
		}
	default:
		return nil, shared.NewParamError("messages.content", "无法识别的 content 类型")
	}

	if tcs, ok := toolCalls.([]any); ok {
		for _, tcAny := range tcs {
			tc, _ := tcAny.(map[string]any)
			fn, _ := tc["function"].(map[string]any)
			argsStr, _ := fn["arguments"].(string)
			var input map[string]any
			if argsStr != "" {
				if err := json.Unmarshal([]byte(argsStr), &input); err != nil {
					return nil, shared.NewParamError("tool_calls.function.arguments", "工具参数必须是合法 JSON 对象")
				}
			} else {
				input = map[string]any{}
			}
			blocks = append(blocks, map[string]any{
				"type":  "tool_use",
				"id":    tc["id"],
				"name":  fn["name"],
				"input": input,
			})
		}
	}
	return blocks, nil
}

func openAIToolChoiceToAnthropic(tc any) (map[string]any, error) {
	switch v := tc.(type) {
	case string:
		switch v {
		case "auto":
			return map[string]any{"type": "auto"}, nil
		case "required":
			return map[string]any{"type": "any"}, nil
		case "none":
			return nil, shared.NewParamError("tool_choice", "tool_choice=none 无法无损转换为 Anthropic Messages")
		default:
			return nil, shared.NewParamError("tool_choice", fmt.Sprintf("不支持的 tool_choice %q", v))
		}
	case map[string]any:
		fn, _ := v["function"].(map[string]any)
		if name, ok := fn["name"].(string); ok && name != "" {
			return map[string]any{"type": "tool", "name": name}, nil
		}
	}
	return nil, shared.NewParamError("tool_choice", "tool_choice 格式不支持")
}

// ---------------------------------------------------------------------------
// Anthropic Messages -> OpenAI Chat (request)
// ---------------------------------------------------------------------------

var anthropicAllowedFields = map[string]bool{
	"model": true, "messages": true, "system": true, "max_tokens": true,
	"temperature": true, "top_p": true, "stop_sequences": true, "stream": true,
	"tools": true, "tool_choice": true,
}

func anthropicReqToOpenAIChat(payload []byte) ([]byte, error) {
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, shared.NewSafeError(shared.ErrInvalidRequest, "请求体不是合法 JSON")
	}
	for k, v := range raw {
		if !anthropicAllowedFields[k] {
			if v == nil {
				continue
			}
			return nil, shared.NewParamError(k, fmt.Sprintf("字段 %q 无法可靠转换为 OpenAI Chat Completions 协议", k))
		}
	}

	out := make(map[string]any)
	out["model"] = raw["model"]
	if st, ok := raw["stream"].(bool); ok {
		out["stream"] = st
		if st {
			out["stream_options"] = map[string]any{"include_usage": true}
		}
	}
	if mt := extractInt64(raw["max_tokens"]); mt > 0 {
		out["max_tokens"] = mt
	}
	if t, ok := raw["temperature"]; ok {
		out["temperature"] = t
	}
	if tp, ok := raw["top_p"]; ok {
		out["top_p"] = tp
	}
	if ss, ok := raw["stop_sequences"]; ok && ss != nil {
		out["stop"] = ss
	}

	var oaiMsgs []map[string]any
	if sys, ok := raw["system"]; ok && sys != nil {
		txt, err := extractTextContent(sys)
		if err != nil {
			return nil, shared.NewParamError("system", "system 内容无法转换为 OpenAI Chat")
		}
		if txt != "" {
			oaiMsgs = append(oaiMsgs, map[string]any{"role": "system", "content": txt})
		}
	}

	msgs, _ := raw["messages"].([]any)
	for _, mAny := range msgs {
		m, ok := mAny.(map[string]any)
		if !ok {
			return nil, shared.NewParamError("messages", "messages 元素必须是对象")
		}
		role, _ := m["role"].(string)
		switch c := m["content"].(type) {
		case string:
			oaiMsgs = append(oaiMsgs, map[string]any{"role": role, "content": c})
		case []any:
			var parts []map[string]any
			var toolCalls []map[string]any
			for _, bAny := range c {
				b, ok := bAny.(map[string]any)
				if !ok {
					return nil, shared.NewParamError("messages.content", "内容块必须是对象")
				}
				typ, _ := b["type"].(string)
				switch typ {
				case "text":
					parts = append(parts, map[string]any{"type": "text", "text": b["text"]})
				case "image":
					src, _ := b["source"].(map[string]any)
					st, _ := src["type"].(string)
					if st == "base64" {
						url := fmt.Sprintf("data:%v;base64,%v", src["media_type"], src["data"])
						parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
					} else if st == "url" {
						parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": src["url"]}})
					} else {
						return nil, shared.NewParamError("messages.content.source", "不支持的图片来源类型")
					}
				case "tool_use":
					argsBytes, _ := json.Marshal(b["input"])
					toolCalls = append(toolCalls, map[string]any{
						"id":   b["id"],
						"type": "function",
						"function": map[string]any{
							"name":      b["name"],
							"arguments": string(argsBytes),
						},
					})
				case "tool_result":
					txt, _ := extractTextContent(b["content"])
					oaiMsgs = append(oaiMsgs, map[string]any{
						"role":         "tool",
						"tool_call_id": b["tool_use_id"],
						"content":      txt,
					})
				default:
					return nil, shared.NewParamError("messages.content.type", fmt.Sprintf("内容块类型 %q 无法转换为 OpenAI Chat", typ))
				}
			}
			if len(parts) > 0 || len(toolCalls) > 0 {
				msg := map[string]any{"role": role}
				if len(parts) > 0 {
					msg["content"] = parts
				} else {
					msg["content"] = nil
				}
				if len(toolCalls) > 0 {
					msg["tool_calls"] = toolCalls
				}
				oaiMsgs = append(oaiMsgs, msg)
			}
		default:
			return nil, shared.NewParamError("messages.content", "无法识别的 content 类型")
		}
	}
	out["messages"] = oaiMsgs

	if tools, ok := raw["tools"].([]any); ok && len(tools) > 0 {
		oaiTools := make([]map[string]any, 0, len(tools))
		for _, tAny := range tools {
			t, _ := tAny.(map[string]any)
			oaiTools = append(oaiTools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t["name"],
					"description": t["description"],
					"parameters":  t["input_schema"],
				},
			})
		}
		out["tools"] = oaiTools
	}
	if tc, ok := raw["tool_choice"].(map[string]any); ok {
		switch tc["type"] {
		case "auto":
			out["tool_choice"] = "auto"
		case "any":
			out["tool_choice"] = "required"
		case "tool":
			out["tool_choice"] = map[string]any{
				"type":     "function",
				"function": map[string]any{"name": tc["name"]},
			}
		default:
			return nil, shared.NewParamError("tool_choice", fmt.Sprintf("不支持的 tool_choice 类型 %v", tc["type"]))
		}
	}
	return json.Marshal(out)
}

// ---------------------------------------------------------------------------
// Response conversions
// ---------------------------------------------------------------------------

func anthropicRespToOpenAIChat(payload []byte) ([]byte, error) {
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, shared.NewSafeError(shared.ErrUpstream, "上游响应解析失败")
	}
	var text strings.Builder
	var toolCalls []map[string]any
	if blocks, ok := raw["content"].([]any); ok {
		for _, bAny := range blocks {
			b, _ := bAny.(map[string]any)
			switch b["type"] {
			case "text":
				if s, ok := b["text"].(string); ok {
					text.WriteString(s)
				}
			case "tool_use":
				args, _ := json.Marshal(b["input"])
				toolCalls = append(toolCalls, map[string]any{
					"id":   b["id"],
					"type": "function",
					"function": map[string]any{
						"name":      b["name"],
						"arguments": string(args),
					},
				})
			}
		}
	}
	msg := map[string]any{"role": "assistant", "content": text.String()}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}
	finish := "stop"
	switch raw["stop_reason"] {
	case "max_tokens":
		finish = "length"
	case "tool_use":
		finish = "tool_calls"
	}
	u, _ := ExtractUsage(KindAnthropicMessages, payload)
	out := map[string]any{
		"id":     raw["id"],
		"object": "chat.completion",
		"model":  raw["model"],
		"choices": []map[string]any{{
			"index":         0,
			"message":       msg,
			"finish_reason": finish,
		}},
		"usage": map[string]any{
			"prompt_tokens":     u.InputTokens,
			"completion_tokens": u.OutputTokens,
			"total_tokens":      u.InputTokens + u.OutputTokens,
		},
	}
	return json.Marshal(out)
}

func openAIChatRespToAnthropic(payload []byte) ([]byte, error) {
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, shared.NewSafeError(shared.ErrUpstream, "上游响应解析失败")
	}
	var content []map[string]any
	stopReason := "end_turn"
	if choices, ok := raw["choices"].([]any); ok && len(choices) > 0 {
		ch, _ := choices[0].(map[string]any)
		msg, _ := ch["message"].(map[string]any)
		if txt, ok := msg["content"].(string); ok && txt != "" {
			content = append(content, map[string]any{"type": "text", "text": txt})
		}
		if tcs, ok := msg["tool_calls"].([]any); ok {
			for _, tcAny := range tcs {
				tc, _ := tcAny.(map[string]any)
				fn, _ := tc["function"].(map[string]any)
				var input map[string]any
				if a, ok := fn["arguments"].(string); ok && a != "" {
					_ = json.Unmarshal([]byte(a), &input)
				}
				if input == nil {
					input = map[string]any{}
				}
				content = append(content, map[string]any{
					"type":  "tool_use",
					"id":    tc["id"],
					"name":  fn["name"],
					"input": input,
				})
			}
		}
		switch ch["finish_reason"] {
		case "length":
			stopReason = "max_tokens"
		case "tool_calls":
			stopReason = "tool_use"
		}
	}
	u, _ := ExtractUsage(KindOpenAIChat, payload)
	out := map[string]any{
		"id":          raw["id"],
		"type":        "message",
		"role":        "assistant",
		"model":       raw["model"],
		"content":     content,
		"stop_reason": stopReason,
		"usage": map[string]any{
			"input_tokens":  u.InputTokens,
			"output_tokens": u.OutputTokens,
		},
	}
	return json.Marshal(out)
}

// ---------------------------------------------------------------------------
// SSE event classification (B2) & Usage / ResponseID extraction
// ---------------------------------------------------------------------------

// ClassifySSEEvent 纯函数判定 SSE 事件类别（B2）：
// - keep-alive 注释、ping、message_start、空 delta → EventControl（不算首字节）
// - 文本 delta → EventContentDelta（算首字节）
// - 工具调用名/参数 delta → EventToolDelta（算首字节）
// - 图片/音频增量 → EventMediaDelta（算首字节）
func ClassifySSEEvent(kind Kind, eventName string, data []byte) (EventClass, billing.Usage) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return EventControl, billing.Usage{}
	}
	if bytes.Equal(trimmed, []byte("[DONE]")) {
		return EventDone, billing.Usage{}
	}
	var raw map[string]any
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return EventControl, billing.Usage{}
	}

	switch kind {
	case KindAnthropicMessages:
		typ := eventName
		if typ == "" {
			typ, _ = raw["type"].(string)
		}
		switch typ {
		case "ping", "message_start", "content_block_start", "content_block_stop":
			var u billing.Usage
			if msg, ok := raw["message"].(map[string]any); ok {
				u = parseAnthropicUsage(msg["usage"])
			}
			// tool_use content_block_start 带 id/name 仅视为块开始，真正内容增量在 input_json_delta
			return EventControl, u
		case "content_block_delta":
			d, _ := raw["delta"].(map[string]any)
			dt, _ := d["type"].(string)
			switch dt {
			case "text_delta", "thinking_delta":
				if s, ok := d["text"].(string); ok && s != "" {
					return EventContentDelta, billing.Usage{}
				}
				if s, ok := d["thinking"].(string); ok && s != "" {
					return EventContentDelta, billing.Usage{}
				}
				return EventControl, billing.Usage{}
			case "input_json_delta":
				if s, ok := d["partial_json"].(string); ok && s != "" {
					return EventToolDelta, billing.Usage{}
				}
				return EventControl, billing.Usage{}
			default:
				if dt != "" {
					return EventMediaDelta, billing.Usage{}
				}
				return EventControl, billing.Usage{}
			}
		case "message_delta":
			return EventUsage, parseAnthropicUsage(raw["usage"])
		case "message_stop":
			return EventDone, billing.Usage{}
		case "error":
			return EventError, billing.Usage{}
		}
	case KindOpenAIChat:
		if _, ok := raw["error"]; ok {
			return EventError, billing.Usage{}
		}
		u := parseOpenAIUsage(raw["usage"])
		choices, _ := raw["choices"].([]any)
		if len(choices) == 0 {
			if u.InputTokens > 0 || u.OutputTokens > 0 {
				return EventUsage, u
			}
			return EventControl, u
		}
		ch, _ := choices[0].(map[string]any)
		delta, _ := ch["delta"].(map[string]any)
		if len(delta) == 0 {
			if u.InputTokens > 0 || u.OutputTokens > 0 {
				return EventUsage, u
			}
			return EventControl, u
		}
		if tcs, ok := delta["tool_calls"].([]any); ok && len(tcs) > 0 {
			return EventToolDelta, u
		}
		if s, ok := delta["content"].(string); ok && s != "" {
			return EventContentDelta, u
		}
		if s, ok := delta["reasoning_content"].(string); ok && s != "" {
			return EventContentDelta, u
		}
		if _, ok := delta["audio"]; ok {
			return EventMediaDelta, u
		}
		if _, ok := delta["image"]; ok {
			return EventMediaDelta, u
		}
		return EventControl, u
	case KindOpenAIResponses:
		typ := eventName
		if typ == "" {
			typ, _ = raw["type"].(string)
		}
		switch typ {
		case "response.output_text.delta":
			if s, ok := raw["delta"].(string); ok && s != "" {
				return EventContentDelta, billing.Usage{}
			}
			return EventControl, billing.Usage{}
		case "response.function_call_arguments.delta":
			if s, ok := raw["delta"].(string); ok && s != "" {
				return EventToolDelta, billing.Usage{}
			}
			return EventControl, billing.Usage{}
		case "response.completed":
			if resp, ok := raw["response"].(map[string]any); ok {
				return EventUsage, parseOpenAIUsage(resp["usage"])
			}
			return EventDone, billing.Usage{}
		case "error", "response.failed":
			return EventError, billing.Usage{}
		default:
			if strings.Contains(typ, "audio") || strings.Contains(typ, "image") {
				if strings.HasSuffix(typ, ".delta") {
					return EventMediaDelta, billing.Usage{}
				}
			}
			return EventControl, billing.Usage{}
		}
	case KindGeminiGenerate:
		return classifyGeminiSSEEvent(raw)
	}
	return EventControl, billing.Usage{}
}

// ExtractUsage 从非流式 JSON 响应中提取 usage。
func ExtractUsage(kind Kind, payload []byte) (billing.Usage, bool) {
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return billing.Usage{}, false
	}
	switch kind {
	case KindAnthropicMessages:
		uMap, ok := raw["usage"]
		if !ok || uMap == nil {
			return billing.Usage{}, false
		}
		u := parseAnthropicUsage(uMap)
		return u, true
	case KindOpenAIChat, KindOpenAIResponses, KindOpenAIEmbeddings:
		uMap, ok := raw["usage"]
		if !ok || uMap == nil {
			return billing.Usage{}, false
		}
		u := parseOpenAIUsage(uMap)
		return u, true
	case KindGeminiGenerate:
		uMap, ok := raw["usageMetadata"]
		if !ok || uMap == nil {
			return billing.Usage{}, false
		}
		u := parseGeminiUsage(uMap)
		return u, true
	}
	return billing.Usage{}, false
}

// ExtractResponseID 从 Responses 响应或 SSE 事件中提取 response_id（B1 归属映射）。
func ExtractResponseID(kind Kind, payload []byte) string {
	if kind != KindOpenAIResponses {
		return ""
	}
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return ""
	}
	if id, ok := raw["id"].(string); ok && strings.HasPrefix(id, "resp") {
		return id
	}
	if resp, ok := raw["response"].(map[string]any); ok {
		if id, ok := resp["id"].(string); ok {
			return id
		}
	}
	return ""
}

func parseAnthropicUsage(v any) billing.Usage {
	m, ok := v.(map[string]any)
	if !ok {
		return billing.Usage{}
	}
	inTok := extractInt64(m["input_tokens"]) + extractInt64(m["cache_creation_input_tokens"]) + extractInt64(m["cache_read_input_tokens"])
	outTok := extractInt64(m["output_tokens"])
	return billing.Usage{InputTokens: inTok, OutputTokens: outTok}
}

func parseOpenAIUsage(v any) billing.Usage {
	m, ok := v.(map[string]any)
	if !ok {
		return billing.Usage{}
	}
	inTok := extractInt64(m["prompt_tokens"])
	if inTok == 0 {
		inTok = extractInt64(m["input_tokens"])
	}
	outTok := extractInt64(m["completion_tokens"])
	if outTok == 0 {
		outTok = extractInt64(m["output_tokens"])
	}
	return billing.Usage{InputTokens: inTok, OutputTokens: outTok}
}

// ---------------------------------------------------------------------------
// Error envelopes (B3 sanitized official envelopes)
// ---------------------------------------------------------------------------

// FormatErrorEnvelope 按入口协议将领域错误封装为官方信封与 HTTP 状态码。
// 永不透传上游原文，仅输出安全文案。
func FormatErrorEnvelope(kind Kind, err error, reqID string) (int, []byte) {
	status, errType, code, msg, param := classifyErrorForProtocol(kind, err)
	if kind == KindGeminiGenerate {
		return status, formatGeminiErrorEnvelope(status, msg)
	}
	var body map[string]any
	if kind == KindAnthropicMessages {
		body = map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    errType,
				"message": msg,
			},
		}
		if reqID != "" {
			body["request_id"] = reqID
		}
	} else {
		var p any
		if param != "" {
			p = param
		}
		var c any
		if code != "" {
			c = code
		}
		body = map[string]any{
			"error": map[string]any{
				"message": msg,
				"type":    errType,
				"param":   p,
				"code":    c,
			},
		}
	}
	b, _ := json.Marshal(body)
	return status, b
}

const (
	statusBadRequest          = 400
	statusUnauthorized        = 401
	statusPaymentRequired     = 402
	statusForbidden           = 403
	statusNotFound            = 404
	statusTooManyRequests     = 429
	statusInternalServerError = 500
	statusBadGateway          = 502
	statusServiceUnavailable  = 503
	statusOverloaded          = 529
)

func classifyErrorForProtocol(kind Kind, err error) (status int, errType, code, msg, param string) {
	safeMsg := ""
	if se, ok := err.(*shared.SafeError); ok {
		safeMsg = se.Message
		param = se.Param
	}
	isAnthropic := kind == KindAnthropicMessages

	switch {
	case err == nil:
		return statusInternalServerError, "api_error", "internal_error", "内部服务错误", ""
	case isErr(err, shared.ErrInsufficientBalance):
		if safeMsg == "" {
			safeMsg = "余额不足，请充值后重试"
		}
		if isAnthropic {
			return statusPaymentRequired, "permission_error", "insufficient_balance", safeMsg, ""
		}
		return statusPaymentRequired, "insufficient_quota", "insufficient_balance", safeMsg, ""
	case isErr(err, shared.ErrBusy), isErr(err, shared.ErrAdmissionPaused):
		if safeMsg == "" {
			safeMsg = "服务器繁忙，请稍后重试"
		}
		if isAnthropic {
			return statusOverloaded, "overloaded_error", "overloaded", safeMsg, ""
		}
		if kind == KindOpenAIResponses {
			return statusServiceUnavailable, "server_error", "server_busy", safeMsg, ""
		}
		return statusTooManyRequests, "rate_limit_error", "server_busy", safeMsg, ""
	case isErr(err, shared.ErrUnauthorized):
		if safeMsg == "" {
			safeMsg = "鉴权失败，请检查令牌"
		}
		if isAnthropic {
			return statusUnauthorized, "authentication_error", "invalid_api_key", safeMsg, ""
		}
		return statusUnauthorized, "invalid_request_error", "invalid_api_key", safeMsg, ""
	case isErr(err, shared.ErrForbidden):
		if safeMsg == "" {
			safeMsg = "无权访问该资源或账号已冻结"
		}
		return statusForbidden, "permission_error", "forbidden", safeMsg, ""
	case isErr(err, shared.ErrNotFound):
		if safeMsg == "" {
			safeMsg = "资源不存在"
		}
		if isAnthropic {
			return statusNotFound, "not_found_error", "not_found", safeMsg, ""
		}
		return statusNotFound, "invalid_request_error", "not_found", safeMsg, ""
	case isErr(err, shared.ErrInvalidRequest):
		if safeMsg == "" {
			safeMsg = "请求参数不合法"
		}
		return statusBadRequest, "invalid_request_error", "invalid_request", safeMsg, param
	case isErr(err, shared.ErrUpstreamRateLimited):
		if safeMsg == "" {
			safeMsg = "服务繁忙，请稍后重试"
		}
		if isAnthropic {
			return statusOverloaded, "overloaded_error", "overloaded", safeMsg, ""
		}
		return statusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", safeMsg, ""
	case isErr(err, shared.ErrUpstream):
		// B3: 严格使用安全提示，禁止拼入上游原文
		if safeMsg == "" {
			safeMsg = "上游服务暂时不可用，请稍后重试"
		}
		if isAnthropic {
			return statusBadGateway, "api_error", "upstream_error", safeMsg, ""
		}
		return statusBadGateway, "server_error", "upstream_error", safeMsg, ""
	default:
		return statusInternalServerError, "api_error", "internal_error", "内部服务错误", ""
	}
}

func isErr(err, target error) bool {
	if err == target {
		return true
	}
	type unwrapper interface{ Unwrap() error }
	if u, ok := err.(unwrapper); ok {
		return isErr(u.Unwrap(), target)
	}
	return false
}

func extractTextContent(v any) (string, error) {
	switch c := v.(type) {
	case nil:
		return "", nil
	case string:
		return c, nil
	case []any:
		var parts []string
		for _, item := range c {
			b, ok := item.(map[string]any)
			if !ok {
				return "", shared.NewParamError("content", "内容块必须是对象")
			}
			if b["type"] != "text" {
				return "", shared.NewParamError("content", "仅支持文本块")
			}
			if s, ok := b["text"].(string); ok {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n"), nil
	default:
		return "", shared.NewParamError("content", "不支持的 content 类型")
	}
}

func parseDataURI(u string) (mediaType, data string, ok bool) {
	if !strings.HasPrefix(u, "data:") {
		return "", "", false
	}
	rest := u[len("data:"):]
	idx := strings.Index(rest, ";base64,")
	if idx <= 0 {
		return "", "", false
	}
	return rest[:idx], rest[idx+len(";base64,"):], true
}

// ---------------------------------------------------------------------------
// StreamTranslator (zero-IO pure event slice mapping: Anthropic SSE <-> OpenAI Chat SSE)
// ---------------------------------------------------------------------------

// StreamTranslator 跨协议流式 SSE 帧转换器（纯内存状态机，无 IO）。
type StreamTranslator struct {
	from         Kind
	to           Kind
	msgID        string
	model        string
	sentRole     bool
	startedMsg   bool
	finishedGem  bool
	flushedGem   bool
	inBlockIndex int
	blockOpen    bool
	openToolIdx  int
	inTokens     int64
	outTokens    int64
	stopReason   string
	stage1       *StreamTranslator
	stage2       *StreamTranslator
}

func NewStreamTranslator(from, to Kind, fallbackModel, reqID string) *StreamTranslator {
	id := reqID
	if id == "" {
		id = "msg_relay"
	}
	tr := &StreamTranslator{
		from:         from,
		to:           to,
		msgID:        id,
		model:        fallbackModel,
		inBlockIndex: -1,
		openToolIdx:  -1,
		stopReason:   "end_turn",
	}
	if (from == KindGeminiGenerate && to == KindAnthropicMessages) ||
		(from == KindAnthropicMessages && to == KindGeminiGenerate) {
		tr.stage1 = NewStreamTranslator(from, KindOpenAIChat, fallbackModel, id)
		tr.stage2 = NewStreamTranslator(KindOpenAIChat, to, fallbackModel, id)
	}
	return tr
}

// Translate 将单个上游 SSE 事件转换为下游协议对应的 SSE 帧切片（可直接刷写）。
func (t *StreamTranslator) Translate(eventName string, data []byte, raw []byte) [][]byte {
	if t.from == t.to {
		if len(raw) == 0 {
			return nil
		}
		return [][]byte{raw}
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil
	}
	if t.stage1 != nil && t.stage2 != nil {
		mid := t.stage1.Translate(eventName, trimmed, nil)
		return t.feedStage2(mid)
	}
	switch {
	case t.from == KindAnthropicMessages && t.to == KindOpenAIChat:
		return t.anthropicToOpenAI(eventName, trimmed)
	case t.from == KindOpenAIChat && t.to == KindAnthropicMessages:
		return t.openAIToAnthropic(trimmed)
	case t.from == KindGeminiGenerate && t.to == KindOpenAIChat:
		return t.geminiToOpenAI(trimmed)
	case t.from == KindOpenAIChat && t.to == KindGeminiGenerate:
		return t.openAIToGemini(trimmed)
	default:
		return nil
	}
}

// Flush 流结束时补发收尾帧（例如 Gemini SSE 转 OpenAI/Anthropic 时的 [DONE]/message_stop）。
func (t *StreamTranslator) Flush() [][]byte {
	if t.from == t.to {
		return nil
	}
	if t.stage1 != nil && t.stage2 != nil {
		mid := t.stage1.Flush()
		return t.feedStage2(mid)
	}
	if t.from == KindGeminiGenerate && t.to == KindOpenAIChat && !t.flushedGem {
		t.flushedGem = true
		return [][]byte{[]byte("data: [DONE]\n\n")}
	}
	return nil
}

func (t *StreamTranslator) feedStage2(midChunks [][]byte) [][]byte {
	var out [][]byte
	for _, mc := range midChunks {
		var evName string
		var dataLines [][]byte
		for _, line := range bytes.Split(mc, []byte("\n")) {
			ls := bytes.TrimSpace(line)
			if bytes.HasPrefix(ls, []byte("event:")) {
				evName = strings.TrimSpace(string(ls[len("event:"):]))
			} else if bytes.HasPrefix(ls, []byte("data:")) {
				dataLines = append(dataLines, bytes.TrimSpace(ls[len("data:"):]))
			}
		}
		if len(dataLines) > 0 {
			joined := bytes.Join(dataLines, []byte("\n"))
			out = append(out, t.stage2.Translate(evName, joined, nil)...)
		}
	}
	return out
}

func (t *StreamTranslator) anthropicToOpenAI(eventName string, data []byte) [][]byte {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	typ := eventName
	if typ == "" {
		typ, _ = raw["type"].(string)
	}
	var out [][]byte
	emitChunk := func(delta map[string]any, finish any, usage map[string]any) {
		ch := map[string]any{"index": 0, "delta": delta, "finish_reason": finish}
		obj := map[string]any{
			"id":      t.msgID,
			"object":  "chat.completion.chunk",
			"model":   t.model,
			"choices": []map[string]any{ch},
		}
		if usage != nil {
			obj["usage"] = usage
		}
		b, _ := json.Marshal(obj)
		out = append(out, []byte("data: "+string(b)+"\n\n"))
	}

	switch typ {
	case "message_start":
		if msg, ok := raw["message"].(map[string]any); ok {
			if id, ok := msg["id"].(string); ok && id != "" {
				t.msgID = id
			}
			if m, ok := msg["model"].(string); ok && m != "" {
				t.model = m
			}
			u := parseAnthropicUsage(msg["usage"])
			t.inTokens = u.InputTokens
		}
		if !t.sentRole {
			t.sentRole = true
			emitChunk(map[string]any{"role": "assistant"}, nil, nil)
		}
	case "content_block_start":
		cb, _ := raw["content_block"].(map[string]any)
		if cb["type"] == "tool_use" {
			t.openToolIdx++
			emitChunk(map[string]any{
				"tool_calls": []map[string]any{{
					"index": t.openToolIdx,
					"id":    cb["id"],
					"type":  "function",
					"function": map[string]any{
						"name":      cb["name"],
						"arguments": "",
					},
				}},
			}, nil, nil)
		}
	case "content_block_delta":
		d, _ := raw["delta"].(map[string]any)
		switch d["type"] {
		case "text_delta":
			if txt, ok := d["text"].(string); ok && txt != "" {
				emitChunk(map[string]any{"content": txt}, nil, nil)
			}
		case "thinking_delta":
			if txt, ok := d["thinking"].(string); ok && txt != "" {
				emitChunk(map[string]any{"reasoning_content": txt}, nil, nil)
			}
		case "input_json_delta":
			if pj, ok := d["partial_json"].(string); ok && pj != "" {
				idx := t.openToolIdx
				if idx < 0 {
					idx = 0
				}
				emitChunk(map[string]any{
					"tool_calls": []map[string]any{{
						"index":    idx,
						"function": map[string]any{"arguments": pj},
					}},
				}, nil, nil)
			}
		}
	case "message_delta":
		u := parseAnthropicUsage(raw["usage"])
		if u.OutputTokens > 0 {
			t.outTokens = u.OutputTokens
		}
		finish := "stop"
		if d, ok := raw["delta"].(map[string]any); ok {
			switch d["stop_reason"] {
			case "max_tokens":
				finish = "length"
			case "tool_use":
				finish = "tool_calls"
			}
		}
		emitChunk(map[string]any{}, finish, map[string]any{
			"prompt_tokens":     t.inTokens,
			"completion_tokens": t.outTokens,
			"total_tokens":      t.inTokens + t.outTokens,
		})
	case "message_stop":
		out = append(out, []byte("data: [DONE]\n\n"))
	case "error":
		_, b := FormatErrorEnvelope(KindOpenAIChat, shared.NewSafeError(shared.ErrUpstream, "上游服务暂时不可用，请稍后重试"), t.msgID)
		out = append(out, []byte("data: "+string(b)+"\n\n"))
	}
	return out
}

func (t *StreamTranslator) openAIToAnthropic(data []byte) [][]byte {
	if bytes.Equal(data, []byte("[DONE]")) {
		var out [][]byte
		if t.blockOpen {
			out = append(out, sseEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": t.inBlockIndex}))
			t.blockOpen = false
		}
		out = append(out,
			sseEvent("message_delta", map[string]any{
				"type":  "message_delta",
				"delta": map[string]any{"stop_reason": t.stopReason, "stop_sequence": nil},
				"usage": map[string]any{"output_tokens": t.outTokens},
			}),
			sseEvent("message_stop", map[string]any{"type": "message_stop"}),
		)
		return out
	}

	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	if _, ok := raw["error"]; ok {
		_, b := FormatErrorEnvelope(KindAnthropicMessages, shared.NewSafeError(shared.ErrUpstream, "上游服务暂时不可用，请稍后重试"), t.msgID)
		return [][]byte{[]byte("event: error\ndata: " + string(b) + "\n\n")}
	}
	if id, ok := raw["id"].(string); ok && id != "" {
		t.msgID = id
	}
	if m, ok := raw["model"].(string); ok && m != "" {
		t.model = m
	}
	if uMap, ok := raw["usage"]; ok && uMap != nil {
		u := parseOpenAIUsage(uMap)
		if u.InputTokens > 0 {
			t.inTokens = u.InputTokens
		}
		if u.OutputTokens > 0 {
			t.outTokens = u.OutputTokens
		}
	}

	var out [][]byte
	if !t.startedMsg {
		t.startedMsg = true
		out = append(out, sseEvent("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":          t.msgID,
				"type":        "message",
				"role":        "assistant",
				"model":       t.model,
				"content":     []any{},
				"stop_reason": nil,
				"usage":       map[string]any{"input_tokens": t.inTokens, "output_tokens": 0},
			},
		}))
	}

	choices, _ := raw["choices"].([]any)
	if len(choices) == 0 {
		return out
	}
	ch, _ := choices[0].(map[string]any)
	if fr, ok := ch["finish_reason"].(string); ok && fr != "" {
		switch fr {
		case "length":
			t.stopReason = "max_tokens"
		case "tool_calls":
			t.stopReason = "tool_use"
		default:
			t.stopReason = "end_turn"
		}
	}
	delta, _ := ch["delta"].(map[string]any)
	if txt, ok := delta["content"].(string); ok && txt != "" {
		if !t.blockOpen || t.openToolIdx >= 0 {
			if t.blockOpen {
				out = append(out, sseEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": t.inBlockIndex}))
			}
			t.inBlockIndex++
			t.blockOpen = true
			t.openToolIdx = -1
			out = append(out, sseEvent("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         t.inBlockIndex,
				"content_block": map[string]any{"type": "text", "text": ""},
			}))
		}
		out = append(out, sseEvent("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": t.inBlockIndex,
			"delta": map[string]any{"type": "text_delta", "text": txt},
		}))
	}
	if tcs, ok := delta["tool_calls"].([]any); ok {
		for _, tcAny := range tcs {
			tc, _ := tcAny.(map[string]any)
			fn, _ := tc["function"].(map[string]any)
			tcIdx := int(extractInt64(tc["index"]))
			if id, ok := tc["id"].(string); ok && id != "" {
				if t.blockOpen {
					out = append(out, sseEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": t.inBlockIndex}))
				}
				t.inBlockIndex++
				t.blockOpen = true
				t.openToolIdx = tcIdx
				out = append(out, sseEvent("content_block_start", map[string]any{
					"type":  "content_block_start",
					"index": t.inBlockIndex,
					"content_block": map[string]any{
						"type":  "tool_use",
						"id":    id,
						"name":  fn["name"],
						"input": map[string]any{},
					},
				}))
			}
			if args, ok := fn["arguments"].(string); ok && args != "" {
				out = append(out, sseEvent("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": t.inBlockIndex,
					"delta": map[string]any{"type": "input_json_delta", "partial_json": args},
				}))
			}
		}
	}
	return out
}

func sseEvent(name string, payload any) []byte {
	b, _ := json.Marshal(payload)
	return []byte("event: " + name + "\ndata: " + string(b) + "\n\n")
}

// FormatSSEErrorEvent 流式首字节输出后若中途失败，按协议输出脱敏后的 SSE error 帧。
func FormatSSEErrorEvent(kind Kind, err error, reqID string) []byte {
	_, b := FormatErrorEnvelope(kind, err, reqID)
	if kind == KindAnthropicMessages {
		return []byte("event: error\ndata: " + string(b) + "\n\n")
	}
	if kind == KindGeminiGenerate {
		return []byte("data: " + string(b) + "\n\n")
	}
	return []byte("data: " + string(b) + "\n\ndata: [DONE]\n\n")
}

