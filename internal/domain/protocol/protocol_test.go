package protocol

import (
	"encoding/json"
	"testing"
)

func TestOpenAIChatToAnthropicAndBack(t *testing.T) {
	conv := NewConverter()
	oaiReq := []byte(`{
		"model": "claude-sonnet-4-5",
		"max_tokens": 128,
		"temperature": 0.5,
		"messages": [
			{"role": "system", "content": "You are concise."},
			{"role": "user", "content": "hi"}
		]
	}`)
	anthBytes, err := conv.Convert(KindOpenAIChat, KindAnthropicMessages, oaiReq)
	if err != nil {
		t.Fatalf("oai->anth failed: %v", err)
	}
	var anth map[string]any
	if err := json.Unmarshal(anthBytes, &anth); err != nil {
		t.Fatal(err)
	}
	if anth["system"] != "You are concise." || anth["max_tokens"] != float64(128) {
		t.Fatalf("unexpected converted anthropic request: %s", anthBytes)
	}

	backBytes, err := conv.Convert(KindAnthropicMessages, KindOpenAIChat, anthBytes)
	if err != nil {
		t.Fatalf("anth->oai failed: %v", err)
	}
	var back map[string]any
	_ = json.Unmarshal(backBytes, &back)
	msgs, _ := back["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages back, got %s", backBytes)
	}
}

func TestUnconvertibleFieldsExplicitlyRejected(t *testing.T) {
	conv := NewConverter()
	// n=2 cannot convert losslessly to Anthropic
	if _, err := conv.Convert(KindOpenAIChat, KindAnthropicMessages, []byte(`{"model":"m","n":2,"messages":[]}`)); err == nil {
		t.Fatal("expected error for unsupported OpenAI field 'n'")
	}
	// thinking cannot convert losslessly to OpenAI Chat
	if _, err := conv.Convert(KindAnthropicMessages, KindOpenAIChat, []byte(`{"model":"m","thinking":{"type":"enabled"},"messages":[]}`)); err == nil {
		t.Fatal("expected error for unsupported Anthropic field 'thinking'")
	}
	// Responses is strictly pass-through only
	if _, err := conv.Convert(KindOpenAIResponses, KindAnthropicMessages, []byte(`{"model":"m","input":"hi"}`)); err == nil {
		t.Fatal("expected error for cross-protocol Responses conversion")
	}
}

func TestStreamTranslatorBidirectional(t *testing.T) {
	// Anthropic SSE -> OpenAI Chat SSE
	tr1 := NewStreamTranslator(KindAnthropicMessages, KindOpenAIChat, "claude-test", "req-1")
	c1 := tr1.Translate("message_start", []byte(`{"type":"message_start","message":{"id":"msg_1","model":"claude-test","usage":{"input_tokens":7}}}`), nil)
	c2 := tr1.Translate("content_block_delta", []byte(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"Hello"}}`), nil)
	c3 := tr1.Translate("message_delta", []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`), nil)
	c4 := tr1.Translate("message_stop", []byte(`{"type":"message_stop"}`), nil)
	if len(c1) == 0 || len(c2) == 0 || len(c3) == 0 || string(c4[0]) != "data: [DONE]\n\n" {
		t.Fatalf("unexpected anth->oai SSE chunks: c1=%q c2=%q c3=%q c4=%q", c1, c2, c3, c4)
	}

	// OpenAI Chat SSE -> Anthropic SSE
	tr2 := NewStreamTranslator(KindOpenAIChat, KindAnthropicMessages, "gpt-test", "req-2")
	o1 := tr2.Translate("", []byte(`{"id":"chat_1","model":"gpt-test","choices":[{"index":0,"delta":{"content":"Hi"}}]}`), nil)
	o2 := tr2.Translate("", []byte(`{"id":"chat_1","model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`), nil)
	o3 := tr2.Translate("", []byte(`[DONE]`), nil)
	if len(o1) < 2 || len(o3) < 2 {
		t.Fatalf("unexpected oai->anth SSE events: o1=%d o2=%d o3=%d", len(o1), len(o2), len(o3))
	}
}

func TestGeminiAndEmbeddingsProtocols(t *testing.T) {
	m, st, ok := ExtractGeminiPathModelAndStream("gemini-2.5-flash:streamGenerateContent")
	if !ok || m != "gemini-2.5-flash" || !st {
		t.Fatalf("failed parsing Gemini action path: m=%s st=%v ok=%v", m, st, ok)
	}

	conv := NewConverter()
	// OpenAI Chat <-> Gemini request/response conversion
	oaiReq := []byte(`{"model":"gemini-2.5-flash","max_tokens":64,"messages":[{"role":"system","content":"Be brief"},{"role":"user","content":"hello"}]}`)
	gemReq, err := conv.Convert(KindOpenAIChat, KindGeminiGenerate, oaiReq)
	if err != nil {
		t.Fatalf("oai->gemini req failed: %v", err)
	}
	backOAI, err := conv.Convert(KindGeminiGenerate, KindOpenAIChat, gemReq)
	if err != nil {
		t.Fatalf("gemini->oai req failed: %v", err)
	}
	var mBack map[string]any
	_ = json.Unmarshal(backOAI, &mBack)
	if msgs, _ := mBack["messages"].([]any); len(msgs) != 2 {
		t.Fatalf("expected 2 messages round-trip, got %s", backOAI)
	}

	// Gemini response -> Anthropic response
	gemResp := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"hi there"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"thoughtsTokenCount":3}}`)
	u, uOk := ExtractUsage(KindGeminiGenerate, gemResp)
	if !uOk || u.InputTokens != 12 || u.OutputTokens != 8 {
		t.Fatalf("unexpected Gemini usage: %+v ok=%v", u, uOk)
	}
	anthResp, err := conv.ConvertResponse(KindGeminiGenerate, KindAnthropicMessages, gemResp)
	if err != nil {
		t.Fatalf("gemini->anthropic resp failed: %v", err)
	}
	if len(anthResp) == 0 {
		t.Fatal("empty converted anthropic response")
	}

	// StreamTranslator Gemini SSE -> Anthropic SSE + Flush
	tr := NewStreamTranslator(KindGeminiGenerate, KindAnthropicMessages, "gemini-2.5-flash", "req-g1")
	ev1 := tr.Translate("", []byte(`{"candidates":[{"content":{"parts":[{"text":"Hi"}]}}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":1}}`), nil)
	ev2 := tr.Translate("", []byte(`{"candidates":[{"content":{"parts":[{"text":"!"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":2}}`), nil)
	evFlush := tr.Flush()
	if len(ev1) == 0 || len(ev2) == 0 || len(evFlush) == 0 {
		t.Fatalf("expected Gemini->Anthropic SSE translation chunks, got %d/%d/%d", len(ev1), len(ev2), len(evFlush))
	}

	// Embeddings metadata & usage
	emMeta, err := ExtractMetadata(KindOpenAIEmbeddings, []byte(`{"model":"text-embedding-3-small","input":"hello"}`))
	if err != nil || emMeta.Model != "text-embedding-3-small" {
		t.Fatalf("embeddings meta failed: %+v err=%v", emMeta, err)
	}
	emUsage, ok := ExtractUsage(KindOpenAIEmbeddings, []byte(`{"object":"list","usage":{"prompt_tokens":9,"total_tokens":9}}`))
	if !ok || emUsage.InputTokens != 9 || emUsage.OutputTokens != 0 {
		t.Fatalf("embeddings usage failed: %+v ok=%v", emUsage, ok)
	}
}

