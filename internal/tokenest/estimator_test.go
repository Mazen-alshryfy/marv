package tokenest

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestInspectBodyMultimodalAndTools(t *testing.T) {
	est := New()
	body := []byte(`{
		"model": "virtual/coder",
		"stream": true,
		"max_tokens": 1024,
		"tools": [{"type":"function","function":{"name":"get_weather","parameters":{"type":"object"}}}],
		"response_format": {"type":"json_schema","json_schema":{"name":"out"}},
		"messages": [
			{"role":"user","content":[
				{"type":"text","text":"What is in this screenshot?"},
				{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}
			]}
		]
	}`)

	ins, err := est.InspectBody(body)
	if err != nil {
		t.Fatalf("InspectBody: %v", err)
	}
	if ins.Model != "virtual/coder" || !ins.Stream {
		t.Fatalf("unexpected model/stream: %+v", ins)
	}
	if !ins.Capabilities.HasImages || !ins.Capabilities.HasTools || !ins.Capabilities.HasStructuredOutput {
		t.Fatalf("expected images+tools+structured_output detected, got %+v", ins.Capabilities)
	}
	if ins.Capabilities.EstimatedInputTokens < defaultImageTokenBudget {
		t.Fatalf("expected image token budget included, got %d", ins.Capabilities.EstimatedInputTokens)
	}
	if ins.Capabilities.RequestedMaxOutput != 1024 {
		t.Fatalf("expected max_output=1024, got %d", ins.Capabilities.RequestedMaxOutput)
	}
	if strings.Contains(ins.ClassifierExcerpt, "AAAA") || !strings.Contains(ins.ClassifierExcerpt, "images=1") {
		t.Fatalf("unexpected classifier excerpt: %q", ins.ClassifierExcerpt)
	}
}

func TestInspectBodyAgenticToolTrafficAndNestedImages(t *testing.T) {
	est := New()
	bigPayload := strings.Repeat("func handleRequest(ctx context.Context) error { return nil }\n", 8000)

	// 1. Anthropic tool_use + tool_result (including nested screenshot image in tool_result).
	anthropicBody := []byte(fmt.Sprintf(`{
		"model": "anthropic/claude-opus-5-5",
		"max_tokens": 4096.0,
		"messages": [
			{"role": "assistant", "content": [
				{"type": "tool_use", "id": "tu_1", "name": "read_file", "input": {"path": "main.go", "note": %q}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "tu_1", "content": [
					{"type": "text", "text": %q},
					{"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": "%s"}}
				]}
			]}
		]
	}`, bigPayload[:10000], bigPayload, strings.Repeat("A", 5000)))

	ins, err := est.InspectBody(anthropicBody)
	if err != nil {
		t.Fatalf("InspectBody Anthropic float max_tokens + tool_result: %v", err)
	}
	if ins.Capabilities.RequestedMaxOutput != 4096 {
		t.Fatalf("expected tolerant float max_tokens=4096, got %d", ins.Capabilities.RequestedMaxOutput)
	}
	if !ins.Capabilities.HasImages {
		t.Fatalf("expected nested image inside tool_result to set HasImages=true")
	}
	if ins.Capabilities.EstimatedInputTokens < 50000 {
		t.Fatalf("expected large Anthropic tool_use/tool_result payload to estimate >50k tokens, got %d", ins.Capabilities.EstimatedInputTokens)
	}

	// 2. OpenAI assistant tool_calls with content: null.
	openAIBody := []byte(fmt.Sprintf(`{
		"model": "virtual/coder",
		"messages": [
			{"role": "assistant", "content": null, "tool_calls": [
				{"id": "call_1", "type": "function", "function": {"name": "write_file", "arguments": %q}}
			]}
		]
	}`, bigPayload))

	ins2, err := est.InspectBody(openAIBody)
	if err != nil {
		t.Fatalf("InspectBody OpenAI tool_calls: %v", err)
	}
	if ins2.Capabilities.EstimatedInputTokens < 50000 {
		t.Fatalf("expected large OpenAI tool_calls payload to estimate >50k tokens, got %d", ins2.Capabilities.EstimatedInputTokens)
	}
}

func TestTruncateMiddlePreservesUTF8(t *testing.T) {
	multi := strings.Repeat("日本語🚀", 200)
	got := truncateMiddle(multi, 50)
	if !utf8.ValidString(got) {
		t.Fatalf("truncateMiddle produced invalid UTF-8: %q", got)
	}
	if !strings.Contains(got, "...[truncated]...") {
		t.Fatalf("expected truncation marker, got %q", got)
	}
}

func TestSessionHintHashingAndMultiTurnGuard(t *testing.T) {
	est := New()

	// 1. Single-turn user prompt MUST NOT emit a turn0: hint (avoids accidental pin sharing on "hi").
	single := []byte(`{"model":"virtual/s","messages":[{"role":"user","content":"hi"}]}`)
	ins1, err := est.InspectBody(single)
	if err != nil {
		t.Fatalf("inspect single: %v", err)
	}
	if ins1.SessionHint != "" {
		t.Fatalf("expected empty SessionHint on single-turn prompt without explicit key, got %q", ins1.SessionHint)
	}

	// 2. Multi-turn (>=2 user turns) emits bounded turn0: hash that differentiates system prompts!
	multiA := []byte(`{"model":"virtual/s","system":"sys-A","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok"},{"role":"user","content":"next"}]}`)
	multiB := []byte(`{"model":"virtual/s","system":"sys-B","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok"},{"role":"user","content":"next"}]}`)
	insA, _ := est.InspectBody(multiA)
	insB, _ := est.InspectBody(multiB)
	if !strings.HasPrefix(insA.SessionHint, "turn0:") || insA.SessionHint == insB.SessionHint {
		t.Fatalf("expected distinct turn0: hashes when system prompt differs, got A=%q B=%q", insA.SessionHint, insB.SessionHint)
	}

	// 3. Large prompt_cache_key and metadata.session_id MUST be hashed to bounded fixed-size hints!
	bigKey := strings.Repeat("X", 4096)
	insPCK, _ := est.InspectBody([]byte(`{"model":"virtual/s","prompt_cache_key":"` + bigKey + `","messages":[]}`))
	if !strings.HasPrefix(insPCK.SessionHint, "pck:") || len(insPCK.SessionHint) > 40 {
		t.Fatalf("expected bounded hashed pck: hint, got len=%d (%q)", len(insPCK.SessionHint), insPCK.SessionHint)
	}
	insMeta, _ := est.InspectBody([]byte(`{"model":"virtual/s","metadata":{"session_id":"` + bigKey + `"},"messages":[]}`))
	if !strings.HasPrefix(insMeta.SessionHint, "meta:") || len(insMeta.SessionHint) > 40 {
		t.Fatalf("expected bounded hashed meta: hint, got len=%d (%q)", len(insMeta.SessionHint), insMeta.SessionHint)
	}
}
