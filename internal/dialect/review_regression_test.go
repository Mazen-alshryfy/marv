package dialect

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

// --- Streams: truncation, in-band errors, block ordering, usage framing ---

func TestStreamTruncationIsReportedNotCompleted(t *testing.T) {
	// OpenAI upstream dies inside a tool call's arguments: no finish_reason, no [DONE].
	oaiTrunc := strings.Join([]string{
		`data: {"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		"",
		`data: {"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"f","arguments":"{\"pa"}}]},"finish_reason":null}]}`,
		"",
	}, "\n")
	events, _, err := runStreamFixtureErr(t, OpenAI, Anthropic, "", oaiTrunc, false)
	if !errors.Is(err, ErrStreamTruncated) {
		t.Fatalf("expected ErrStreamTruncated, got %v", err)
	}
	for _, ev := range events {
		if ev.Event == "message_stop" || ev.Event == "message_delta" {
			t.Fatalf("truncated stream must not be framed as a completion: %+v", events)
		}
	}
	if last := events[len(events)-1]; last.Event != "error" {
		t.Fatalf("expected a closing error event, got %+v", last)
	}

	// Anthropic upstream dies mid-text: no message_delta, no message_stop.
	anthTrunc := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"m1","model":"c","usage":{"input_tokens":1,"output_tokens":0}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"half"}}`,
		"",
	}, "\n")
	oaiEvents, _, err := runStreamFixtureErr(t, Anthropic, OpenAI, "", anthTrunc, false)
	if !errors.Is(err, ErrStreamTruncated) {
		t.Fatalf("expected ErrStreamTruncated, got %v", err)
	}
	for _, ev := range oaiEvents {
		if strings.Contains(ev.Data, `"finish_reason":"stop"`) {
			t.Fatalf("truncated stream must not report finish_reason stop: %+v", oaiEvents)
		}
	}
	if !strings.Contains(oaiEvents[len(oaiEvents)-2].Data, `"error"`) {
		t.Fatalf("expected an error chunk before [DONE], got %+v", oaiEvents)
	}

	// A finish_reason without [DONE] is still a clean completion.
	finishNoDone := `data: {"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\n"
	if _, _, err := runStreamFixtureErr(t, OpenAI, Anthropic, "", finishNoDone, false); err != nil {
		t.Fatalf("finish_reason without [DONE] should complete cleanly, got %v", err)
	}
}

func TestStreamInBandErrorIsTyped(t *testing.T) {
	tr, _ := NewStreamTranslator(OpenAI, Anthropic, "", false)
	frames, _, err := tr.Feed("", []byte(`{"error":{"message":"provider overloaded","type":"overloaded_error"}}`))
	var upErr *UpstreamError
	if !errors.As(err, &upErr) || upErr.Message != "provider overloaded" {
		t.Fatalf("expected *UpstreamError from an OpenAI error chunk, got %v", err)
	}
	if len(frames) != 1 || !strings.HasPrefix(string(frames[0]), "event: error\n") {
		t.Fatalf("expected one Anthropic error frame, got %q", frames)
	}

	tr2, _ := NewStreamTranslator(Anthropic, OpenAI, "", false)
	if _, _, err := tr2.Feed("error", []byte(`{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`)); !errors.As(err, &upErr) {
		t.Fatalf("expected *UpstreamError from an Anthropic error event, got %v", err)
	}
}

func TestStreamOpenAIToAnthropicNeverOverlapsBlocks(t *testing.T) {
	// Tool 0 opens, tool 1 starts while 0 is open (buffered), more args for 0 arrive
	// (interleaved), then text follows the tools.
	input := strings.Join([]string{
		`data: {"id":"c","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"fa","arguments":"{\"x\":"}}]},"finish_reason":null}]}`,
		"",
		`data: {"id":"c","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"b","type":"function","function":{"name":"fb","arguments":"{\"y\":2}"}}]},"finish_reason":null}]}`,
		"",
		`data: {"id":"c","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":null}]}`,
		"",
		`data: {"id":"c","model":"m","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":null}]}`,
		"",
		`data: {"id":"c","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	events, _ := runStreamFixture(t, OpenAI, Anthropic, "", input)

	open := -1
	args := map[int]*strings.Builder{}
	types := map[int]string{}
	var order []int
	for _, ev := range events {
		var p struct {
			Index        int `json:"index"`
			ContentBlock struct {
				Type string `json:"type"`
			} `json:"content_block"`
			Delta struct {
				PartialJSON string `json:"partial_json"`
			} `json:"delta"`
		}
		_ = json.Unmarshal([]byte(ev.Data), &p)
		switch ev.Event {
		case "content_block_start":
			if open != -1 {
				t.Fatalf("block %d started while block %d still open: %+v", p.Index, open, events)
			}
			open = p.Index
			order = append(order, p.Index)
			types[p.Index] = p.ContentBlock.Type
			args[p.Index] = &strings.Builder{}
		case "content_block_delta":
			if p.Index != open {
				t.Fatalf("delta for block %d while block %d is the open one", p.Index, open)
			}
			args[p.Index].WriteString(p.Delta.PartialJSON)
		case "content_block_stop":
			if p.Index != open {
				t.Fatalf("stop for block %d while block %d is the open one", p.Index, open)
			}
			open = -1
		}
	}
	if len(order) != 3 || types[0] != "tool_use" || types[1] != "tool_use" || types[2] != "text" {
		t.Fatalf("expected tool, tool, text blocks in order, got %v %v", order, types)
	}
	if args[0].String() != `{"x":1}` || args[1].String() != `{"y":2}` {
		t.Fatalf("tool arguments mis-associated: 0=%q 1=%q", args[0].String(), args[1].String())
	}
}

