package protocol

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/monikalnbo/relay-gateway/internal/domain/billing"
	"github.com/monikalnbo/relay-gateway/internal/shared"
)

// ExtractGeminiPathModelAndStream 解析 /v1beta/models/{model}:{action} 路径段。
func ExtractGeminiPathModelAndStream(actionPath string) (model string, stream bool, ok bool) {
	actionPath = strings.TrimSpace(actionPath)
	idx := strings.LastIndex(actionPath, ":")
	if idx <= 0 || idx >= len(actionPath)-1 {
		return "", false, false
	}
	model = strings.TrimSpace(actionPath[:idx])
	action := strings.TrimSpace(actionPath[idx+1:])
	switch action {
	case "generateContent":
		return model, false, model != ""
	case "streamGenerateContent":
		return model, true, model != ""
	default:
		return "", false, false
	}
}

// RewriteModel 替换请求 JSON 体中的 model 字段（用于渠道模型映射；Gemini URL 携带模型故原样保留）。
func RewriteModel(kind Kind, payload []byte, targetModel string) []byte {
	targetModel = strings.TrimSpace(targetModel)
	if targetModel == "" || kind == KindGeminiGenerate {
		return payload
	}
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return payload
	}
	if cur, _ := raw["model"].(string); cur == targetModel {
		return payload
	}
	raw["model"] = targetModel
	b, err := json.Marshal(raw)
	if err != nil {
		return payload
	}
	return b
}

// EnsureStreamFlag 跨协议由 Gemini 流式入口转到 OpenAI/Anthropic 时补齐 stream 字段。
func EnsureStreamFlag(kind Kind, payload []byte, stream bool) []byte {
	if kind == KindGeminiGenerate || !stream {
		return payload
	}
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return payload
	}
	raw["stream"] = true
	b, err := json.Marshal(raw)
	if err != nil {
		return payload
	}
	return b
}

// ---------------------------------------------------------------------------
// OpenAI Chat <-> Gemini GenerateContent (request & non-stream response)
// ---------------------------------------------------------------------------

var geminiAllowedFields = map[string]bool{
	"contents": true, "systemInstruction": true, "system_instruction": true,
	"tools": true, "toolConfig": true, "tool_config": true,
	"generationConfig": true, "generation_config": true, "safetySettings": true, "safety_settings": true,
}

