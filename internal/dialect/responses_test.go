package dialect

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func translateResponses(t *testing.T, upstream, model, body string, opts *RequestOptions) (*ResponsesTranslation, map[string]any) {
	t.Helper()
	tr, out, err := TranslateResponsesRequest([]byte(body), upstream, model, opts)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	return tr, decodeTranslatable(t, out)
}

// A Responses API conversation with instructions, mixed input items, tools, a JSON
// schema and reasoning becomes one Chat Completions request.
func TestResponsesRequestToChatCompletions(t *testing.T) {
	body := `{
		"model": "client-name",
		"instructions": "Be brief.",
		"input": [
			{"role": "developer", "content": "Use metric units."},
			{"type": "message", "role": "user", "content": [
				{"type": "input_text", "text": "What is the weather?"},
				{"type": "input_image", "image_url": "https://example.com/sky.png", "detail": "low"}
			]},
			{"type": "reasoning", "id": "rs_1", "encrypted_content": "opaque", "summary": []},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "Checking."}]},
			{"type": "function_call", "call_id": "call_1", "name": "get_weather", "arguments": "{\"city\":\"Oslo\"}"},
			{"type": "function_call", "call_id": "call_2", "name": "get_weather", "arguments": "{\"city\":\"Bergen\"}"},
			{"type": "function_call_output", "call_id": "call_1", "output": "4C"},
			{"type": "function_call_output", "call_id": "call_2", "output": [{"type": "input_text", "text": "6C"}]},
			{"role": "user", "content": "Thanks."}
		],
		"max_output_tokens": 200,
		"temperature": 0.2,
		"top_p": 0.9,
		"stream": true,
		"tools": [{"type": "function", "name": "get_weather", "description": "Weather", "parameters": {"type": "object"}, "strict": true}],
		"tool_choice": {"type": "function", "name": "get_weather"},
		"parallel_tool_calls": false,
		"text": {"format": {"type": "json_schema", "name": "answer", "schema": {"type": "object"}, "strict": true}},
		"reasoning": {"effort": "High", "summary": "auto"},
		"store": false,
		"include": ["reasoning.encrypted_content"],
		"truncation": "auto",
		"user": "u1",
		"prompt_cache_key": "k1"
	}`
	_, m := translateResponses(t, OpenAI, "upstream-m", body, nil)

	if m["model"] != "upstream-m" || m["stream"] != true || m["user"] != "u1" || m["prompt_cache_key"] != "k1" {
		t.Fatalf("top-level fields: %v", m)
	}
	if so, _ := m["stream_options"].(map[string]any); so == nil || so["include_usage"] != true {
		t.Fatalf("a streamed request must ask for usage: %v", m["stream_options"])
	}
	if m["max_tokens"].(float64) != 200 || m["max_completion_tokens"] != nil {
		t.Fatalf("output limit: %v / %v", m["max_tokens"], m["max_completion_tokens"])
	}
	if m["temperature"].(float64) != 0.2 || m["top_p"].(float64) != 0.9 || m["reasoning_effort"] != "high" || m["parallel_tool_calls"] != false {
		t.Fatalf("sampling/reasoning/parallel: %v", m)
	}
	for _, dropped := range []string{"store", "include", "truncation", "input", "instructions", "text", "reasoning"} {
		if _, ok := m[dropped]; ok {
			t.Errorf("Responses-only field %q must not be sent to Chat Completions", dropped)
		}
	}

	msgs, _ := m["messages"].([]any)
	type want struct{ role, content string }
	wants := []want{
		{"system", "Be brief."},
		{"system", "Use metric units."},
		{"user", ""}, // parts, checked below
		{"assistant", "Checking."},
		{"tool", "4C"},
		{"tool", "6C"},
		{"user", "Thanks."},
	}
	if len(msgs) != len(wants) {
		t.Fatalf("got %d messages, want %d: %v", len(msgs), len(wants), msgs)
	}
	for i, w := range wants {
		msg := msgs[i].(map[string]any)
		if msg["role"] != w.role {
			t.Fatalf("message %d role = %v, want %s", i, msg["role"], w.role)
		}
		if w.content != "" && msg["content"] != w.content {
			t.Fatalf("message %d content = %v, want %q", i, msg["content"], w.content)
		}
	}
	parts, _ := msgs[2].(map[string]any)["content"].([]any)
	if len(parts) != 2 || parts[0].(map[string]any)["type"] != "text" || parts[1].(map[string]any)["type"] != "image_url" {
		t.Fatalf("user parts: %v", parts)
	}
	if img := parts[1].(map[string]any)["image_url"].(map[string]any); img["url"] != "https://example.com/sky.png" || img["detail"] != "low" {
		t.Fatalf("image part: %v", img)
	}
	// Both function calls ride on the assistant turn they follow, and each result
	// answers its call by ID.
	calls, _ := msgs[3].(map[string]any)["tool_calls"].([]any)
	if len(calls) != 2 || calls[0].(map[string]any)["id"] != "call_1" || calls[1].(map[string]any)["id"] != "call_2" {
		t.Fatalf("assistant tool_calls: %v", calls)
	}
	if fn := calls[0].(map[string]any)["function"].(map[string]any); fn["name"] != "get_weather" || fn["arguments"] != `{"city":"Oslo"}` {
		t.Fatalf("tool call function: %v", fn)
	}
	if msgs[4].(map[string]any)["tool_call_id"] != "call_1" || msgs[5].(map[string]any)["tool_call_id"] != "call_2" {
		t.Fatalf("tool results: %v %v", msgs[4], msgs[5])
	}

	tools, _ := m["tools"].([]any)
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	if tools[0].(map[string]any)["type"] != "function" || fn["name"] != "get_weather" || fn["strict"] != true || fn["description"] != "Weather" {
		t.Fatalf("tools: %v", tools)
	}
	if tc := m["tool_choice"].(map[string]any); tc["type"] != "function" || tc["function"].(map[string]any)["name"] != "get_weather" {
		t.Fatalf("tool_choice: %v", m["tool_choice"])
	}
	rf := m["response_format"].(map[string]any)
	if js := rf["json_schema"].(map[string]any); rf["type"] != "json_schema" || js["name"] != "answer" || js["strict"] != true || js["schema"] == nil {
		t.Fatalf("response_format: %v", rf)
	}
}