func TestStreamAnthropicToOpenAIUsageOnlyWhenRequested(t *testing.T) {
	input := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"m1","model":"c","usage":{"input_tokens":3,"output_tokens":0}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")
	for _, include := range []bool{false, true} {
		events, _, err := runStreamFixtureErr(t, Anthropic, OpenAI, "", input, include)
		if err != nil {
			t.Fatalf("include_usage=%v: %v", include, err)
		}
		usageChunks := 0
		for _, ev := range events {
			if strings.Contains(ev.Data, `"usage"`) {
				if !strings.Contains(ev.Data, `"choices":[]`) {
					t.Fatalf("usage must travel in an empty-choices chunk: %s", ev.Data)
				}
				usageChunks++
			}
		}
		if want := map[bool]int{false: 0, true: 1}[include]; usageChunks != want {
			t.Fatalf("include_usage=%v: expected %d usage chunks, got %d (%+v)", include, want, usageChunks, events)
		}
	}
}

// --- SSE reader ---

type countingReader struct {
	n, limit int
}

func (c *countingReader) Read(p []byte) (int, error) {
	if c.n >= c.limit {
		return 0, io.EOF
	}
	if rem := c.limit - c.n; len(p) > rem {
		p = p[:rem]
	}
	for i := range p {
		p[i] = 'a'
	}
	if c.n == 0 && len(p) >= 6 {
		copy(p, "data: ")
	}
	c.n += len(p)
	return len(p), nil
}

func TestSSEReaderCapBoundsMemory(t *testing.T) {
	// A 64 MiB data line with no newline must be rejected after roughly the cap, not after
	// buffering the whole line.
	src := &countingReader{limit: 64 << 20}
	sr := NewSSEReader(bufio.NewReaderSize(src, 32*1024), 2<<20)
	if _, _, err := sr.Next(); !errors.Is(err, ErrSSEEventTooLarge) {
		t.Fatalf("expected ErrSSEEventTooLarge, got %v", err)
	}
	if src.n > (2<<20)+64*1024 {
		t.Fatalf("reader consumed %d bytes for a 2 MiB cap", src.n)
	}
}

func TestSSEReaderOnLineReportsComments(t *testing.T) {
	sr := NewSSEReader(bufio.NewReader(strings.NewReader(": OPENROUTER PROCESSING\n\n: ka\ndata: {}\n\n")), 1024)
	var comments, lines int
	sr.OnLine = func(comment bool) {
		lines++
		if comment {
			comments++
		}
	}
	if _, data, err := sr.Next(); err != nil || string(data) != "{}" {
		t.Fatalf("Next: %q %v", data, err)
	}
	if comments != 2 || lines != 5 {
		t.Fatalf("expected 2 comment lines of 5, got %d of %d", comments, lines)
	}
}