func openAIChatReqToGemini(payload []byte) ([]byte, error) {
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, shared.NewSafeError(shared.ErrInvalidRequest, "请求体不是合法 JSON")
	}
	for k := range raw {
		if !openAIAllowedFields[k] {
			return nil, shared.NewParamError(k, fmt.Sprintf("字段 %q 无法可靠转换为 Gemini 协议，已显式拒绝", k))
		}
	}

	out := map[string]any{}
	var sysTexts []string
	var contents []map[string]any

	msgs, _ := raw["messages"].([]any)
	if len(msgs) == 0 {
		return nil, shared.NewParamError("messages", "缺少必填字段 messages")
	}
	for _, mAny := range msgs {
		m, ok := mAny.(map[string]any)
		if !ok {
			return nil, shared.NewParamError("messages", "messages 元素必须为对象")
		}
		role, _ := m["role"].(string)
		switch role {
		case "system", "developer":
			txt, err := extractTextContent(m["content"])
			if err != nil {
				return nil, err
			}
			if txt != "" {
				sysTexts = append(sysTexts, txt)
			}
		case "user":
			parts, err := openAIContentToGeminiParts(m["content"], nil)
			if err != nil {
				return nil, err
			}
			contents = append(contents, map[string]any{"role": "user", "parts": parts})
		case "assistant":
			parts, err := openAIContentToGeminiParts(m["content"], m["tool_calls"])
			if err != nil {
				return nil, err
			}
			contents = append(contents, map[string]any{"role": "model", "parts": parts})
		case "tool":
			name, _ := m["name"].(string)
			if name == "" {
				name, _ = m["tool_call_id"].(string)
			}
			if name == "" {
				name = "tool"
			}
			txt, err := extractTextContent(m["content"])
			if err != nil {
				return nil, err
			}
			contents = append(contents, map[string]any{
				"role": "user",
				"parts": []map[string]any{{
					"functionResponse": map[string]any{
						"name":     name,
						"response": map[string]any{"content": txt},
					},
				}},
			})
		default:
			return nil, shared.NewParamError("messages.role", fmt.Sprintf("不支持的消息角色 %q", role))
		}
	}

	if len(sysTexts) > 0 {
		out["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": strings.Join(sysTexts, "\n")}},
		}
	}
	out["contents"] = contents

	genCfg := map[string]any{}
	if v := extractInt64(raw["max_completion_tokens"]); v > 0 {
		genCfg["maxOutputTokens"] = v
	} else if v := extractInt64(raw["max_tokens"]); v > 0 {
		genCfg["maxOutputTokens"] = v
	}
	if temp, ok := raw["temperature"]; ok {
		genCfg["temperature"] = temp
	}
	if topP, ok := raw["top_p"]; ok {
		genCfg["topP"] = topP
	}
	if st, ok := raw["stop"]; ok && st != nil {
		switch s := st.(type) {
		case string:
			genCfg["stopSequences"] = []string{s}
		case []any:
			genCfg["stopSequences"] = s
		}
	}
	if len(genCfg) > 0 {
		out["generationConfig"] = genCfg
	}

	if tools, ok := raw["tools"].([]any); ok && len(tools) > 0 {
		var decls []map[string]any
		for _, tAny := range tools {
			tMap, _ := tAny.(map[string]any)
			if tMap["type"] != "function" {
				return nil, shared.NewParamError("tools", "仅支持 type=function 的工具转换")
			}
			fn, _ := tMap["function"].(map[string]any)
			d := map[string]any{
				"name":        fn["name"],
				"description": fn["description"],
			}
			if params, ok := fn["parameters"]; ok {
				d["parameters"] = params
			}
			decls = append(decls, d)
		}
		out["tools"] = []map[string]any{{"functionDeclarations": decls}}
	}
	return json.Marshal(out)
}

func openAIContentToGeminiParts(content any, toolCalls any) ([]map[string]any, error) {
	var parts []map[string]any
	switch c := content.(type) {
	case nil:
	case string:
		if c != "" {
			parts = append(parts, map[string]any{"text": c})
		}
	case []any:
		for _, pAny := range c {
			p, ok := pAny.(map[string]any)
			if !ok {
				return nil, shared.NewParamError("messages.content", "content 分片必须为对象")
			}
			pt, _ := p["type"].(string)
			switch pt {
			case "text":
				if txt, _ := p["text"].(string); txt != "" {
					parts = append(parts, map[string]any{"text": txt})
				}
			case "image_url":
				iu, _ := p["image_url"].(map[string]any)
				u, _ := iu["url"].(string)
				mt, b64, ok := parseDataURI(u)
				if !ok {
					return nil, shared.NewParamError("image_url", "跨协议转换仅支持 data:image/...;base64, 内嵌图片")
				}
				parts = append(parts, map[string]any{
					"inlineData": map[string]any{"mimeType": mt, "data": b64},
				})
			default:
				return nil, shared.NewParamError("messages.content.type", fmt.Sprintf("不支持的内容块类型 %q", pt))
			}
		}
	default:
		return nil, shared.NewParamError("messages.content", "不支持的 content 类型")
	}

	if tcs, ok := toolCalls.([]any); ok {
		for _, tcAny := range tcs {
			tc, _ := tcAny.(map[string]any)
			fn, _ := tc["function"].(map[string]any)
			argsStr, _ := fn["arguments"].(string)
			var argsObj map[string]any
			if argsStr != "" {
				_ = json.Unmarshal([]byte(argsStr), &argsObj)
			}
			if argsObj == nil {
				argsObj = map[string]any{}
			}
			parts = append(parts, map[string]any{
				"functionCall": map[string]any{"name": fn["name"], "args": argsObj},
			})
		}
	}
	return parts, nil
}