func TestResponsesRequestSmallForms(t *testing.T) {
	// A bare string input is one user message; a function call with no assistant text
	// before it gets an assistant message of its own.
	_, m := translateResponses(t, OpenAI, "m", `{"input":"hi"}`, nil)
	msgs := m["messages"].([]any)
	if len(msgs) != 1 || msgs[0].(map[string]any)["role"] != "user" || msgs[0].(map[string]any)["content"] != "hi" {
		t.Fatalf("string input: %v", msgs)
	}
	if _, ok := m["stream"]; ok {
		t.Fatalf("stream must not be set for a non-streaming request")
	}

	_, m = translateResponses(t, OpenAI, "m", `{"input":[
		{"role":"user","content":"go"},
		{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},
		{"type":"function_call_output","call_id":"c","output":"ok"}],
		"tools":[{"type":"function","name":"f"}],"tool_choice":"required",
		"text":{"format":{"type":"json_object"}}}`, nil)
	msgs = m["messages"].([]any)
	if len(msgs) != 3 || msgs[1].(map[string]any)["role"] != "assistant" || msgs[1].(map[string]any)["content"] != nil {
		t.Fatalf("lone function call: %v", msgs)
	}
	if m["tool_choice"] != "required" || m["response_format"].(map[string]any)["type"] != "json_object" {
		t.Fatalf("tool_choice/response_format: %v", m)
	}

	// tool_choice without tools is left out; allowed_tools keeps only its mode.
	_, m = translateResponses(t, OpenAI, "m", `{"input":"hi","tool_choice":"auto"}`, nil)
	if _, ok := m["tool_choice"]; ok {
		t.Fatalf("tool_choice without tools must be dropped")
	}
	_, m = translateResponses(t, OpenAI, "m", `{"input":"hi","tools":[{"type":"function","name":"f"}],
		"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"f"}]}}`, nil)
	if m["tool_choice"] != "required" {
		t.Fatalf("allowed_tools mode: %v", m["tool_choice"])
	}
}

// The target model's declared request forms and thinking levels apply to a Chat
// Completions upstream.
func TestResponsesRequestHonoursDeclaredForms(t *testing.T) {
	body := `{"input":"hi","max_output_tokens":50,"temperature":0.5,"top_p":0.5,"reasoning":{"effort":"high"}}`
	no := false

	_, m := translateResponses(t, OpenAI, "gpt-5.4-mini", body, nil)
	if m["max_completion_tokens"].(float64) != 50 || m["max_tokens"] != nil {
		t.Fatalf("name rule must pick max_completion_tokens: %v", m)
	}
	_, m = translateResponses(t, OpenAI, "gpt-5.4-mini", body, &RequestOptions{OutputLimitField: "max_tokens", SamplingParams: &no})
	if m["max_tokens"].(float64) != 50 || m["max_completion_tokens"] != nil {
		t.Fatalf("declared output_limit_field: %v", m)
	}
	if m["temperature"] != nil || m["top_p"] != nil {
		t.Fatalf("declared sampling_params: false must drop temperature and top_p: %v", m)
	}

	var mapped string
	_, m = translateResponses(t, OpenAI, "m", body, &RequestOptions{
		ThinkingLevels:       []string{"low", "medium"},
		OnThinkingAdjustment: func(req, eff string) { mapped = req + "->" + eff },
	})
	if m["reasoning_effort"] != "medium" || mapped != "high->medium" {
		t.Fatalf("declared thinking levels: effort=%v mapping=%q", m["reasoning_effort"], mapped)
	}
	// Undeclared, the level passes through; "none" is never mapped.
	_, m = translateResponses(t, OpenAI, "m", `{"input":"hi","reasoning":{"effort":"xhigh"}}`, nil)
	if m["reasoning_effort"] != "xhigh" {
		t.Fatalf("undeclared level must pass through: %v", m["reasoning_effort"])
	}
	_, m = translateResponses(t, OpenAI, "m", `{"input":"hi","reasoning":{"effort":"none"}}`, &RequestOptions{ThinkingLevels: []string{"low"}})
	if m["reasoning_effort"] != "none" {
		t.Fatalf("none must pass through unmapped: %v", m["reasoning_effort"])
	}
}

