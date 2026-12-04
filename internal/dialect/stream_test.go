package dialect

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

type parsedSSEEvent struct {
	Event string
	Data  string
}

func runStreamFixture(t *testing.T, upstreamDialect, clientDialect, responseModel, inputSSE string) (events []parsedSSEEvent, contentEventCount int) {
	t.Helper()
	events, contentEventCount, err := runStreamFixtureErr(t, upstreamDialect, clientDialect, responseModel, inputSSE, true)
	if err != nil {
		t.Fatalf("stream translation failed: %v (events %+v)", err, events)
	}
	return events, contentEventCount
}

// runStreamFixtureErr drives a translator the way the proxy does after commit: frames that
// come with an error (in-band upstream error, truncation) are still written, and the
// stream stops at the first error, which is returned.
func runStreamFixtureErr(t *testing.T, upstreamDialect, clientDialect, responseModel, inputSSE string, includeUsage bool) (events []parsedSSEEvent, contentEventCount int, streamErr error) {
	t.Helper()
	tr, err := NewStreamTranslator(upstreamDialect, clientDialect, responseModel, includeUsage)
	if err != nil {
		t.Fatalf("NewStreamTranslator: %v", err)
	}
	sr := NewSSEReader(bufio.NewReader(strings.NewReader(inputSSE)), 1024*1024)
	var out bytes.Buffer
	for streamErr == nil {
		evName, data, rErr := sr.Next()
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			t.Fatalf("SSEReader.Next: %v", rErr)
		}
		frames, hasContent, fErr := tr.Feed(evName, data)
		if hasContent {
			contentEventCount++
		}
		for _, f := range frames {
			out.Write(f)
		}
		streamErr = fErr
	}
	if streamErr == nil {
		finFrames, err := tr.Finish()
		for _, f := range finFrames {
			out.Write(f)
		}
		streamErr = err
		// Verify Finish is idempotent.
		if extra, err := tr.Finish(); err != nil || len(extra) != 0 {
			t.Fatalf("expected idempotent Finish, got %d frames, err=%v", len(extra), err)
		}
	}

	outReader := NewSSEReader(bufio.NewReader(&out), 1024*1024)
	for {
		evName, data, rErr := outReader.Next()
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			t.Fatalf("parse output SSE: %v", rErr)
		}
		events = append(events, parsedSSEEvent{Event: evName, Data: string(data)})
	}
	return events, contentEventCount, streamErr
}