// --- Requests: OpenAI -> Anthropic ---

func translateOAIToAnth(t *testing.T, body, model string) map[string]any {
	t.Helper()
	out, err := TranslateRequest(OpenAI, Anthropic, []byte(body), model, nil)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, out)
	}
	return m
}

func TestOpenAIToAnthropicThinkingPerModel(t *testing.T) {
	body := `{"reasoning_effort":"high","response_format":{"type":"json_schema","json_schema":{"name":"a","schema":{"type":"object"}}},"messages":[{"role":"user","content":"q"}]}`

	// Claude 4.6+ (and every later family/naming scheme): adaptive + output_config.effort,
	// merged with the structured-output format rather than overwritten by it.
	for _, model := range []string{"claude-opus-4-6", "claude-sonnet-4-6", "claude-opus-4-7", "claude-opus-5-5", "anthropic.claude-sonnet-4-6-v1:0", "claude-fable-5-2"} {
		m := translateOAIToAnth(t, body, model)
		th, _ := m["thinking"].(map[string]any)
		oc, _ := m["output_config"].(map[string]any)
		if th["type"] != "adaptive" || th["budget_tokens"] != nil {
			t.Fatalf("%s: expected adaptive thinking, got %v", model, m["thinking"])
		}
		if oc["effort"] != "high" || oc["format"] == nil {
			t.Fatalf("%s: expected output_config with effort and format, got %v", model, m["output_config"])
		}
	}
	// Claude 4.5 and earlier, and unrecognised models: manual budget.
	for _, model := range []string{"claude-haiku-4-5", "claude-sonnet-4-5-20250929", "claude-3-7-sonnet-20250219", "some-local-model"} {
		m := translateOAIToAnth(t, body, model)
		th, _ := m["thinking"].(map[string]any)
		if th["type"] != "enabled" || th["budget_tokens"] == nil {
			t.Fatalf("%s: expected manual thinking, got %v", model, m["thinking"])
		}
	}

	// Manual mode: forced tool use and tool loops go out without thinking.
	forced := `{"reasoning_effort":"high","tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":"required","messages":[{"role":"user","content":"q"}]}`
	if m := translateOAIToAnth(t, forced, "claude-sonnet-4-5"); m["thinking"] != nil {
		t.Fatalf("manual thinking with forced tool_choice is a 400; got %v", m["thinking"])
	}
	loop := `{"reasoning_effort":"high","tools":[{"type":"function","function":{"name":"f"}}],"messages":[
		{"role":"user","content":"q"},
		{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"r"}]}`
	if m := translateOAIToAnth(t, loop, "claude-sonnet-4-5"); m["thinking"] != nil {
		t.Fatalf("manual thinking in a tool loop without a leading thinking block is a 400; got %v", m["thinking"])
	}
	// Adaptive mode allows both.
	if m := translateOAIToAnth(t, loop, "claude-opus-4-6"); m["thinking"] == nil {
		t.Fatalf("adaptive thinking should stay on in a tool loop")
	}

	// minimal and xhigh map to something; none maps to nothing.
	for effort, want := range map[string]string{"minimal": "low", "xhigh": "high"} {
		m := translateOAIToAnth(t, `{"reasoning_effort":"`+effort+`","messages":[{"role":"user","content":"q"}]}`, "claude-opus-4-6")
		if oc, _ := m["output_config"].(map[string]any); oc["effort"] != want {
			t.Fatalf("effort %s: expected %s, got %v", effort, want, m["output_config"])
		}
	}
	if m := translateOAIToAnth(t, `{"reasoning_effort":"xhigh","messages":[{"role":"user","content":"q"}]}`, "claude-sonnet-4-5"); m["thinking"] == nil {
		t.Fatalf("xhigh should enable manual thinking")
	}
	if m := translateOAIToAnth(t, `{"reasoning_effort":"none","messages":[{"role":"user","content":"q"}]}`, "claude-opus-4-6"); m["thinking"] != nil {
		t.Fatalf("none should not enable thinking")
	}
}