// Toward an Anthropic upstream the request goes through the Chat Completions
// translator, so its rules (system prompt, tool results, thinking) apply.
func TestResponsesRequestToAnthropic(t *testing.T) {
	_, m := translateResponses(t, Anthropic, "claude-opus-5-5", `{
		"instructions": "Be brief.",
		"input": [
			{"role":"user","content":"Weather?"},
			{"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Oslo\"}"},
			{"type":"function_call_output","call_id":"call_1","output":"4C"}
		],
		"max_output_tokens": 300,
		"temperature": 0.4,
		"tools": [{"type":"function","name":"get_weather","parameters":{"type":"object"}}],
		"reasoning": {"effort":"high"}
	}`, nil)
	if m["model"] != "claude-opus-5-5" || m["max_tokens"].(float64) != 300 {
		t.Fatalf("model/max_tokens: %v", m)
	}
	if sys := m["system"].([]any); len(sys) != 1 || sys[0].(map[string]any)["text"] != "Be brief." {
		t.Fatalf("system: %v", m["system"])
	}
	msgs := m["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages: %v", msgs)
	}
	use := msgs[1].(map[string]any)["content"].([]any)[0].(map[string]any)
	result := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if use["type"] != "tool_use" || use["name"] != "get_weather" || result["type"] != "tool_result" || result["tool_use_id"] != use["id"] {
		t.Fatalf("tool round trip: %v / %v", use, result)
	}
	if tools := m["tools"].([]any); tools[0].(map[string]any)["name"] != "get_weather" {
		t.Fatalf("tools: %v", tools)
	}
	if th, _ := m["thinking"].(map[string]any); th == nil || th["type"] != "adaptive" || effortOf(t, m) != "high" {
		t.Fatalf("thinking: %v effort=%q", m["thinking"], effortOf(t, m))
	}
	// claude-opus-5-5 rejects sampling parameters by the name rule.
	if _, ok := m["temperature"]; ok {
		t.Fatalf("temperature must be dropped for claude-opus-5-5")
	}
}

// What only a Responses API server can do is refused, never dropped.
func TestResponsesRequestUntranslatable(t *testing.T) {
	cases := map[string]string{
		`{"input":"hi","previous_response_id":"resp_1"}`:                                                                      "previous_response_id",
		`{"input":"hi","conversation":"conv_1"}`:                                                                              "conversation",
		`{"input":"hi","prompt":{"id":"pmpt_1"}}`:                                                                             "prompt",
		`{"input":"hi","background":true}`:                                                                                    "background",
		`{"input":"hi","store":true}`:                                                                                         "store: true",
		`{"input":[{"type":"item_reference","id":"msg_1"}]}`:                                                                  "item_reference",
		`{"input":[{"type":"web_search_call","id":"ws_1"}]}`:                                                                  `"web_search_call"`,
		`{"input":"hi","tools":[{"type":"web_search"}]}`:                                                                      `"web_search"`,
		`{"input":"hi","tools":[{"type":"custom","name":"c"}]}`:                                                               `"custom"`,
		`{"input":[{"role":"user","content":[{"type":"input_file","file_id":"f_1"}]}]}`:                                       `"input_file"`,
		`{"input":[{"role":"user","content":[{"type":"input_image","file_id":"f_1"}]}]}`:                                      "file_id",
		`{"input":[{"role":"critic","content":"x"}]}`:                                                                         `"critic"`,
		`{"input":"hi","tools":[{"type":"function","name":"f"}],"tool_choice":{"type":"function","name":"g"}}`:                "not among the tools",
		`{"input":"hi","tool_choice":{"type":"web_search"}}`:                                                                  `"web_search"`,
		`{"input":"hi","text":{"format":{"type":"grammar"}}}`:                                                                 `"grammar"`,
		`{"input":[{"type":"function_call_output","call_id":"c","output":[{"type":"input_image","image_url":"https://x"}]}]}`: `"input_image"`,
		`{"instructions":"only this"}`:                                                                                        "no input",
		`{"input":""}`:                                                                                                        "no input",
	}
	for body, want := range cases {
		for _, upstream := range []string{OpenAI, Anthropic} {
			_, _, err := TranslateResponsesRequest([]byte(body), upstream, "m", nil)
			if !errors.Is(err, ErrUntranslatable) || !strings.Contains(err.Error(), want) {
				t.Errorf("%s -> %s: want ErrUntranslatable containing %q, got %v", body, upstream, want, err)
			}
		}
	}
	if _, _, err := TranslateResponsesRequest([]byte(`{"input":"hi"}`), "typesafe", "m", nil); err == nil {
		t.Fatalf("an unsupported upstream dialect must be refused")
	}
	if CanTranslateResponses("typesafe") || !CanTranslateResponses(OpenAI) || !CanTranslateResponses(Anthropic) {
		t.Fatalf("CanTranslateResponses is wrong")
	}
	// An untranslatable type name from the client is quoted and bounded.
	_, _, err := TranslateResponsesRequest([]byte(`{"input":"hi","tools":[{"type":"`+strings.Repeat("x", 300)+`"}]}`), OpenAI, "m", nil)
	if err == nil || len(err.Error()) > 200 {
		t.Fatalf("client-supplied type must be bounded in the error: %v", err)
	}
}

func decodeResponse(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decode response: %v (%s)", err, b)
	}
	return m
}