func TestStreamOpenAIToAnthropicThinkingTextAndInterleavedTools(t *testing.T) {
	// Golden OpenAI SSE fixture featuring:
	// - Leading OpenRouter comment keepalive (must be ignored)
	// - Role-only opening chunk (hasContent=false)
	// - Thinking deltas (reasoning_content)
	// - Text deltas (content)
	// - Two parallel tool calls with INTERLEAVED argument chunks (index 0, 1, 0, 1)
	// - finish_reason chunk followed by separate usage-only chunk before [DONE]
	input := strings.Join([]string{
		": OPENROUTER PROCESSING",
		"",
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"qwen3.8","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"qwen3.8","choices":[{"index":0,"delta":{"reasoning_content":"Step 1. "},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"qwen3.8","choices":[{"index":0,"delta":{"reasoning_content":"Step 2."},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"qwen3.8","choices":[{"index":0,"delta":{"content":"Running "},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"qwen3.8","choices":[{"index":0,"delta":{"content":"tools."},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"qwen3.8","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read","arguments":"{\"p\":"}}]},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"qwen3.8","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"list","arguments":"{\"d\":"}}]},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"qwen3.8","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.go\"}"}}]},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"qwen3.8","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"/tmp\"}"}}]},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"qwen3.8","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		"",
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"qwen3.8","choices":[],"usage":{"prompt_tokens":150,"completion_tokens":42,"total_tokens":192,"prompt_tokens_details":{"cached_tokens":50}}}`,
		"",
		`data: [DONE]`,
		"",
	}, "\n")

	events, contentCount := runStreamFixture(t, OpenAI, Anthropic, "virtual/coder", input)
	if contentCount != 8 {
		t.Fatalf("expected 8 content-bearing chunks (2 thinking + 2 text + 4 tool), got %d", contentCount)
	}

	// Reconstruct the Anthropic message exactly as an Anthropic SDK does, asserting strict
	// event order and block lifecycle invariants.
	var (
		gotModel        string
		gotStopReason   string
		gotOutputTokens int
		gotInputTokens  int
		gotCachedTokens int
		sawStart        bool
		sawStop         bool
	)
	type blockState struct {
		typ    string
		id     string
		name   string
		buf    strings.Builder
		closed bool
	}
	blocks := map[int]*blockState{}
	var eventSeq []string

	for _, ev := range events {
		eventSeq = append(eventSeq, ev.Event)
		var payload map[string]any
		if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
			t.Fatalf("invalid JSON in event %q: %v (%s)", ev.Event, err, ev.Data)
		}
		if payload["type"] != ev.Event {
			t.Fatalf("event name %q != payload type %v", ev.Event, payload["type"])
		}

		switch ev.Event {
		case "message_start":
			if sawStart {
				t.Fatalf("duplicate message_start")
			}
			sawStart = true
			msg := payload["message"].(map[string]any)
			gotModel = msg["model"].(string)
		case "content_block_start":
			if !sawStart {
				t.Fatalf("content_block_start before message_start")
			}
			idx := int(payload["index"].(float64))
			// Anthropic streams blocks strictly one after another: a new block may only
			// start once every earlier block has been stopped.
			for openIdx, open := range blocks {
				if !open.closed {
					t.Fatalf("content_block_start %d while block %d is still open; seq=%v", idx, openIdx, eventSeq)
				}
			}
			cb := payload["content_block"].(map[string]any)
			bs := &blockState{typ: cb["type"].(string)}
			if id, ok := cb["id"].(string); ok {
				bs.id = id
			}
			if name, ok := cb["name"].(string); ok {
				bs.name = name
			}
			blocks[idx] = bs
		case "content_block_delta":
			idx := int(payload["index"].(float64))
			bs := blocks[idx]
			if bs == nil || bs.closed {
				t.Fatalf("delta for missing/closed block %d", idx)
			}
			delta := payload["delta"].(map[string]any)
			switch delta["type"].(string) {
			case "thinking_delta":
				bs.buf.WriteString(delta["thinking"].(string))
			case "text_delta":
				bs.buf.WriteString(delta["text"].(string))
			case "input_json_delta":
				bs.buf.WriteString(delta["partial_json"].(string))
			default:
				t.Fatalf("unexpected delta type %v", delta["type"])
			}
		case "content_block_stop":
			idx := int(payload["index"].(float64))
			bs := blocks[idx]
			if bs == nil || bs.closed {
				t.Fatalf("stop for missing/already-closed block %d", idx)
			}
			bs.closed = true
		case "message_delta":
			for idx, bs := range blocks {
				if !bs.closed {
					t.Fatalf("block %d still open at message_delta", idx)
				}
			}
			delta := payload["delta"].(map[string]any)
			gotStopReason = delta["stop_reason"].(string)
			usage := payload["usage"].(map[string]any)
			gotOutputTokens = int(usage["output_tokens"].(float64))
			gotInputTokens = int(usage["input_tokens"].(float64))
			gotCachedTokens = int(usage["cache_read_input_tokens"].(float64))
		case "message_stop":
			sawStop = true
		}
	}

	if !sawStart || !sawStop {
		t.Fatalf("missing message_start (%v) or message_stop (%v); seq=%v", sawStart, sawStop, eventSeq)
	}
	if gotModel != "virtual/coder" {
		t.Fatalf("expected requested model virtual/coder, got %q", gotModel)
	}
	if gotStopReason != "tool_use" || gotInputTokens != 100 || gotCachedTokens != 50 || gotOutputTokens != 42 {
		t.Fatalf("unexpected terminal metadata: stop=%q in=%d cached=%d out=%d", gotStopReason, gotInputTokens, gotCachedTokens, gotOutputTokens)
	}
	// Reasoning is not forwarded as (unsigned) thinking blocks; see openAIToAnthropicStream.
	if len(blocks) != 3 {
		t.Fatalf("expected 3 blocks (text, tool_a, tool_b), got %d", len(blocks))
	}
	if blocks[0].typ != "text" || blocks[0].buf.String() != "Running tools." {
		t.Fatalf("unexpected block 0: %+v", blocks[0])
	}
	if blocks[1].typ != "tool_use" || blocks[1].id != "call_a" || blocks[1].name != "read" || blocks[1].buf.String() != `{"p":"a.go"}` {
		t.Fatalf("unexpected block 1: %+v", blocks[1])
	}
	if blocks[2].typ != "tool_use" || blocks[2].id != "call_b" || blocks[2].name != "list" || blocks[2].buf.String() != `{"d":"/tmp"}` {
		t.Fatalf("unexpected block 2: %+v", blocks[2])
	}
}

func TestStreamAnthropicToOpenAIThinkingTextAndParallelTools(t *testing.T) {
	// Golden Anthropic SSE fixture with:
	// - message_start + ping (neither counts as content TTFT)
	// - thinking block (index 0) + signature_delta (ignored)
	// - text block (index 1)
	// - TWO tool_use blocks (Anthropic indices 2 and 3 -> must remap to OpenAI tool indices 0 and 1!)
	// - message_delta (stop_reason + usage) + message_stop
	input := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_99","type":"message","role":"assistant","content":[],"model":"claude-opus-5-5","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":80,"cache_read_input_tokens":20,"output_tokens":0}}}`,
		"",
		"event: ping",
		`data: {"type":"ping"}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Hmm..."}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"abc123"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hi "}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"there"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":1}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"alpha","input":{}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"x\":1}"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":2}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_2","name":"beta","input":{}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"y\":2}"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":3}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":35}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")

	events, contentCount := runStreamFixture(t, Anthropic, OpenAI, "virtual/coder", input)
	// Content events: 1 thinking_delta + 2 text_delta + 2 tool_use starts + 2 input_json_delta = 7
	if contentCount != 7 {
		t.Fatalf("expected 7 content-bearing events, got %d", contentCount)
	}
	if len(events) == 0 || events[len(events)-1].Data != "[DONE]" {
		t.Fatalf("expected stream to end with [DONE], got %+v", events)
	}

	var (
		gotRole      string
		reasoningBuf strings.Builder
		textBuf      strings.Builder
		finishReason string
		gotUsage     *openAIUsage
	)
	type accTool struct {
		id   string
		name string
		args strings.Builder
	}
	tools := map[int]*accTool{}

	for _, ev := range events[:len(events)-1] {
		var chunk openAIStreamChunk
		if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
			t.Fatalf("unmarshal openai chunk: %v (%s)", err, ev.Data)
		}
		if chunk.Model != "virtual/coder" {
			t.Fatalf("expected requested model virtual/coder, got %q", chunk.Model)
		}
		// OpenAI contract (stream_options.include_usage): usage arrives in its own chunk with
		// empty choices, after the finish chunk; no other chunk carries it.
		if len(chunk.Choices) == 0 {
			if chunk.Usage == nil || finishReason == "" {
				t.Fatalf("empty-choices chunk must carry usage and follow the finish chunk: %s", ev.Data)
			}
			gotUsage = chunk.Usage
			continue
		}
		if chunk.Usage != nil {
			t.Fatalf("usage must not ride on a choice chunk: %s", ev.Data)
		}
		if len(chunk.Choices) != 1 {
			t.Fatalf("expected 1 choice in every chunk, got %d", len(chunk.Choices))
		}
		ch := chunk.Choices[0]
		if ch.Delta.Role != "" {
			gotRole = ch.Delta.Role
		}
		reasoningBuf.WriteString(ch.Delta.ReasoningContent)
		textBuf.WriteString(ch.Delta.Content)
		for _, tc := range ch.Delta.ToolCalls {
			if tc.Index == nil {
				t.Fatalf("expected explicit tool_call index in chunk %s", ev.Data)
			}
			at := tools[*tc.Index]
			if at == nil {
				at = &accTool{}
				tools[*tc.Index] = at
			}
			if tc.ID != "" {
				at.id = tc.ID
			}
			if tc.Function.Name != "" {
				at.name = tc.Function.Name
			}
			at.args.WriteString(tc.Function.Arguments)
		}
		if ch.FinishReason != nil {
			finishReason = *ch.FinishReason
		}
	}

	if gotRole != "assistant" || reasoningBuf.String() != "Hmm..." || textBuf.String() != "Hi there" || finishReason != "tool_calls" {
		t.Fatalf("unexpected accumulated stream: role=%q reasoning=%q text=%q finish=%q", gotRole, reasoningBuf.String(), textBuf.String(), finishReason)
	}
	// Crucial invariant: OpenAI tool_call indices MUST be 0 and 1, NOT Anthropic's block indices 2 and 3.
	if len(tools) != 2 || tools[0] == nil || tools[1] == nil {
		t.Fatalf("expected OpenAI tool indices 0 and 1, got keys %+v", tools)
	}
	if tools[0].id != "toolu_1" || tools[0].name != "alpha" || tools[0].args.String() != `{"x":1}` {
		t.Fatalf("unexpected tool 0: %+v", tools[0])
	}
	if tools[1].id != "toolu_2" || tools[1].name != "beta" || tools[1].args.String() != `{"y":2}` {
		t.Fatalf("unexpected tool 1: %+v", tools[1])
	}
	if gotUsage == nil || gotUsage.PromptTokens != 100 || gotUsage.CompletionTokens != 35 || gotUsage.TotalTokens != 135 ||
		gotUsage.PromptTokensDetails == nil || gotUsage.PromptTokensDetails.CachedTokens != 20 {
		t.Fatalf("unexpected stream usage: %+v", gotUsage)
	}
}

func TestStreamMidStreamErrorsAndEOFFinish(t *testing.T) {
	// OpenAI stream ends cleanly at EOF without [DONE] -> Finish still emits message_delta + message_stop.
	oaiNoDone := `data: {"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\n"
	events, _ := runStreamFixture(t, OpenAI, Anthropic, "", oaiNoDone)
	if len(events) == 0 || events[len(events)-1].Event != "message_stop" {
		t.Fatalf("expected Finish to emit message_stop on EOF without [DONE], got %+v", events)
	}

	// Anthropic mid-stream error -> OpenAI error chunk + [DONE]
	anthErrStream := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"m1","model":"c","usage":{"input_tokens":1,"output_tokens":0}}}`,
		"",
		"event: error",
		`data: {"type":"error","error":{"type":"overloaded_error","message":"busy"}}`,
		"",
	}, "\n")
	oaiEvents, _, streamErr := runStreamFixtureErr(t, Anthropic, OpenAI, "", anthErrStream, true)
	var upErr *UpstreamError
	if !errors.As(streamErr, &upErr) || upErr.Type != "overloaded_error" {
		t.Fatalf("expected *UpstreamError for in-band error event, got %v", streamErr)
	}
	if len(oaiEvents) < 3 || !strings.Contains(oaiEvents[len(oaiEvents)-2].Data, `"busy"`) || oaiEvents[len(oaiEvents)-1].Data != "[DONE]" {
		t.Fatalf("expected error chunk + [DONE], got %+v", oaiEvents)
	}
}

func TestSSEReaderEventTooLarge(t *testing.T) {
	sr := NewSSEReader(bufio.NewReader(strings.NewReader(": keepalive\n: keepalive\ndata: "+strings.Repeat("a", 200)+"\n\n")), 64)
	if _, _, err := sr.Next(); !errors.Is(err, ErrSSEEventTooLarge) {
		t.Fatalf("expected ErrSSEEventTooLarge, got %v", err)
	}
}