func geminiReqToOpenAIChat(payload []byte) ([]byte, error) {
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, shared.NewSafeError(shared.ErrInvalidRequest, "请求体不是合法 JSON")
	}
	for k := range raw {
		if !geminiAllowedFields[k] {
			return nil, shared.NewParamError(k, fmt.Sprintf("Gemini 字段 %q 无法可靠转换为 OpenAI Chat 协议", k))
		}
	}

	var msgs []map[string]any
	sysRaw := raw["systemInstruction"]
	if sysRaw == nil {
		sysRaw = raw["system_instruction"]
	}
	if sysMap, ok := sysRaw.(map[string]any); ok {
		if parts, ok := sysMap["parts"].([]any); ok {
			var sb strings.Builder
			for _, pAny := range parts {
				if p, ok := pAny.(map[string]any); ok {
					if t, ok := p["text"].(string); ok {
						sb.WriteString(t)
					}
				}
			}
			if sb.Len() > 0 {
				msgs = append(msgs, map[string]any{"role": "system", "content": sb.String()})
			}
		}
	}

	contents, _ := raw["contents"].([]any)
	if len(contents) == 0 {
		return nil, shared.NewParamError("contents", "缺少必填字段 contents")
	}
	for _, cAny := range contents {
		cMap, ok := cAny.(map[string]any)
		if !ok {
			return nil, shared.NewParamError("contents", "contents 元素必须为对象")
		}
		role, _ := cMap["role"].(string)
		if role == "model" {
			role = "assistant"
		} else if role == "" {
			role = "user"
		}
		parts, _ := cMap["parts"].([]any)
		var contentParts []map[string]any
		var textOnly strings.Builder
		var toolCalls []map[string]any
		hasNonText := false
		for idx, pAny := range parts {
			p, ok := pAny.(map[string]any)
			if !ok {
				continue
			}
			if txt, ok := p["text"].(string); ok {
				textOnly.WriteString(txt)
				contentParts = append(contentParts, map[string]any{"type": "text", "text": txt})
			} else if inl, ok := p["inlineData"].(map[string]any); ok {
				hasNonText = true
				mt, _ := inl["mimeType"].(string)
				b64, _ := inl["data"].(string)
				contentParts = append(contentParts, map[string]any{
					"type":      "image_url",
					"image_url": map[string]any{"url": fmt.Sprintf("data:%s;base64,%s", mt, b64)},
				})
			} else if fc, ok := p["functionCall"].(map[string]any); ok {
				argsB, _ := json.Marshal(fc["args"])
				toolCalls = append(toolCalls, map[string]any{
					"id":   fmt.Sprintf("call_%d", idx+1),
					"type": "function",
					"function": map[string]any{
						"name":      fc["name"],
						"arguments": string(argsB),
					},
				})
			} else if fr, ok := p["functionResponse"].(map[string]any); ok {
				respB, _ := json.Marshal(fr["response"])
				name, _ := fr["name"].(string)
				msgs = append(msgs, map[string]any{
					"role":         "tool",
					"tool_call_id": name,
					"name":         name,
					"content":      string(respB),
				})
			}
		}
		if len(contentParts) == 0 && len(toolCalls) == 0 {
			continue
		}
		msg := map[string]any{"role": role}
		if hasNonText {
			msg["content"] = contentParts
		} else if textOnly.Len() > 0 {
			msg["content"] = textOnly.String()
		} else {
			msg["content"] = nil
		}
		if len(toolCalls) > 0 {
			msg["tool_calls"] = toolCalls
		}
		msgs = append(msgs, msg)
	}

	out := map[string]any{"messages": msgs}
	genRaw := raw["generationConfig"]
	if genRaw == nil {
		genRaw = raw["generation_config"]
	}
	if gen, ok := genRaw.(map[string]any); ok {
		if v := extractInt64(gen["maxOutputTokens"]); v > 0 {
			out["max_tokens"] = v
		}
		if v, ok := gen["temperature"]; ok {
			out["temperature"] = v
		}
		if v, ok := gen["topP"]; ok {
			out["top_p"] = v
		}
		if v, ok := gen["stopSequences"]; ok {
			out["stop"] = v
		}
	}
	if tools, ok := raw["tools"].([]any); ok && len(tools) > 0 {
		var oaiTools []map[string]any
		for _, tAny := range tools {
			tMap, _ := tAny.(map[string]any)
			if decls, ok := tMap["functionDeclarations"].([]any); ok {
				for _, dAny := range decls {
					d, _ := dAny.(map[string]any)
					fn := map[string]any{"name": d["name"], "description": d["description"]}
					if params, ok := d["parameters"]; ok {
						fn["parameters"] = params
					}
					oaiTools = append(oaiTools, map[string]any{"type": "function", "function": fn})
				}
			}
		}
		if len(oaiTools) > 0 {
			out["tools"] = oaiTools
		}
	}
	return json.Marshal(out)
}