func TestChatCompletionToResponse(t *testing.T) {
	tr, _ := translateResponses(t, OpenAI, "m", `{"instructions":"Be brief.","input":"hi","max_output_tokens":99,"temperature":0.3,
		"tools":[{"type":"function","name":"get_weather"}],"tool_choice":"required","parallel_tool_calls":false,
		"reasoning":{"effort":"low"},"metadata":{"k":"v"},"user":"u1",
		"text":{"format":{"type":"json_object"}}}`, nil)
	out, err := tr.Response([]byte(`{"id":"c1","model":"upstream-m","choices":[{"index":0,"message":{"role":"assistant","content":"Hello",
		"tool_calls":[{"id":"call_9","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Oslo\"}"}}]},"finish_reason":"tool_calls"}],
		"usage":{"prompt_tokens":11,"completion_tokens":5,"total_tokens":16,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens_details":{"reasoning_tokens":2}}}`), "")
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	m := decodeResponse(t, out)
	if !strings.HasPrefix(m["id"].(string), "resp_") || m["object"] != "response" || m["status"] != "completed" || m["model"] != "upstream-m" {
		t.Fatalf("envelope: %v", m)
	}
	if m["store"] != false || m["previous_response_id"] != nil || m["error"] != nil || m["incomplete_details"] != nil {
		t.Fatalf("a translated response is never stored: %v", m)
	}
	if m["instructions"] != "Be brief." || m["max_output_tokens"].(float64) != 99 || m["temperature"].(float64) != 0.3 ||
		m["tool_choice"] != "required" || m["parallel_tool_calls"] != false || m["user"] != "u1" ||
		m["reasoning"].(map[string]any)["effort"] != "low" || m["metadata"].(map[string]any)["k"] != "v" ||
		m["text"].(map[string]any)["format"].(map[string]any)["type"] != "json_object" || len(m["tools"].([]any)) != 1 {
		t.Fatalf("echoed request fields: %v", m)
	}
	output := m["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("output: %v", output)
	}
	msg := output[0].(map[string]any)
	part := msg["content"].([]any)[0].(map[string]any)
	if msg["type"] != "message" || msg["role"] != "assistant" || msg["status"] != "completed" || !strings.HasPrefix(msg["id"].(string), "msg_") ||
		part["type"] != "output_text" || part["text"] != "Hello" || part["annotations"] == nil {
		t.Fatalf("message item: %v", msg)
	}
	call := output[1].(map[string]any)
	if call["type"] != "function_call" || call["call_id"] != "call_9" || call["name"] != "get_weather" || call["arguments"] != `{"city":"Oslo"}` || call["status"] != "completed" {
		t.Fatalf("function_call item: %v", call)
	}
	usage := m["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 11 || usage["output_tokens"].(float64) != 5 || usage["total_tokens"].(float64) != 16 ||
		usage["input_tokens_details"].(map[string]any)["cached_tokens"].(float64) != 4 ||
		usage["output_tokens_details"].(map[string]any)["reasoning_tokens"].(float64) != 2 {
		t.Fatalf("usage: %v", usage)
	}

	// Defaults when the request set nothing, a model override, truncation and refusal.
	bare, _ := translateResponses(t, OpenAI, "m", `{"input":"hi"}`, nil)
	out, err = bare.Response([]byte(`{"model":"upstream-m","choices":[{"message":{"role":"assistant","content":"cut","refusal":"no"},"finish_reason":"length"}]}`), "client-name")
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	m = decodeResponse(t, out)
	if m["model"] != "client-name" || m["status"] != "incomplete" || m["incomplete_details"].(map[string]any)["reason"] != "max_output_tokens" {
		t.Fatalf("incomplete: %v", m)
	}
	if m["tool_choice"] != "auto" || m["parallel_tool_calls"] != true || m["instructions"] != nil || m["usage"] != nil ||
		len(m["tools"].([]any)) != 0 || m["text"].(map[string]any)["format"].(map[string]any)["type"] != "text" {
		t.Fatalf("defaults: %v", m)
	}
	parts := m["output"].([]any)[0].(map[string]any)["content"].([]any)
	if len(parts) != 2 || parts[1].(map[string]any)["type"] != "refusal" || parts[1].(map[string]any)["refusal"] != "no" {
		t.Fatalf("refusal part: %v", parts)
	}

	if _, err := bare.Response([]byte(`{"choices":[]}`), ""); !errors.Is(err, ErrMalformedResponse) {
		t.Fatalf("a completion with no choices is malformed, got %v", err)
	}
	if _, err := bare.Response([]byte(`not json`), ""); err == nil {
		t.Fatalf("a non-JSON body must fail")
	}
}

func TestAnthropicMessageToResponse(t *testing.T) {
	tr, _ := translateResponses(t, Anthropic, "claude-opus-5-5", `{"input":"hi"}`, nil)
	out, err := tr.Response([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5",
		"content":[{"type":"thinking","thinking":"hm","signature":"s"},{"type":"text","text":"Hello"},{"type":"tool_use","id":"toolu_1","name":"f","input":{"a":1}}],
		"stop_reason":"tool_use","usage":{"input_tokens":10,"cache_read_input_tokens":5,"output_tokens":4}}`), "")
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	m := decodeResponse(t, out)
	output := m["output"].([]any)
	if len(output) != 2 || m["status"] != "completed" || m["model"] != "claude-opus-5-5" {
		t.Fatalf("response: %v", m)
	}
	if output[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] != "Hello" {
		t.Fatalf("text: %v", output[0])
	}
	if call := output[1].(map[string]any); call["call_id"] != "toolu_1" || call["name"] != "f" || call["arguments"] != `{"a":1}` {
		t.Fatalf("function call: %v", call)
	}
	if u := m["usage"].(map[string]any); u["input_tokens"].(float64) != 15 || u["input_tokens_details"].(map[string]any)["cached_tokens"].(float64) != 5 {
		t.Fatalf("usage: %v", u)
	}
	// Anthropic errors come back in the OpenAI envelope; Chat Completions errors are relayed as they are.
	errBody := tr.Error(429, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`))
	if e := decodeResponse(t, errBody)["error"].(map[string]any); e["message"] != "slow down" {
		t.Fatalf("translated error: %s", errBody)
	}
	chat, _ := translateResponses(t, OpenAI, "m", `{"input":"hi"}`, nil)
	raw := []byte(`{"error":{"message":"nope","type":"invalid_request_error"}}`)
	if got := chat.Error(400, raw); !bytes.Equal(got, raw) {
		t.Fatalf("a Chat Completions error must be relayed unchanged: %s", got)
	}
}

