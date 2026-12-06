package proxy

import (
	"bytes"
	"encoding/json"

	"github.com/mwpastore/marv/internal/dialect"
	"github.com/mwpastore/marv/internal/telemetry"
)

// Token usage for marv_tokens_total is read from what the upstream already reports and
// never estimated:
//   - non-streaming: the top-level `usage` of the upstream's 2xx body (before any
//     cross-dialect translation), read after the response has been written downstream;
//   - translated streams: the usage the StreamTranslator already tracks for its own
//     usage frames, so nothing is parsed twice;
//   - passthrough streams: `usage` objects in upstream SSE data lines (`usage` of an
//     OpenAI chunk or Anthropic message_delta, `message.usage` of Anthropic's
//     message_start, `response.usage` of the Responses API's terminal events). A line is
//     only parsed if it contains the bytes `"usage"`, and only after the event it belongs
//     to has been flushed downstream, so the stream is never delayed or buffered beyond
//     the one event already in hand.
//
// All three dialects report cumulative counts, so a later report replaces an earlier one
// field by field. Only token counts are kept; no other body content is retained.

// usageFields is the union of the usage shapes of OpenAI Chat Completions
// (prompt_tokens/completion_tokens), OpenAI Responses (input_tokens/output_tokens) and
// Anthropic Messages (input_tokens/output_tokens plus cache counts).
type usageFields struct {
	PromptTokens             *int64 `json:"prompt_tokens"`
	CompletionTokens         *int64 `json:"completion_tokens"`
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
}

func (u *usageFields) merge(o *usageFields) {
	set := func(dst **int64, src *int64) {
		if src != nil {
			*dst = src
		}
	}
	set(&u.PromptTokens, o.PromptTokens)
	set(&u.CompletionTokens, o.CompletionTokens)
	set(&u.InputTokens, o.InputTokens)
	set(&u.OutputTokens, o.OutputTokens)
	set(&u.CacheCreationInputTokens, o.CacheCreationInputTokens)
	set(&u.CacheReadInputTokens, o.CacheReadInputTokens)
}

// tokenUsage converts the merged fields, or returns nil when no token count was reported.
func (u *usageFields) tokenUsage() *telemetry.TokenUsage {
	val := func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	}
	var out telemetry.TokenUsage
	seen := false
	switch {
	case u.PromptTokens != nil:
		out.InputTokens, seen = *u.PromptTokens, true
	case u.InputTokens != nil || u.CacheCreationInputTokens != nil || u.CacheReadInputTokens != nil:
		// Anthropic's input_tokens excludes the cache counts; the Responses API's
		// includes cached tokens and has no cache_* fields, so the sum is right for both.
		out.InputTokens, seen = val(u.InputTokens)+val(u.CacheCreationInputTokens)+val(u.CacheReadInputTokens), true
	}
	switch {
	case u.CompletionTokens != nil:
		out.OutputTokens, seen = *u.CompletionTokens, true
	case u.OutputTokens != nil:
		out.OutputTokens, seen = *u.OutputTokens, true
	}
	if !seen {
		return nil
	}
	return &out
}

// usageEnvelope locates a usage object at the places the three dialects put one.
type usageEnvelope struct {
	Usage    json.RawMessage `json:"usage"`
	Message  json.RawMessage `json:"message"`  // Anthropic message_start
	Response json.RawMessage `json:"response"` // Responses API response.* events
}

var usageKey = []byte(`"usage"`)

// observeUsageJSON merges any usage reported in one JSON object into acc. It reports
// whether a usage object was found. Malformed or unexpected shapes are ignored.
func observeUsageJSON(acc *usageFields, payload []byte) bool {
	if !bytes.Contains(payload, usageKey) {
		return false
	}
	var env usageEnvelope
	if json.Unmarshal(payload, &env) != nil {
		return false
	}
	found := mergeUsageObject(acc, env.Usage)
	for _, nested := range []json.RawMessage{env.Message, env.Response} {
		if len(nested) == 0 || nested[0] != '{' {
			continue
		}
		var inner struct {
			Usage json.RawMessage `json:"usage"`
		}
		if json.Unmarshal(nested, &inner) == nil && mergeUsageObject(acc, inner.Usage) {
			found = true
		}
	}
	return found
}

func mergeUsageObject(acc *usageFields, raw json.RawMessage) bool {
	if len(raw) == 0 || raw[0] != '{' {
		return false
	}
	var u usageFields
	if json.Unmarshal(raw, &u) != nil {
		return false
	}
	acc.merge(&u)
	return true
}

// bodyTokenUsage returns the usage in a non-streaming upstream body, or nil when the
// response is not 2xx or reports none.
func bodyTokenUsage(status int, body []byte) *telemetry.TokenUsage {
	if status < 200 || status >= 300 {
		return nil
	}
	var acc usageFields
	if !observeUsageJSON(&acc, bytes.TrimSpace(body)) {
		return nil
	}
	return acc.tokenUsage()
}

// translatorTokenUsage returns the usage a stream translator tracked, or nil.
func translatorTokenUsage(tr dialect.StreamTranslator) *telemetry.TokenUsage {
	in, out, ok := tr.Usage()
	if !ok {
		return nil
	}
	return &telemetry.TokenUsage{InputTokens: int64(in), OutputTokens: int64(out)}
}

// sseUsageTracker collects usage from a passthrough SSE stream. note is called with each
// upstream line before it is forwarded and only keeps a reference to `data:` lines that
// mention usage; drain parses them once the caller has flushed the event downstream.
type sseUsageTracker struct {
	pending [][]byte
	acc     usageFields
	// state, when set, is shown every line too (see responsesStateObserver).
	state *responsesStateObserver
}

func (t *sseUsageTracker) note(line []byte) {
	if t == nil {
		return
	}
	t.state.noteLine(line)
	if !bytes.Contains(line, usageKey) {
		return
	}
	trimmed := bytes.TrimSpace(line)
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return
	}
	if len(t.pending) >= maxPendingUsageLines {
		// An upstream that never ends its events: parse now rather than hold more lines.
		t.drain()
	}
	t.pending = append(t.pending, trimmed)
}

// maxPendingUsageLines bounds what note holds between flushes. A well-formed event has
// one data line; this only matters for an upstream that never sends an event boundary.
const maxPendingUsageLines = 4

func (t *sseUsageTracker) drain() {
	if t == nil || len(t.pending) == 0 {
		return
	}
	for i, line := range t.pending {
		observeUsageJSON(&t.acc, bytes.TrimSpace(line[len("data:"):]))
		t.pending[i] = nil
	}
	t.pending = t.pending[:0]
}

// result drains anything pending and returns the stream's usage, or nil when the
// upstream reported none.
func (t *sseUsageTracker) result() *telemetry.TokenUsage {
	if t == nil {
		return nil
	}
	t.drain()
	return t.acc.tokenUsage()
}
