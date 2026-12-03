package tokenest

import (
	"encoding/json"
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

// noMeta marks a test body that carries no metadata object at all.
var noMeta = struct{}{}

// anthropicBody builds an Anthropic Messages request with the given system prompt, metadata
// (noMeta omits it) and user turns, separated by assistant replies.
func anthropicBody(t *testing.T, system string, metadata any, userTurns ...string) []byte {
	t.Helper()
	var msgs []map[string]any
	for i, u := range userTurns {
		if i > 0 {
			msgs = append(msgs, map[string]any{"role": "assistant", "content": "ok " + fmt.Sprint(i)})
		}
		msgs = append(msgs, map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": u}}})
	}
	req := map[string]any{"model": "virtual/s", "max_tokens": 64, "system": system, "messages": msgs}
	if metadata != noMeta {
		req["metadata"] = metadata
	}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func hintOf(t *testing.T, body []byte) string {
	t.Helper()
	ins, err := New().InspectBody(body)
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	return ins.SessionHint
}

func claudeCodeJSONUserID(t *testing.T, device, session string) string {
	t.Helper()
	b, err := json.Marshal(map[string]string{"device_id": device, "account_uuid": "", "session_id": session})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

func TestSessionHintClaudeCodeUserIDFormats(t *testing.T) {
	device := strings.Repeat("d", 64)
	const sessA = "11111111-1111-4111-8111-111111111111"
	const sessB = "22222222-2222-4222-8222-222222222222"
	formats := map[string]func(session string) string{
		"json": func(s string) string { return claudeCodeJSONUserID(t, device, s) },
		"legacy": func(s string) string {
			return "user_" + device + "_account_33333333-3333-4333-8333-333333333333_session_" + s
		},
		"legacy-empty-account": func(s string) string { return "user_" + device + "_account__session_" + s },
	}
	for name, mk := range formats {
		t.Run(name, func(t *testing.T) {
			first := hintOf(t, anthropicBody(t, "sys-1", map[string]any{"user_id": mk(sessA)}, "hello"))
			if !strings.HasPrefix(first, "ccsess:") || len(first) > 40 {
				t.Fatalf("expected bounded ccsess: hint from the first turn, got %q", first)
			}
			if strings.Contains(first, sessA) || strings.Contains(first, device) {
				t.Fatalf("raw identifiers leaked into hint %q", first)
			}
			// Later turn with a changed system prompt keeps the same hint.
			later := hintOf(t, anthropicBody(t, "sys-2 (volatile)", map[string]any{"user_id": mk(sessA)}, "hello", "more", "again"))
			if later != first {
				t.Fatalf("hint changed across turns/system prompt: first=%q later=%q", first, later)
			}
			// Another session of the same device/user gets a different hint, even with the same opening.
			other := hintOf(t, anthropicBody(t, "sys-1", map[string]any{"user_id": mk(sessB)}, "hello"))
			if other == first || !strings.HasPrefix(other, "ccsess:") {
				t.Fatalf("expected distinct ccsess: hints per session, got A=%q B=%q", first, other)
			}
		})
	}
	// The JSON and legacy encodings of the same session agree: only the session component is hashed.
	j := hintOf(t, anthropicBody(t, "s", map[string]any{"user_id": formats["json"](sessA)}, "x"))
	l := hintOf(t, anthropicBody(t, "s", map[string]any{"user_id": formats["legacy"](sessA)}, "y"))
	if j != l {
		t.Fatalf("expected the session component alone to determine the hint, got json=%q legacy=%q", j, l)
	}
}

func TestSessionHintPlainUserIDUsesFirstUserTurn(t *testing.T) {
	meta := func(uid string) map[string]any { return map[string]any{"user_id": uid} }

	first := hintOf(t, anthropicBody(t, "sys-1", meta("user-42"), "hello there"))
	if !strings.HasPrefix(first, "uturn0:") || len(first) > 40 {
		t.Fatalf("expected bounded uturn0: hint from the first turn, got %q", first)
	}
	if strings.Contains(first, "user-42") {
		t.Fatalf("raw user_id leaked into hint %q", first)
	}
	// Stable across later turns and a changed (volatile) system prompt.
	later := hintOf(t, anthropicBody(t, "sys-2 at 12:01", meta("user-42"), "hello there", "follow-up", "and more"))
	if later != first {
		t.Fatalf("hint changed across turns/system prompt: first=%q later=%q", first, later)
	}
	// Different users with the same opening message do not share a hint.
	if other := hintOf(t, anthropicBody(t, "sys-1", meta("user-43"), "hello there")); other == first {
		t.Fatalf("two users with the same first message must not share a hint, got %q", other)
	}
	// The same user's conversations with different openings do not share a hint.
	if other := hintOf(t, anthropicBody(t, "sys-1", meta("user-42"), "something else")); other == first {
		t.Fatalf("different first messages must not share a hint, got %q", other)
	}
	// Moving bytes across the user_id/first-turn boundary does not collide.
	a := hintOf(t, anthropicBody(t, "s", meta("ab"), "c"))
	b := hintOf(t, anthropicBody(t, "s", meta("a"), "bc"))
	if a == b {
		t.Fatalf("user_id/first-turn boundary is ambiguous: %q", a)
	}

	// Values that merely resemble Claude Code formats are treated as plain user IDs.
	for _, uid := range []string{
		"my_account_x_session_y",              // no user_ prefix
		"user_abc_session_y",                  // no _account_ part
		"user_abc_account_x_session_",         // empty session component
		`{"device_id":"d"}`,                   // JSON without session_id
		`{"device_id":"d","session_id":7}`,    // non-string session_id
		`{"device_id":"d","session_id":"  "}`, // blank session_id
		`{not json`,
	} {
		if h := hintOf(t, anthropicBody(t, "s", meta(uid), "hi")); !strings.HasPrefix(h, "uturn0:") {
			t.Fatalf("user_id %q: expected plain uturn0: hint, got %q", uid, h)
		}
	}
}

func TestSessionHintUserIDDefensiveParsing(t *testing.T) {
	sys := "sys"
	single := func(metadata any) string { return hintOf(t, anthropicBody(t, sys, metadata, "hi")) }
	multi := func(metadata any) string { return hintOf(t, anthropicBody(t, sys, metadata, "hi", "next")) }
	baseSingle, baseMulti := single(noMeta), multi(noMeta)
	if baseSingle != "" || !strings.HasPrefix(baseMulti, "turn0:") {
		t.Fatalf("baseline without metadata changed: single=%q multi=%q", baseSingle, baseMulti)
	}

	// Non-string, empty and blank user_id values are ignored: behaviour matches no metadata.
	for _, uid := range []any{nil, "", "   ", 42, true, []any{"a"}, map[string]any{"session_id": "s"}} {
		md := map[string]any{"user_id": uid}
		if got := single(md); got != baseSingle {
			t.Fatalf("user_id %#v: single-turn hint %q, want %q", uid, got, baseSingle)
		}
		if got := multi(md); got != baseMulti {
			t.Fatalf("user_id %#v: multi-turn hint %q, want %q", uid, got, baseMulti)
		}
	}
	// Metadata without user_id, or that is not an object, is also unchanged.
	for _, md := range []any{map[string]any{}, map[string]any{"other": "x"}, "str", 5} {
		if got := single(md); got != baseSingle {
			t.Fatalf("metadata %#v: single-turn hint %q, want %q", md, got, baseSingle)
		}
		if got := multi(md); got != baseMulti {
			t.Fatalf("metadata %#v: multi-turn hint %q, want %q", md, got, baseMulti)
		}
	}

	// Oversized user_id is never parsed for a session component, but is still a bounded hashed user ID.
	huge := claudeCodeJSONUserID(t, strings.Repeat("d", 4096), "11111111-1111-4111-8111-111111111111")
	if got := single(map[string]any{"user_id": huge}); !strings.HasPrefix(got, "uturn0:") || len(got) > 40 {
		t.Fatalf("expected oversized user_id to give a bounded uturn0: hint, got %q", got)
	}
	hugeLegacy := "user_" + strings.Repeat("d", 4096) + "_account__session_s1"
	if got := single(map[string]any{"user_id": hugeLegacy}); !strings.HasPrefix(got, "uturn0:") || len(got) > 40 {
		t.Fatalf("expected oversized legacy user_id to give a bounded uturn0: hint, got %q", got)
	}

	// A user_id with no text user turn yet (e.g. image-only opening) gives no hint.
	imgOnly := []byte(`{"model":"virtual/s","metadata":{"user_id":"u1"},"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`)
	if got := hintOf(t, imgOnly); got != "" {
		t.Fatalf("expected no hint without a text user turn, got %q", got)
	}
}

func TestSessionHintExplicitKeysOutrankUserID(t *testing.T) {
	ccUID := claudeCodeJSONUserID(t, strings.Repeat("d", 64), "11111111-1111-4111-8111-111111111111")
	for _, uid := range []string{ccUID, "user-42"} {
		// prompt_cache_key wins over metadata entirely.
		withPCK := []byte(`{"model":"virtual/s","prompt_cache_key":"pck-1","metadata":{"user_id":` + jsonString(t, uid) + `},"messages":[{"role":"user","content":"hi"}]}`)
		onlyPCK := []byte(`{"model":"virtual/s","prompt_cache_key":"pck-1","messages":[{"role":"user","content":"hi"}]}`)
		if a, b := hintOf(t, withPCK), hintOf(t, onlyPCK); a != b || !strings.HasPrefix(a, "pck:") {
			t.Fatalf("user_id %q: prompt_cache_key must win, got %q want %q", uid, a, b)
		}
		// metadata.session_id wins over metadata.user_id.
		withSID := []byte(`{"model":"virtual/s","metadata":{"session_id":"sid-1","user_id":` + jsonString(t, uid) + `},"messages":[{"role":"user","content":"hi"}]}`)
		onlySID := []byte(`{"model":"virtual/s","metadata":{"session_id":"sid-1"},"messages":[{"role":"user","content":"hi"}]}`)
		if a, b := hintOf(t, withSID), hintOf(t, onlySID); a != b || !strings.HasPrefix(a, "meta:") {
			t.Fatalf("user_id %q: metadata.session_id must win, got %q want %q", uid, a, b)
		}
	}
	// OpenAI requests without metadata are unaffected (top-level `user` is not used).
	oai := []byte(`{"model":"virtual/s","user":"user-42","messages":[{"role":"user","content":"hi"}]}`)
	if got := hintOf(t, oai); got != "" {
		t.Fatalf("expected OpenAI top-level user to be ignored, got %q", got)
	}
}

func jsonString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}