// --- streaming ---

type responsesEvent struct {
	name string
	data map[string]any
}

func parseResponsesFrames(t *testing.T, frames [][]byte) []responsesEvent {
	t.Helper()
	var out []responsesEvent
	for _, f := range frames {
		if bytes.HasPrefix(f, []byte(":")) {
			out = append(out, responsesEvent{name: "keepalive"})
			continue
		}
		lines := strings.SplitN(strings.TrimSuffix(string(f), "\n\n"), "\n", 2)
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "event: ") || !strings.HasPrefix(lines[1], "data: ") {
			t.Fatalf("malformed frame %q", f)
		}
		ev := responsesEvent{name: strings.TrimPrefix(lines[0], "event: ")}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(lines[1], "data: ")), &ev.data); err != nil {
			t.Fatalf("frame data: %v (%q)", err, f)
		}
		if ev.data["type"] != ev.name {
			t.Fatalf("event name %q does not match type %v", ev.name, ev.data["type"])
		}
		out = append(out, ev)
	}
	return out
}

func eventNames(evs []responsesEvent) []string {
	names := make([]string, len(evs))
	for i, e := range evs {
		names[i] = e.name
	}
	return names
}

// checkSequence asserts sequence_number counts up from 0 with no gaps.
func checkSequence(t *testing.T, evs []responsesEvent) {
	t.Helper()
	n := 0
	for _, e := range evs {
		if e.name == "keepalive" {
			continue
		}
		if got, _ := e.data["sequence_number"].(float64); int(got) != n {
			t.Fatalf("event %s has sequence_number %v, want %d", e.name, e.data["sequence_number"], n)
		}
		n++
	}
}

func feedAll(t *testing.T, tr StreamTranslator, chunks ...string) (events []responsesEvent, firstFrameAt int) {
	t.Helper()
	firstFrameAt = -1
	var all [][]byte
	for i, c := range chunks {
		frames, _, err := tr.Feed("", []byte(c))
		if err != nil {
			t.Fatalf("Feed(%s): %v", c, err)
		}
		if len(frames) > 0 && firstFrameAt < 0 {
			firstFrameAt = i
		}
		all = append(all, frames...)
	}
	tail, err := tr.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	return parseResponsesFrames(t, append(all, tail...)), firstFrameAt
}

func TestChatStreamToResponsesEvents(t *testing.T) {
	tr, _ := translateResponses(t, OpenAI, "m", `{"input":"hi","stream":true,"instructions":"Be brief."}`, nil)
	st := tr.Stream("client-name")
	evs, firstAt := feedAll(t, st,
		`{"id":"c1","model":"upstream-m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_2","type":"function","function":{"name":"get_time","arguments":"{}"}}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Oslo\"}"}}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`,
		`[DONE]`,
	)
	// The role-only opening chunk says nothing about generation: nothing is sent for it.
	if firstAt != 1 {
		t.Fatalf("first frames came with chunk %d, want 1 (the first content)", firstAt)
	}
	checkSequence(t, evs)
	want := []string{
		"response.created", "response.in_progress",
		"response.output_item.added", "response.content_part.added",
		"response.output_text.delta", "response.output_text.delta",
		"response.output_text.done", "response.content_part.done", "response.output_item.done",
		"response.output_item.added",
		"response.function_call_arguments.delta",
		"response.output_item.added", "response.function_call_arguments.delta",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.done", "response.output_item.done",
		"response.function_call_arguments.done", "response.output_item.done",
		"response.completed",
	}
	if got := eventNames(evs); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("events:\n got %v\nwant %v", got, want)
	}
	created := evs[0].data["response"].(map[string]any)
	if created["status"] != "in_progress" || created["model"] != "client-name" || created["instructions"] != "Be brief." || len(created["output"].([]any)) != 0 {
		t.Fatalf("response.created: %v", created)
	}
	if evs[4].data["delta"] != "Hel" || evs[6].data["text"] != "Hello" || evs[4].data["output_index"].(float64) != 0 {
		t.Fatalf("text events: %v / %v", evs[4].data, evs[6].data)
	}
	if item := evs[9].data["item"].(map[string]any); item["type"] != "function_call" || item["call_id"] != "call_1" || item["name"] != "get_weather" || item["arguments"] != "" || evs[9].data["output_index"].(float64) != 1 {
		t.Fatalf("function call added: %v", evs[9].data)
	}
	// Interleaved argument deltas go to the right item.
	if evs[13].data["item_id"] != evs[9].data["item"].(map[string]any)["id"] || evs[13].data["delta"] != `"Oslo"}` {
		t.Fatalf("interleaved delta: %v", evs[13].data)
	}
	final := evs[len(evs)-1].data["response"].(map[string]any)
	output := final["output"].([]any)
	if final["status"] != "completed" || final["id"] != created["id"] || len(output) != 3 {
		t.Fatalf("response.completed: %v", final)
	}
	if output[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] != "Hello" ||
		output[1].(map[string]any)["arguments"] != `{"city":"Oslo"}` || output[2].(map[string]any)["name"] != "get_time" {
		t.Fatalf("final output: %v", output)
	}
	if u := final["usage"].(map[string]any); u["input_tokens"].(float64) != 7 || u["output_tokens"].(float64) != 3 {
		t.Fatalf("final usage: %v", u)
	}
	if in, out, ok := st.Usage(); !ok || in != 7 || out != 3 {
		t.Fatalf("Usage() = %d, %d, %v", in, out, ok)
	}
	if more, err := st.Finish(); err != nil || more != nil {
		t.Fatalf("a second Finish must be a no-op: %v %v", more, err)
	}
}