func geminiRespToOpenAIChat(payload []byte) ([]byte, error) {
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, shared.NewSafeError(shared.ErrUpstream, "解析上游响应失败")
	}
	usage := parseGeminiUsage(raw["usageMetadata"])
	var text strings.Builder
	var toolCalls []map[string]any
	finishReason := "stop"

	cands, _ := raw["candidates"].([]any)
	if len(cands) > 0 {
		c0, _ := cands[0].(map[string]any)
		switch fr, _ := c0["finishReason"].(string); fr {
		case "MAX_TOKENS":
			finishReason = "length"
		case "SAFETY", "RECITATION":
			finishReason = "content_filter"
		}
		content, _ := c0["content"].(map[string]any)
		parts, _ := content["parts"].([]any)
		for idx, pAny := range parts {
			p, _ := pAny.(map[string]any)
			if txt, ok := p["text"].(string); ok {
				text.WriteString(txt)
			} else if fc, ok := p["functionCall"].(map[string]any); ok {
				argsB, _ := json.Marshal(fc["args"])
				toolCalls = append(toolCalls, map[string]any{
					"id":   fmt.Sprintf("call_%d", idx+1),
					"type": "function",
					"function": map[string]any{
						"name":      fc["name"],
						"arguments": string(argsB),
					},
				})
				finishReason = "tool_calls"
			}
		}
	}

	msg := map[string]any{"role": "assistant", "content": text.String()}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}
	out := map[string]any{
		"id":      "chatcmpl_gemini",
		"object":  "chat.completion",
		"choices": []map[string]any{{"index": 0, "message": msg, "finish_reason": finishReason}},
		"usage": map[string]any{
			"prompt_tokens":     usage.InputTokens,
			"completion_tokens": usage.OutputTokens,
			"total_tokens":      usage.InputTokens + usage.OutputTokens,
		},
	}
	return json.Marshal(out)
}

func openAIChatRespToGemini(payload []byte) ([]byte, error) {
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, shared.NewSafeError(shared.ErrUpstream, "解析上游响应失败")
	}
	u := parseOpenAIUsage(raw["usage"])
	var parts []map[string]any
	finishReason := "STOP"

	if choices, ok := raw["choices"].([]any); ok && len(choices) > 0 {
		c0, _ := choices[0].(map[string]any)
		switch fr, _ := c0["finish_reason"].(string); fr {
		case "length":
			finishReason = "MAX_TOKENS"
		case "content_filter":
			finishReason = "SAFETY"
		}
		if msg, ok := c0["message"].(map[string]any); ok {
			if txt, ok := msg["content"].(string); ok && txt != "" {
				parts = append(parts, map[string]any{"text": txt})
			}
			if tcs, ok := msg["tool_calls"].([]any); ok {
				for _, tcAny := range tcs {
					tc, _ := tcAny.(map[string]any)
					fn, _ := tc["function"].(map[string]any)
					var argsObj map[string]any
					if argsStr, _ := fn["arguments"].(string); argsStr != "" {
						_ = json.Unmarshal([]byte(argsStr), &argsObj)
					}
					if argsObj == nil {
						argsObj = map[string]any{}
					}
					parts = append(parts, map[string]any{
						"functionCall": map[string]any{"name": fn["name"], "args": argsObj},
					})
				}
			}
		}
	}
	if len(parts) == 0 {
		parts = []map[string]any{{"text": ""}}
	}

	out := map[string]any{
		"candidates": []map[string]any{{
			"content":      map[string]any{"role": "model", "parts": parts},
			"finishReason": finishReason,
			"index":        0,
		}},
		"usageMetadata": map[string]any{
			"promptTokenCount":     u.InputTokens,
			"candidatesTokenCount": u.OutputTokens,
			"totalTokenCount":      u.InputTokens + u.OutputTokens,
		},
	}
	return json.Marshal(out)
}