func TestOpenAIToAnthropicSamplingParams(t *testing.T) {
	m := translateOAIToAnth(t, `{"temperature":1.7,"messages":[{"role":"user","content":"q"}]}`, "claude-sonnet-4-5")
	if m["temperature"] != 1.0 {
		t.Fatalf("expected temperature clamped to 1, got %v", m["temperature"])
	}
	m = translateOAIToAnth(t, `{"temperature":0.2,"top_p":0.9,"messages":[{"role":"user","content":"q"}]}`, "claude-opus-4-7")
	if _, ok := m["temperature"]; ok {
		t.Fatalf("Opus 4.7+ rejects non-default temperature; expected it dropped, got %v", m["temperature"])
	}
	if _, ok := m["top_p"]; ok {
		t.Fatalf("Opus 4.7+ rejects top_p with temperature; expected it dropped")
	}
}

func TestOpenAIToAnthropicEmptyTextNeverSerialisedWithoutText(t *testing.T) {
	out, err := TranslateRequest(OpenAI, Anthropic, []byte(`{"messages":[
		{"role":"user","content":""},
		{"role":"user","content":[{"type":"text","text":""},{"type":"text","text":"real"}]},
		{"role":"assistant","content":""},
		{"role":"user","content":"again"}]}`), "claude-sonnet-4-5", nil)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	if strings.Contains(string(out), `{"type":"text"}`) || strings.Contains(string(out), `"text":""`) {
		t.Fatalf("empty text block serialised: %s", out)
	}
	// Nothing left to send at all is untranslatable rather than `messages: []`.
	if _, err := TranslateRequest(OpenAI, Anthropic, []byte(`{"messages":[{"role":"user","content":""}]}`), "c", nil); !errors.Is(err, ErrUntranslatable) {
		t.Fatalf("expected ErrUntranslatable for no content, got %v", err)
	}
	if _, err := TranslateRequest(OpenAI, Anthropic, []byte(`{"input":"responses-style body"}`), "c", nil); !errors.Is(err, ErrUntranslatable) {
		t.Fatalf("expected ErrUntranslatable for a body without messages, got %v", err)
	}
}

func TestOpenAIToAnthropicUnsupportedPartsAreUntranslatable(t *testing.T) {
	for name, content := range map[string]string{
		"file":         `[{"type":"file","file":{"file_id":"f1"}}]`,
		"input_audio":  `[{"type":"input_audio","input_audio":{"data":"AA==","format":"wav"}}]`,
		"non-base64":   `[{"type":"image_url","image_url":{"url":"data:image/svg+xml,%3Csvg%3E"}}]`,
		"in tool msgs": ``,
	} {
		body := `{"messages":[{"role":"user","content":` + content + `}]}`
		if name == "in tool msgs" {
			body = `{"messages":[{"role":"user","content":"q"},{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":[{"type":"file","file":{"file_id":"f1"}}]}]}`
		}
		if _, err := TranslateRequest(OpenAI, Anthropic, []byte(body), "c", nil); !errors.Is(err, ErrUntranslatable) {
			t.Fatalf("%s: expected ErrUntranslatable, got %v", name, err)
		}
	}
}

func TestOpenAIToAnthropicToolIDsAndLegacyFunctions(t *testing.T) {
	m := translateOAIToAnth(t, `{"messages":[
		{"role":"user","content":"q"},
		{"role":"assistant","tool_calls":[{"id":"functions.f:0","type":"function","function":{"name":"f","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"functions.f:0","content":"r"}]}`, "c")
	msgs := m["messages"].([]any)
	use := msgs[1].(map[string]any)["content"].([]any)[0].(map[string]any)
	res := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	id, _ := use["id"].(string)
	if id == "" || id != res["tool_use_id"] || strings.ContainsAny(id, ".:") {
		t.Fatalf("expected one sanitised ID on tool_use and tool_result, got %q / %v", id, res["tool_use_id"])
	}
	if SanitizeToolID("functions.f:0") == SanitizeToolID("functions_f_0") || SanitizeToolID("toolu_ok-1") != "toolu_ok-1" {
		t.Fatalf("sanitising must leave valid IDs alone and keep distinct IDs distinct")
	}

	// Legacy function calling: params become tools, the result pairs with the call.
	m = translateOAIToAnth(t, `{"functions":[{"name":"f","parameters":{"type":"object"}}],"function_call":{"name":"f"},"messages":[
		{"role":"user","content":"q"},
		{"role":"assistant","function_call":{"name":"f","arguments":"{}"}},
		{"role":"function","name":"f","content":"r"}]}`, "c")
	msgs = m["messages"].([]any)
	use = msgs[1].(map[string]any)["content"].([]any)[0].(map[string]any)
	res = msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if use["id"] != res["tool_use_id"] {
		t.Fatalf("legacy function result orphaned: tool_use.id=%v tool_result.tool_use_id=%v", use["id"], res["tool_use_id"])
	}
	tools, _ := m["tools"].([]any)
	tc, _ := m["tool_choice"].(map[string]any)
	if len(tools) != 1 || tc["type"] != "tool" || tc["name"] != "f" {
		t.Fatalf("legacy functions/function_call not translated: tools=%v tool_choice=%v", m["tools"], m["tool_choice"])
	}
}