func TestChatStreamToResponsesEdgeCases(t *testing.T) {
	newStream := func() StreamTranslator {
		tr, _ := translateResponses(t, OpenAI, "m", `{"input":"hi","stream":true}`, nil)
		return tr.Stream("")
	}

	// Reasoning opens the response (the model is working) but is not forwarded.
	st := newStream()
	frames, hasContent, err := st.Feed("", []byte(`{"model":"m","choices":[{"delta":{"reasoning_content":"thinking..."}}]}`))
	if err != nil || !hasContent {
		t.Fatalf("reasoning delta: hasContent=%v err=%v", hasContent, err)
	}
	if got := eventNames(parseResponsesFrames(t, frames)); strings.Join(got, ",") != "response.created,response.in_progress" {
		t.Fatalf("reasoning must open the response and send nothing else: %v", got)
	}
	if frames, _, _ := st.Feed("", []byte(`{"choices":[{"delta":{"reasoning_content":"more"}}]}`)); len(frames) != 0 {
		t.Fatalf("reasoning text must not be forwarded: %q", frames)
	}

	// A truncated answer is incomplete, not completed.
	evs, _ := feedAll(t, newStream(),
		`{"model":"m","choices":[{"delta":{"content":"cut"}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"length"}]}`,
		`[DONE]`)
	last := evs[len(evs)-1]
	if last.name != "response.incomplete" || last.data["response"].(map[string]any)["incomplete_details"].(map[string]any)["reason"] != "max_output_tokens" {
		t.Fatalf("length finish: %v", last)
	}

	// A refusal streams as its own part kind.
	evs, _ = feedAll(t, newStream(),
		`{"model":"m","choices":[{"delta":{"refusal":"I cannot"}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`, `[DONE]`)
	if names := strings.Join(eventNames(evs), ","); !strings.Contains(names, "response.refusal.delta,response.refusal.done") {
		t.Fatalf("refusal events: %v", names)
	}

	// Arguments that arrive before the function's name are held, then sent with it.
	evs, _ = feedAll(t, newStream(),
		`{"model":"m","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"arguments":"{\"a\""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"f","arguments":":1}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`, `[DONE]`)
	checkSequence(t, evs)
	if evs[2].name != "response.output_item.added" || evs[2].data["item"].(map[string]any)["name"] != "f" ||
		evs[3].name != "response.function_call_arguments.delta" || evs[3].data["delta"] != `{"a":1}` {
		t.Fatalf("late-named function call: %v", eventNames(evs))
	}

	// An empty completion is still a completed response.
	evs, _ = feedAll(t, newStream(), `{"model":"m","choices":[{"delta":{"role":"assistant"},"finish_reason":"stop"}]}`, `[DONE]`)
	if got := strings.Join(eventNames(evs), ","); got != "response.created,response.in_progress,response.completed" {
		t.Fatalf("empty completion: %v", got)
	}

	// An in-band upstream error is a failed response and an UpstreamError.
	st = newStream()
	frames, _, err = st.Feed("", []byte(`{"error":{"message":"boom","type":"server_error"}}`))
	var upErr *UpstreamError
	if !errors.As(err, &upErr) || upErr.Message != "boom" {
		t.Fatalf("in-band error: %v", err)
	}
	evs = parseResponsesFrames(t, frames)
	if last := evs[len(evs)-1]; last.name != "response.failed" || last.data["response"].(map[string]any)["error"].(map[string]any)["message"] != "boom" {
		t.Fatalf("failed event: %v", eventNames(evs))
	}

	// A stream that stops without a terminal event is not dressed up as complete.
	st = newStream()
	if _, _, err := st.Feed("", []byte(`{"model":"m","choices":[{"delta":{"content":"par"}}]}`)); err != nil {
		t.Fatalf("Feed: %v", err)
	}
	frames, err = st.Finish()
	if !errors.Is(err, ErrStreamTruncated) {
		t.Fatalf("truncated stream: %v", err)
	}
	if evs := parseResponsesFrames(t, frames); evs[len(evs)-1].name != "response.failed" {
		t.Fatalf("truncated stream must end in response.failed: %v", eventNames(evs))
	}
	// Before anything was sent there is nothing to finish.
	if frames, err := newStream().Finish(); err != nil || frames != nil {
		t.Fatalf("Finish on an unstarted stream: %v %v", frames, err)
	}
	if _, _, err := newStream().Feed("", []byte(`{not json`)); err == nil {
		t.Fatalf("a malformed chunk must fail")
	}
}