func parseGeminiUsage(v any) billing.Usage {
	m, ok := v.(map[string]any)
	if !ok {
		return billing.Usage{}
	}
	inTok := extractInt64(m["promptTokenCount"])
	candTok := extractInt64(m["candidatesTokenCount"])
	thoughtTok := extractInt64(m["thoughtsTokenCount"])
	outTok := candTok + thoughtTok
	if outTok == 0 {
		if total := extractInt64(m["totalTokenCount"]); total > inTok {
			outTok = total - inTok
		}
	}
	return billing.Usage{InputTokens: inTok, OutputTokens: outTok}
}

func classifyGeminiSSEEvent(raw map[string]any) (EventClass, billing.Usage) {
	if _, ok := raw["error"]; ok {
		return EventError, billing.Usage{}
	}
	u := parseGeminiUsage(raw["usageMetadata"])
	cands, _ := raw["candidates"].([]any)
	hasText := false
	hasTool := false
	hasMedia := false
	hasFinish := false
	if len(cands) > 0 {
		c0, _ := cands[0].(map[string]any)
		if fr, ok := c0["finishReason"].(string); ok && fr != "" {
			hasFinish = true
		}
		if content, ok := c0["content"].(map[string]any); ok {
			if parts, ok := content["parts"].([]any); ok {
				for _, pAny := range parts {
					p, _ := pAny.(map[string]any)
					if txt, ok := p["text"].(string); ok && txt != "" {
						hasText = true
					}
					if _, ok := p["functionCall"]; ok {
						hasTool = true
					}
					if _, ok := p["inlineData"]; ok {
						hasMedia = true
					}
				}
			}
		}
	}
	switch {
	case hasMedia:
		return EventMediaDelta, u
	case hasTool:
		return EventToolDelta, u
	case hasText:
		return EventContentDelta, u
	case u.InputTokens > 0 || u.OutputTokens > 0:
		return EventUsage, u
	case hasFinish:
		return EventDone, u
	default:
		return EventControl, u
	}
}

func formatGeminiErrorEnvelope(status int, msg string) []byte {
	grpcStatus := "INTERNAL"
	switch status {
	case statusBadRequest:
		grpcStatus = "INVALID_ARGUMENT"
	case statusUnauthorized:
		grpcStatus = "UNAUTHENTICATED"
	case statusPaymentRequired, statusForbidden:
		grpcStatus = "PERMISSION_DENIED"
	case statusNotFound:
		grpcStatus = "NOT_FOUND"
	case statusTooManyRequests, statusOverloaded:
		grpcStatus = "RESOURCE_EXHAUSTED"
	case statusBadGateway, statusServiceUnavailable:
		grpcStatus = "UNAVAILABLE"
	}
	b, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"code":    status,
			"message": msg,
			"status":  grpcStatus,
		},
	})
	return b
}