func TestToolChoiceRequiresTools(t *testing.T) {
	if m := translateOAIToAnth(t, `{"tool_choice":"auto","parallel_tool_calls":false,"messages":[{"role":"user","content":"q"}]}`, "c"); m["tool_choice"] != nil {
		t.Fatalf("tool_choice without tools must be omitted, got %v", m["tool_choice"])
	}
	if _, err := TranslateRequest(OpenAI, Anthropic, []byte(`{"tools":[{"type":"custom","custom":{"name":"x"}}],"tool_choice":{"type":"function","function":{"name":"x"}},"messages":[{"role":"user","content":"q"}]}`), "c", nil); !errors.Is(err, ErrUntranslatable) {
		t.Fatalf("named tool_choice for a dropped tool: expected ErrUntranslatable, got %v", err)
	}

	// A->O: built-in server tools are dropped, so their tool_choice must go too.
	out, err := TranslateRequest(Anthropic, OpenAI, []byte(`{"max_tokens":5,"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true},"messages":[{"role":"user","content":"q"}]}`), "gpt-4.1", nil)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	if strings.Contains(string(out), "tool_choice") || strings.Contains(string(out), "parallel_tool_calls") {
		t.Fatalf("tool_choice/parallel_tool_calls without tools: %s", out)
	}
	if _, err := TranslateRequest(Anthropic, OpenAI, []byte(`{"max_tokens":5,"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"tool","name":"web_search"},"messages":[{"role":"user","content":"q"}]}`), "gpt-4.1", nil); !errors.Is(err, ErrUntranslatable) {
		t.Fatalf("named tool_choice for a dropped tool: expected ErrUntranslatable, got %v", err)
	}
}

func TestOpenAIToAnthropicJSONObjectAddsInstruction(t *testing.T) {
	m := translateOAIToAnth(t, `{"response_format":{"type":"json_object"},"messages":[{"role":"user","content":"q"}]}`, "c")
	sys, _ := json.Marshal(m["system"])
	if !strings.Contains(string(sys), "JSON object") {
		t.Fatalf("json_object response_format silently ignored: system=%s", sys)
	}
}

// --- Requests: Anthropic -> OpenAI ---

func translateAnthToOAI(t *testing.T, body, model string) map[string]any {
	t.Helper()
	out, err := TranslateRequest(Anthropic, OpenAI, []byte(body), model, nil)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return m
}

func TestAnthropicToOpenAIMaxTokensField(t *testing.T) {
	for model, wantCompletion := range map[string]bool{"gpt-5": true, "gpt-5.1-mini": true, "o3": true, "openai/o4-mini": true, "gpt-4.1": false, "qwen3.8-27b": false} {
		m := translateAnthToOAI(t, `{"max_tokens":100,"messages":[{"role":"user","content":"q"}]}`, model)
		_, hasMax := m["max_tokens"]
		_, hasCompletion := m["max_completion_tokens"]
		if hasCompletion != wantCompletion || hasMax == wantCompletion {
			t.Fatalf("%s: max_tokens=%v max_completion_tokens=%v", model, m["max_tokens"], m["max_completion_tokens"])
		}
	}
}