func TestAnthropicStreamToResponsesEvents(t *testing.T) {
	tr, _ := translateResponses(t, Anthropic, "claude-opus-5-5", `{"input":"hi","stream":true}`, nil)
	st := tr.Stream("")
	var all [][]byte
	firstAt := -1
	events := [][2]string{
		{"message_start", `{"type":"message_start","message":{"id":"msg_1","model":"claude-opus-5-5","usage":{"input_tokens":9,"output_tokens":0}}}`},
		{"ping", `{"type":"ping"}`},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`},
		{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"f","input":{}}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"a\":1}"}}`},
		{"content_block_stop", `{"type":"content_block_stop","index":1}`},
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":4}}`},
		{"message_stop", `{"type":"message_stop"}`},
	}
	for i, ev := range events {
		frames, _, err := st.Feed(ev[0], []byte(ev[1]))
		if err != nil {
			t.Fatalf("Feed(%s): %v", ev[0], err)
		}
		if len(frames) > 0 && firstAt < 0 {
			firstAt = i
		}
		all = append(all, frames...)
	}
	tail, err := st.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	evs := parseResponsesFrames(t, append(all, tail...))
	checkSequence(t, evs)
	// message_start and the ping commit nothing; the first text does.
	if firstAt != 3 {
		t.Fatalf("first frames came with event %d, want 3", firstAt)
	}
	names := strings.Join(eventNames(evs), ",")
	for _, want := range []string{"response.created,response.in_progress,response.output_item.added", "response.output_text.delta", "response.function_call_arguments.delta", "response.completed"} {
		if !strings.Contains(names, want) {
			t.Fatalf("missing %q in %v", want, names)
		}
	}
	if strings.Count(names, "response.completed") != 1 || strings.Contains(names, "response.failed") {
		t.Fatalf("exactly one terminal event expected: %v", names)
	}
	final := evs[len(evs)-1].data["response"].(map[string]any)
	output := final["output"].([]any)
	if len(output) != 2 || output[1].(map[string]any)["call_id"] != "toolu_1" || output[1].(map[string]any)["arguments"] != `{"a":1}` || final["model"] != "claude-opus-5-5" {
		t.Fatalf("final response: %v", final)
	}
	if u := final["usage"].(map[string]any); u["input_tokens"].(float64) != 9 || u["output_tokens"].(float64) != 4 {
		t.Fatalf("usage: %v", u)
	}
	if in, out, ok := st.Usage(); !ok || in != 9 || out != 4 {
		t.Fatalf("Usage() = %d %d %v", in, out, ok)
	}

	// An Anthropic error event becomes a failed response and an UpstreamError.
	st = tr.Stream("")
	if _, _, err := st.Feed("message_start", []byte(events[0][1])); err != nil {
		t.Fatalf("Feed: %v", err)
	}
	frames, _, err := st.Feed("error", []byte(`{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`))
	var upErr *UpstreamError
	if !errors.As(err, &upErr) {
		t.Fatalf("anthropic error event: %v", err)
	}
	if evs := parseResponsesFrames(t, frames); len(evs) == 0 || evs[len(evs)-1].name != "response.failed" {
		t.Fatalf("error frames: %v", eventNames(evs))
	}

	// A truncated Anthropic stream is reported, once content has been sent.
	st = tr.Stream("")
	for _, ev := range events[:4] {
		if _, _, err := st.Feed(ev[0], []byte(ev[1])); err != nil {
			t.Fatalf("Feed: %v", err)
		}
	}
	frames, err = st.Finish()
	if !errors.Is(err, ErrStreamTruncated) {
		t.Fatalf("truncated anthropic stream: %v", err)
	}
	if evs := parseResponsesFrames(t, frames); len(evs) == 0 || evs[len(evs)-1].name != "response.failed" {
		t.Fatalf("truncated stream frames: %v", eventNames(evs))
	}
}

// tool_choice allowed_tools limits the turn to a subset of the declared tools. The
// subset is what gets sent, so the model cannot call a tool the caller left out, and
// the mode is carried as it is.
func TestResponsesAllowedToolsLimitsTheToolsSent(t *testing.T) {
	const tools = `"tools":[{"type":"function","name":"read"},{"type":"function","name":"write"},{"type":"function","name":"delete"}]`
	sentTools := func(m map[string]any) []string {
		var names []string
		list, _ := m["tools"].([]any)
		for _, raw := range list {
			names = append(names, raw.(map[string]any)["function"].(map[string]any)["name"].(string))
		}
		return names
	}
	for _, upstream := range []string{OpenAI, Anthropic} {
		for _, mode := range []string{"auto", "required", "none"} {
			tr, out, err := TranslateResponsesRequest([]byte(`{"input":"hi",`+tools+`,"parallel_tool_calls":false,
				"tool_choice":{"type":"allowed_tools","mode":"`+mode+`","tools":[{"type":"function","name":"read"},{"type":"function","name":"write"}]}}`), OpenAI, "m", nil)
			if err != nil {
				t.Fatalf("%s/%s: %v", upstream, mode, err)
			}
			m := decodeTranslatable(t, out)
			if got := sentTools(m); strings.Join(got, ",") != "read,write" {
				t.Fatalf("mode %s: tools sent = %v, want only the allowed ones", mode, got)
			}
			if m["tool_choice"] != mode {
				t.Fatalf("mode %s: tool_choice = %v", mode, m["tool_choice"])
			}
			// The Response still echoes the tools and choice the client declared.
			resp, err := tr.Response([]byte(`{"model":"m","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`), "")
			if err != nil {
				t.Fatalf("Response: %v", err)
			}
			echoed := decodeResponse(t, resp)
			if len(echoed["tools"].([]any)) != 3 || echoed["tool_choice"].(map[string]any)["type"] != "allowed_tools" {
				t.Fatalf("echo: %v / %v", echoed["tools"], echoed["tool_choice"])
			}
		}
		// The same cut reaches an Anthropic upstream.
		_, out, err := TranslateResponsesRequest([]byte(`{"input":"hi",`+tools+`,
			"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"read"}]}}`), Anthropic, "claude-opus-5-5", nil)
		if err != nil {
			t.Fatalf("anthropic: %v", err)
		}
		if list := decodeTranslatable(t, out)["tools"].([]any); len(list) != 1 || list[0].(map[string]any)["name"] != "read" {
			t.Fatalf("anthropic tools sent = %v", list)
		}
	}

	// Nothing allowed: no tools go out at all.
	_, m := translateResponses(t, OpenAI, "m", `{"input":"hi",`+tools+`,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[]}}`, nil)
	if m["tools"] != nil || m["tool_choice"] != nil || m["parallel_tool_calls"] != nil {
		t.Fatalf("an empty allowlist must send no tools: %v", m)
	}

	for body, want := range map[string]string{
		`{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"nope"}]}`: "not among the tools",
		`{"type":"allowed_tools","mode":"auto","tools":[{"type":"web_search"}]}`:             `"web_search"`,
		`{"type":"allowed_tools","mode":"sometimes","tools":[]}`:                             `"sometimes"`,
		`{"type":"allowed_tools","tools":[{"type":"function","name":"read"}]}`:               "mode",
		`{"type":"allowed_tools","mode":"required","tools":[]}`:                              "allows no tools",
	} {
		_, _, err := TranslateResponsesRequest([]byte(`{"input":"hi",`+tools+`,"tool_choice":`+body+`}`), OpenAI, "m", nil)
		if !errors.Is(err, ErrUntranslatable) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want ErrUntranslatable containing %q, got %v", body, want, err)
		}
	}
}