// StreamTranslator helpers for Gemini SSE <-> OpenAI Chat SSE
func (t *StreamTranslator) geminiToOpenAI(data []byte) [][]byte {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	if _, ok := raw["error"]; ok {
		_, b := FormatErrorEnvelope(KindOpenAIChat, shared.NewSafeError(shared.ErrUpstream, "上游服务暂时不可用，请稍后重试"), t.msgID)
		return [][]byte{[]byte("data: " + string(b) + "\n\n")}
	}
	u := parseGeminiUsage(raw["usageMetadata"])
	if u.InputTokens > 0 {
		t.inTokens = u.InputTokens
	}
	if u.OutputTokens > 0 {
		t.outTokens = u.OutputTokens
	}
	var out [][]byte
	cands, _ := raw["candidates"].([]any)
	var delta map[string]any
	var finishReason any
	if len(cands) > 0 {
		c0, _ := cands[0].(map[string]any)
		if fr, ok := c0["finishReason"].(string); ok && fr != "" {
			switch fr {
			case "MAX_TOKENS":
				finishReason = "length"
			case "SAFETY", "RECITATION":
				finishReason = "content_filter"
			default:
				finishReason = "stop"
			}
			t.finishedGem = true
		}
		delta = map[string]any{}
		if !t.sentRole {
			t.sentRole = true
			delta["role"] = "assistant"
		}
		if content, ok := c0["content"].(map[string]any); ok {
			if parts, ok := content["parts"].([]any); ok {
				var txt strings.Builder
				var tcs []map[string]any
				for idx, pAny := range parts {
					p, _ := pAny.(map[string]any)
					if s, ok := p["text"].(string); ok {
						txt.WriteString(s)
					}
					if fc, ok := p["functionCall"].(map[string]any); ok {
						argsB, _ := json.Marshal(fc["args"])
						tcs = append(tcs, map[string]any{
							"index": idx,
							"id":    fmt.Sprintf("call_%d", idx+1),
							"type":  "function",
							"function": map[string]any{
								"name":      fc["name"],
								"arguments": string(argsB),
							},
						})
						finishReason = "tool_calls"
					}
				}
				if txt.Len() > 0 {
					delta["content"] = txt.String()
				}
				if len(tcs) > 0 {
					delta["tool_calls"] = tcs
				}
			}
		}
	}
	if delta != nil {
		chunk := map[string]any{
			"id":      t.msgID,
			"object":  "chat.completion.chunk",
			"model":   t.model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finishReason}},
		}
		if t.inTokens > 0 || t.outTokens > 0 {
			chunk["usage"] = map[string]any{
				"prompt_tokens":     t.inTokens,
				"completion_tokens": t.outTokens,
				"total_tokens":      t.inTokens + t.outTokens,
			}
		}
		b, _ := json.Marshal(chunk)
		out = append(out, []byte("data: "+string(b)+"\n\n"))
	}
	return out
}

func (t *StreamTranslator) openAIToGemini(data []byte) [][]byte {
	if string(data) == "[DONE]" {
		return nil
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	if _, ok := raw["error"]; ok {
		_, b := FormatErrorEnvelope(KindGeminiGenerate, shared.NewSafeError(shared.ErrUpstream, "上游服务暂时不可用，请稍后重试"), t.msgID)
		return [][]byte{[]byte("data: " + string(b) + "\n\n")}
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
	var parts []map[string]any
	var finishReason string
	if choices, ok := raw["choices"].([]any); ok && len(choices) > 0 {
		c0, _ := choices[0].(map[string]any)
		if fr, ok := c0["finish_reason"].(string); ok && fr != "" {
			switch fr {
			case "length":
				finishReason = "MAX_TOKENS"
			case "content_filter":
				finishReason = "SAFETY"
			default:
				finishReason = "STOP"
			}
		}
		if delta, ok := c0["delta"].(map[string]any); ok {
			if txt, ok := delta["content"].(string); ok && txt != "" {
				parts = append(parts, map[string]any{"text": txt})
			}
		}
	}
	if len(parts) == 0 && finishReason == "" && t.inTokens == 0 && t.outTokens == 0 {
		return nil
	}
	if len(parts) == 0 {
		parts = []map[string]any{{"text": ""}}
	}
	cand := map[string]any{
		"content": map[string]any{"role": "model", "parts": parts},
		"index":   0,
	}
	if finishReason != "" {
		cand["finishReason"] = finishReason
	}
	chunk := map[string]any{"candidates": []map[string]any{cand}}
	if t.inTokens > 0 || t.outTokens > 0 {
		chunk["usageMetadata"] = map[string]any{
			"promptTokenCount":     t.inTokens,
			"candidatesTokenCount": t.outTokens,
			"totalTokenCount":      t.inTokens + t.outTokens,
		}
	}
	b, _ := json.Marshal(chunk)
	return [][]byte{[]byte("data: " + string(b) + "\n\n")}
}