func TestAnthropicToOpenAIToolResultImages(t *testing.T) {
	m := translateAnthToOAI(t, `{"max_tokens":5,"messages":[
		{"role":"user","content":"shoot"},
		{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"screenshot","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":[
			{"type":"text","text":"captured"},
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAABBBB"}}]}]}]}`, "gpt-4.1")
	msgs := m["messages"].([]any)
	tool := msgs[2].(map[string]any)
	text, _ := tool["content"].(string)
	if tool["role"] != "tool" || strings.Contains(text, "AAAABBBB") || !strings.HasPrefix(text, "[tool error]") || !strings.Contains(text, "captured") {
		t.Fatalf("unexpected tool message: %v", tool)
	}
	user := msgs[3].(map[string]any)
	parts, _ := user["content"].([]any)
	if user["role"] != "user" || len(parts) != 1 {
		t.Fatalf("expected the image in a following user message, got %v", user)
	}
	img := parts[0].(map[string]any)
	if img["type"] != "image_url" || img["image_url"].(map[string]any)["url"] != "data:image/png;base64,AAAABBBB" {
		t.Fatalf("unexpected image part: %v", img)
	}
}

func TestAnthropicToOpenAIUnsupportedBlocksAreUntranslatable(t *testing.T) {
	for name, msgs := range map[string]string{
		"document":        `[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBER"}}]}]`,
		"file image":      `[{"role":"user","content":[{"type":"image","source":{"type":"file","file_id":"f1"}}]}]`,
		"server tool":     `[{"role":"user","content":"q"},{"role":"assistant","content":[{"type":"server_tool_use","id":"s","name":"web_search","input":{}}]}]`,
		"tool_result doc": `[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"document","source":{"type":"text","data":"x"}}]}]}]`,
	} {
		if _, err := TranslateRequest(Anthropic, OpenAI, []byte(`{"max_tokens":5,"messages":`+msgs+`}`), "gpt-4.1", nil); !errors.Is(err, ErrUntranslatable) {
			t.Fatalf("%s: expected ErrUntranslatable, got %v", name, err)
		}
	}
}

func TestAnthropicToOpenAIEffortMapping(t *testing.T) {
	cases := []struct {
		body, want string
	}{
		{`"thinking":{"type":"adaptive"},"output_config":{"effort":"max"}`, "high"},
		{`"output_config":{"effort":"low"}`, "low"},
		{`"thinking":{"type":"adaptive"}`, "medium"},
		{`"thinking":{"type":"disabled"},"output_config":{"effort":"high"}`, ""},
	}
	for _, c := range cases {
		m := translateAnthToOAI(t, `{"max_tokens":5,`+c.body+`,"messages":[{"role":"user","content":"q"}]}`, "o3")
		got, _ := m["reasoning_effort"].(string)
		if got != c.want {
			t.Fatalf("%s: expected reasoning_effort %q, got %q", c.body, c.want, got)
		}
	}
}

// --- Responses ---

func TestMalformedSuccessBodiesAreErrors(t *testing.T) {
	for _, body := range []string{`{"error":{"message":"boom"}}`, `{"choices":[]}`, `{"id":"x"}`} {
		if _, err := TranslateResponse(OpenAI, Anthropic, []byte(body), ""); !errors.Is(err, ErrMalformedResponse) {
			t.Fatalf("OpenAI body %s: expected ErrMalformedResponse, got %v", body, err)
		}
	}
	for _, body := range []string{`{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`, `{}`} {
		if _, err := TranslateResponse(Anthropic, OpenAI, []byte(body), ""); !errors.Is(err, ErrMalformedResponse) {
			t.Fatalf("Anthropic body %s: expected ErrMalformedResponse, got %v", body, err)
		}
	}
}

func TestOpenAIToAnthropicResponseSanitisesToolIDs(t *testing.T) {
	out, err := TranslateResponse(OpenAI, Anthropic, []byte(`{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"functions.f:0","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`), "")
	if err != nil {
		t.Fatalf("TranslateResponse: %v", err)
	}
	if strings.Contains(string(out), "functions.f:0") {
		t.Fatalf("tool ID returned to an Anthropic client unsanitised: %s", out)
	}
}