// When a response is cut short it is the last output item that is incomplete; a
// truncated function call must not be reported as completed.
func TestResponsesItemStatusWhenCutShort(t *testing.T) {
	tr, _ := translateResponses(t, OpenAI, "m", `{"input":"hi"}`, nil)
	statuses := func(resp map[string]any) string {
		var out []string
		for _, raw := range resp["output"].([]any) {
			out = append(out, raw.(map[string]any)["status"].(string))
		}
		return strings.Join(out, ",")
	}

	out, err := tr.Response([]byte(`{"model":"m","choices":[{"message":{"role":"assistant","content":"Calling.",
		"tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{}"}},{"id":"b","type":"function","function":{"name":"g","arguments":"{\"city\":\"Os"}}]},
		"finish_reason":"length"}]}`), "")
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if m := decodeResponse(t, out); m["status"] != "incomplete" || statuses(m) != "completed,completed,incomplete" {
		t.Fatalf("non-streaming: status=%v items=%s", m["status"], statuses(m))
	}
	out, _ = tr.Response([]byte(`{"model":"m","choices":[{"message":{"role":"assistant","content":"cut"},"finish_reason":"length"}]}`), "")
	if m := decodeResponse(t, out); statuses(m) != "incomplete" {
		t.Fatalf("non-streaming text only: items=%s", statuses(m))
	}
	out, _ = tr.Response([]byte(`{"model":"m","choices":[{"message":{"role":"assistant","content":"done","tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`), "")
	if m := decodeResponse(t, out); statuses(m) != "completed,completed" {
		t.Fatalf("non-streaming complete: items=%s", statuses(m))
	}

	// Streaming, truncated in the second function call's arguments.
	evs, _ := feedAll(t, tr.Stream(""),
		`{"model":"m","choices":[{"delta":{"content":"Calling."}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"f","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"b","function":{"name":"g","arguments":"{\"city\":\"Os"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"length"}]}`, `[DONE]`)
	last := evs[len(evs)-1]
	if last.name != "response.incomplete" || statuses(last.data["response"].(map[string]any)) != "completed,completed,incomplete" {
		t.Fatalf("streaming: %s items=%s", last.name, statuses(last.data["response"].(map[string]any)))
	}
	var doneStatuses []string
	for _, e := range evs {
		if e.name == "response.output_item.done" {
			doneStatuses = append(doneStatuses, e.data["item"].(map[string]any)["status"].(string))
		}
	}
	if strings.Join(doneStatuses, ",") != "completed,completed,incomplete" {
		t.Fatalf("output_item.done statuses = %v", doneStatuses)
	}

	// A stream that fails mid-item: what was closed stays completed, what was open is
	// incomplete, and neither is reported as completed after the fact.
	st := tr.Stream("")
	for _, c := range []string{
		`{"model":"m","choices":[{"delta":{"content":"Calling."}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"f","arguments":"{\"x"}}]}}]}`,
	} {
		if _, _, err := st.Feed("", []byte(c)); err != nil {
			t.Fatalf("Feed: %v", err)
		}
	}
	frames, _, err := st.Feed("", []byte(`{"error":{"message":"boom"}}`))
	if err == nil {
		t.Fatalf("expected an upstream error")
	}
	failed := parseResponsesFrames(t, frames)
	resp := failed[len(failed)-1].data["response"].(map[string]any)
	if resp["status"] != "failed" || statuses(resp) != "completed,incomplete" {
		t.Fatalf("failed stream: status=%v items=%s", resp["status"], statuses(resp))
	}
	if args := resp["output"].([]any)[1].(map[string]any)["arguments"]; args != `{"x` {
		t.Fatalf("the partial arguments received so far must be reported: %v", args)
	}
}

// A blank string is not a value, here as in request inspection, and when several
// untranslatable fields are set the error names the same one every time.
func TestResponsesBlankAndRepeatedFields(t *testing.T) {
	if _, _, err := TranslateResponsesRequest([]byte(`{"input":"hi","previous_response_id":"","conversation":"  ","prompt":null,"instructions":""}`), OpenAI, "m", nil); err != nil {
		t.Fatalf("blank fields must not make a request untranslatable: %v", err)
	}
	for i := 0; i < 50; i++ {
		_, _, err := TranslateResponsesRequest([]byte(`{"input":"hi","prompt":{"id":"p"},"conversation":"c","previous_response_id":"r"}`), OpenAI, "m", nil)
		if err == nil || !strings.Contains(err.Error(), "previous_response_id") {
			t.Fatalf("the error must name previous_response_id every time, got %v", err)
		}
	}
}
