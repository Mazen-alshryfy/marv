package tokenest

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestInspectBodyResponsesStringInput(t *testing.T) {
	est := New()
	body := []byte(`{
		"model": "virtual/coder",
		"stream": true,
		"instructions": "You are a helpful systems engineer.",
		"input": "Explain how Linux epoll edge-triggered mode works.",
		"max_output_tokens": 2048.0,
		"tools": [{"type":"function","name":"run_cmd","parameters":{"type":"object"}}],
		"text": {
			"format": {
				"type": "json_schema",
				"name": "explanation",
				"schema": {"type":"object"}
			}
		}
	}`)

	ins, err := est.InspectBody(body)
	if err != nil {
		t.Fatalf("InspectBody: %v", err)
	}
	if ins.Model != "virtual/coder" || !ins.Stream {
		t.Fatalf("unexpected model/stream: %+v", ins)
	}
	if ins.Capabilities.RequestedMaxOutput != 2048 {
		t.Fatalf("expected max_output_tokens=2048, got %d", ins.Capabilities.RequestedMaxOutput)
	}
	if !ins.Capabilities.HasTools || !ins.Capabilities.HasStructuredOutput || ins.Capabilities.HasImages {
		t.Fatalf("unexpected capabilities: %+v", ins.Capabilities)
	}
	if ins.UserTurns != 1 {
		t.Fatalf("expected UserTurns=1, got %d", ins.UserTurns)
	}
	if ins.Capabilities.EstimatedInputTokens <= 0 {
		t.Fatalf("expected positive estimated input tokens, got %d", ins.Capabilities.EstimatedInputTokens)
	}
	if !strings.Contains(ins.ClassifierExcerpt, "epoll edge-triggered") {
		t.Fatalf("expected user input in classifier excerpt, got %q", ins.ClassifierExcerpt)
	}
	if ins.SessionHint != "" {
		t.Fatalf("expected empty SessionHint for single-turn request without explicit key, got %q", ins.SessionHint)
	}

	// text.format.type == "json_object" is JSON mode, NOT schema-constrained decoding.
	jsonMode := []byte(`{
		"model": "virtual/coder",
		"input": "Return JSON",
		"text": {"format": {"type": "json_object"}}
	}`)
	insMode, err := est.InspectBody(jsonMode)
	if err != nil {
		t.Fatalf("InspectBody json_object: %v", err)
	}
	if insMode.Capabilities.HasStructuredOutput {
		t.Fatalf("json_object text.format must not set HasStructuredOutput")
	}

	// Flat Responses function tool with strict: true DOES require structured outputs.
	strictTool := []byte(`{
		"model": "virtual/coder",
		"input": "Check weather",
		"tools": [{"type":"function","name":"get_weather","strict":true,"parameters":{"type":"object"}}]
	}`)
	insStrict, err := est.InspectBody(strictTool)
	if err != nil {
		t.Fatalf("InspectBody strict tool: %v", err)
	}
	if !insStrict.Capabilities.HasTools || !insStrict.Capabilities.HasStructuredOutput {
		t.Fatalf("expected strict flat tool to set HasTools+HasStructuredOutput, got %+v", insStrict.Capabilities)
	}
}

func TestInspectBodyResponsesArrayInputMultimodalAndToolOutputs(t *testing.T) {
	est := New()
	bigOutput := strings.Repeat("line of build output from compiler\n", 4000)

	body := []byte(fmt.Sprintf(`{
		"model": "virtual/coder",
		"instructions": "Sys prompt A",
		"max_output_tokens": 1024,
		"input": [
			{"type":"message","role":"developer","content":"Be brief."},
			{"type":"message","role":"user","content":[
				{"type":"input_text","text":"What failed in this screenshot?"},
				{"type":"input_image","image_url":"data:image/png;base64,%s"}
			]},
			{"type":"message","role":"assistant","content":[
				{"type":"output_text","text":"Let me inspect the build logs."}
			]},
			{"type":"function_call","call_id":"call_1","name":"read_log","arguments":"{\"path\":\"build.log\"}"},
			{"type":"function_call_output","call_id":"call_1","output":%q},
			{"type":"computer_call_output","call_id":"call_2","output":{"type":"computer_screenshot","image_url":"data:image/png;base64,%s"}},
			{"type":"message","role":"user","content":"Now summarize the root cause."}
		]
	}`, strings.Repeat("A", 4000), bigOutput, strings.Repeat("B", 4000)))

	ins, err := est.InspectBody(body)
	if err != nil {
		t.Fatalf("InspectBody: %v", err)
	}
	if !ins.Capabilities.HasImages {
		t.Fatalf("expected HasImages=true for input_image and computer_screenshot")
	}
	// Two images (input_image + computer_screenshot) + large function_call_output text.
	if ins.Capabilities.EstimatedInputTokens < 2*defaultImageTokenBudget+10000 {
		t.Fatalf("expected image budgets + large tool output tokens, got %d", ins.Capabilities.EstimatedInputTokens)
	}
	if ins.UserTurns != 2 {
		t.Fatalf("expected UserTurns=2, got %d", ins.UserTurns)
	}
	if strings.Contains(ins.ClassifierExcerpt, "AAAA") || strings.Contains(ins.ClassifierExcerpt, "BBBB") {
		t.Fatalf("base64 data leaked into classifier excerpt: %q", ins.ClassifierExcerpt)
	}
	if !strings.Contains(ins.ClassifierExcerpt, "images=2") {
		t.Fatalf("expected images=2 in classifier excerpt, got %q", ins.ClassifierExcerpt)
	}
	if !strings.HasPrefix(ins.SessionHint, "turn0:") {
		t.Fatalf("expected multi-turn turn0: session hint, got %q", ins.SessionHint)
	}

	// Changing top-level `instructions` must produce a distinct turn0: session hint.
	bodyB := strings.Replace(string(body), "Sys prompt A", "Sys prompt B", 1)
	insB, err := est.InspectBody([]byte(bodyB))
	if err != nil {
		t.Fatalf("InspectBody B: %v", err)
	}
	if !strings.HasPrefix(insB.SessionHint, "turn0:") || insB.SessionHint == ins.SessionHint {
		t.Fatalf("expected distinct turn0: hashes when instructions differ: A=%q B=%q", ins.SessionHint, insB.SessionHint)
	}
}

func TestInspectBodyResponsesSessionHintsAndPreviousResponseID(t *testing.T) {
	est := New()

	// prompt_cache_key takes top precedence on Responses payloads.
	insPCK, err := est.InspectBody([]byte(`{
		"model": "virtual/coder",
		"prompt_cache_key": "conv-abc-123",
		"previous_response_id": "resp_prev_1",
		"input": "continue"
	}`))
	if err != nil {
		t.Fatalf("InspectBody pck: %v", err)
	}
	if !strings.HasPrefix(insPCK.SessionHint, "pck:") {
		t.Fatalf("expected pck: session hint, got %q", insPCK.SessionHint)
	}

	// metadata.session_id works on Responses payloads.
	insMeta, err := est.InspectBody([]byte(`{
		"model": "virtual/coder",
		"metadata": {"session_id": "sess-99"},
		"input": "hello"
	}`))
	if err != nil {
		t.Fatalf("InspectBody meta: %v", err)
	}
	if !strings.HasPrefix(insMeta.SessionHint, "meta:") {
		t.Fatalf("expected meta: session hint, got %q", insMeta.SessionHint)
	}

	// function_call_output with nested content-part array containing input_image.
	insNested, err := est.InspectBody([]byte(`{
		"model": "virtual/coder",
		"input": [
			{"type":"function_call_output","call_id":"c1","output":[
				{"type":"input_text","text":"rendered chart"},
				{"type":"input_image","image_url":"https://example.com/chart.png"}
			]}
		]
	}`))
	if err != nil {
		t.Fatalf("InspectBody nested function_call_output: %v", err)
	}
	if !insNested.Capabilities.HasImages {
		t.Fatalf("expected nested input_image inside function_call_output to set HasImages=true")
	}
}

// A data URI inside a *text* field is ordinary text to the model and costs tokens; only
// media fields may drop their payload. This covers the endpoints that predate /v1/responses.
func TestInspectBodyDataURIInTextIsCounted(t *testing.T) {
	est := New()
	payload := strings.Repeat("QUJD", 80_000) // ~320 KB of base64
	uri := "data:text/plain;base64," + payload
	cases := map[string]string{
		"chat string content": fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":%q}]}`, "decode "+uri),
		"chat text part":      fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":%q}]}]}`, "decode "+uri),
		"anthropic text":      fmt.Sprintf(`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"text","text":%q}]}]}`, "decode "+uri),
		"responses input":     fmt.Sprintf(`{"model":"m","input":%q}`, "decode "+uri),
		"responses item text": fmt.Sprintf(`{"model":"m","input":[{"role":"user","content":[{"type":"input_text","text":%q}]}]}`, "decode "+uri),
	}
	want := est.EstimateText("decode " + uri)
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			ins, err := est.InspectBody([]byte(body))
			if err != nil {
				t.Fatalf("InspectBody: %v", err)
			}
			if ins.Capabilities.EstimatedInputTokens < want {
				t.Fatalf("estimate %d is below the text's own estimate %d: data URI text was stripped", ins.Capabilities.EstimatedInputTokens, want)
			}
		})
	}
}

// Excerpts go to a classifier model: no embedded base64 payload may reach them, whichever
// endpoint the text came from.
func TestClassifierExcerptStripsDataURIs(t *testing.T) {
	est := New()
	payload := strings.Repeat("Wlla", 200)
	uri := "data:text/plain;base64," + payload
	bodies := map[string]string{
		"responses input": fmt.Sprintf(`{"model":"m","input":%q}`, "decode "+uri),
		"responses items": fmt.Sprintf(`{"model":"m","input":[{"role":"user","content":"first"},{"role":"user","content":[{"type":"input_text","text":%q}]}]}`, "decode "+uri),
		"chat":            fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":%q},{"role":"user","content":"latest"}]}`, "decode "+uri),
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			ins, err := est.InspectBody([]byte(body))
			if err != nil {
				t.Fatalf("InspectBody: %v", err)
			}
			if strings.Contains(ins.ClassifierExcerpt, "WllaWlla") {
				t.Fatalf("base64 payload leaked into classifier excerpt: %q", ins.ClassifierExcerpt)
			}
			if !strings.Contains(ins.ClassifierExcerpt, "decode data:stripped;base64,") {
				t.Fatalf("expected stripped data URI marker in excerpt, got %q", ins.ClassifierExcerpt)
			}
		})
	}
}

// Opaque Responses fields are not prompt text: replayed reasoning `encrypted_content`, the
// bare-base64 `result` of an image_generation_call (an image), and item bookkeeping.
func TestInspectBodyResponsesOpaqueFields(t *testing.T) {
	est := New()
	blob := strings.Repeat("gAAAAABo", 40_000) // ~320 KB

	reasoning := fmt.Sprintf(`{"model":"m","input":[
		{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"thought"}],"encrypted_content":%q},
		{"role":"user","content":"next"}]}`, blob)
	ins, err := est.InspectBody([]byte(reasoning))
	if err != nil {
		t.Fatalf("InspectBody reasoning: %v", err)
	}
	if ins.Capabilities.EstimatedInputTokens > 200 {
		t.Fatalf("encrypted_content counted as prompt text: estimate %d", ins.Capabilities.EstimatedInputTokens)
	}

	imageGen := fmt.Sprintf(`{"model":"m","input":[
		{"type":"image_generation_call","id":"ig_1","status":"completed","result":%q},
		{"role":"user","content":"make it blue"}]}`, blob)
	ins, err = est.InspectBody([]byte(imageGen))
	if err != nil {
		t.Fatalf("InspectBody image_generation_call: %v", err)
	}
	if !ins.Capabilities.HasImages {
		t.Fatalf("expected image_generation_call result to count as an image")
	}
	if ins.Capabilities.EstimatedInputTokens > defaultImageTokenBudget+200 {
		t.Fatalf("image_generation_call result counted as prompt text: estimate %d", ins.Capabilities.EstimatedInputTokens)
	}
}

// Object-valued `content` on chat and Anthropic messages keeps the raw-JSON estimate it had
// before /v1/responses; only Responses `output` gets single-object handling.
func TestInspectObjectContentKeepsRawEstimate(t *testing.T) {
	est := New()
	content := `{"type":"text","text":"` + strings.Repeat("object content words ", 200) + `","cache_control":{"type":"ephemeral"}}`
	msg := `{"role":"user","content":` + content + `}`
	toks, _, _, _ := est.inspectMessageOrItem([]byte(msg))
	if want := 4 + est.estimateRawWithoutBase64([]byte(content)); toks != want {
		t.Fatalf("object content estimate = %d, want raw-JSON estimate %d", toks, want)
	}

	// Responses computer_call_output still treats its single-object output as a screenshot.
	item := `{"type":"computer_call_output","call_id":"c","output":{"type":"computer_screenshot","image_url":"https://example.com/s.png"}}`
	if _, imgs, _, _ := est.inspectMessageOrItem([]byte(item)); imgs != 1 {
		t.Fatalf("expected computer_screenshot output to count as one image, got %d", imgs)
	}
}

func TestInspectBodyResponsesFeatures(t *testing.T) {
	est := New()
	cases := []struct {
		name         string
		body         string
		stateful     bool
		background   bool
		networkTools int
	}{
		{"plain", `{"model":"m","input":"hi"}`, false, false, 0},
		{"previous_response_id", `{"model":"m","previous_response_id":"resp_1","input":"continue"}`, true, false, 0},
		{"empty previous_response_id", `{"model":"m","previous_response_id":"","input":"x"}`, false, false, 0},
		{"conversation string", `{"model":"m","conversation":"conv_1","input":"x"}`, true, false, 0},
		{"conversation object", `{"model":"m","conversation":{"id":"conv_1"},"input":"x"}`, true, false, 0},
		{"item_reference", `{"model":"m","input":[{"type":"item_reference","id":"msg_1"},{"role":"user","content":"x"}]}`, true, false, 0},
		{"background", `{"model":"m","background":true,"input":"x"}`, false, true, 0},
		{"background false", `{"model":"m","background":false,"input":"x"}`, false, false, 0},
		{"network tools", `{"model":"m","input":"x","tools":[{"type":"web_search"},{"type":"web_search_preview"},{"type":"mcp","server_url":"https://x"},{"type":"function","name":"f"},{"type":"file_search"}]}`, false, false, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ins, err := est.InspectBody([]byte(tc.body))
			if err != nil {
				t.Fatalf("InspectBody: %v", err)
			}
			r := ins.Responses
			if r.Stateful != tc.stateful || r.Background != tc.background || len(r.NetworkTools) != tc.networkTools {
				t.Fatalf("got %+v, want stateful=%v background=%v networkTools=%d", r, tc.stateful, tc.background, tc.networkTools)
			}
		})
	}
}

// HostedTools lists each built-in tool type once, in first-use order: everything but the
// client-executed function and custom tools, and tools with no usable type.
func TestInspectResponsesHostedTools(t *testing.T) {
	est := New()
	ins, err := est.InspectBody([]byte(`{"model":"m","input":"x","tools":[
		{"type":"web_search_preview"},{"type":"function","name":"f"},{"type":"mcp","server_url":"https://x"},
		{"type":"custom","name":"c"},{"type":"web_search_preview"},{"type":"code_interpreter"},
		{"name":"untyped"},{"type":7},{"type":""},"not an object"]}`))
	if err != nil {
		t.Fatalf("InspectBody: %v", err)
	}
	want := []string{"web_search_preview", "mcp", "code_interpreter"}
	if got := ins.Responses.HostedTools; !slices.Equal(got, want) {
		t.Fatalf("HostedTools = %v, want %v", got, want)
	}
	ins, err = est.InspectBody([]byte(`{"model":"m","input":"x","tools":[{"type":"function","name":"f"}]}`))
	if err != nil {
		t.Fatalf("InspectBody: %v", err)
	}
	if len(ins.Responses.HostedTools) != 0 {
		t.Fatalf("function tools are not hosted tools: %v", ins.Responses.HostedTools)
	}
	// A custom tool is not a hosted tool, but it is flagged: only the Responses API has
	// them. An explicit store: true is flagged too; leaving store out, or false, is not.
	for body, want := range map[string][2]bool{
		`{"model":"m","input":"x","tools":[{"type":"custom","name":"c"}]}`:                {true, false},
		`{"model":"m","input":"x","tools":[{"type":"function","name":"f"}],"store":true}`: {false, true},
		`{"model":"m","input":"x","store":false}`:                                         {false, false},
		`{"model":"m","input":"x","store":"true"}`:                                        {false, false},
		`{"model":"m","input":"x"}`:                                                       {false, false},
	} {
		ins, err := est.InspectBody([]byte(body))
		if err != nil {
			t.Fatalf("InspectBody: %v", err)
		}
		if got := [2]bool{ins.Responses.CustomTools, ins.Responses.StoreRequested}; got != want {
			t.Errorf("%s: custom/store = %v, want %v", body, got, want)
		}
		if len(ins.Responses.HostedTools) != 0 {
			t.Errorf("%s: custom and function tools are not hosted tools: %v", body, ins.Responses.HostedTools)
		}
	}
}

// The IDs of the state a request continues are read out for routing.
func TestInspectBodyReadsResponsesStateIDs(t *testing.T) {
	est := New()
	for body, want := range map[string][2]string{
		`{"model":"m","input":"x","previous_response_id":" resp_1 "}`:                    {"resp_1", ""},
		`{"model":"m","input":"x","conversation":"conv_1"}`:                              {"", "conv_1"},
		`{"model":"m","input":"x","conversation":{"id":"conv_2"}}`:                       {"", "conv_2"},
		`{"model":"m","input":"x","previous_response_id":null,"conversation":""}`:        {"", ""},
		`{"model":"m","input":"x","previous_response_id":7,"conversation":{"name":"x"}}`: {"", ""},
		`{"model":"m","input":[{"type":"item_reference","id":"msg_1"}]}`:                 {"", ""},
		`{"model":"m","input":"x"}`:                                                      {"", ""},
	} {
		ins, err := est.InspectBody([]byte(body))
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if got := [2]string{ins.Responses.PreviousResponseID, ins.Responses.ConversationID}; got != want {
			t.Errorf("%s: previous/conversation = %q, want %q", body, got, want)
		}
	}
}

// A /v1/systemone body's input is its `state` and `questions`; both count toward the
// estimate, so context-window pruning applies to those requests too.
func TestInspectBodyCountsSystemOneInput(t *testing.T) {
	est := New()
	estimate := func(body string) int {
		t.Helper()
		ins, err := est.InspectBody([]byte(body))
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		return ins.Capabilities.EstimatedInputTokens
	}
	state := strings.Repeat("the quick brown fox jumps over the lazy dog ", 400)
	questions := `{"q":{"type":"choice","instructions":"pick one","criteria":{"a":"first option","b":"second option"}}}`
	empty := estimate(`{"model":"m","state":"","questions":{}}`)
	withState := estimate(`{"model":"m","state":"` + state + `","questions":{}}`)
	withBoth := estimate(`{"model":"m","state":"` + state + `","questions":` + questions + `}`)
	if withState-empty < 2000 {
		t.Fatalf("state is not counted: %d tokens with it, %d without", withState, empty)
	}
	if withBoth <= withState {
		t.Fatalf("questions are not counted: %d with, %d without", withBoth, withState)
	}
	// A chat body with a stray `state` field is not a SystemOne request.
	chat := `"messages":[{"role":"user","content":"hi"}]`
	if a, b := estimate(`{"model":"m",`+chat+`}`), estimate(`{"model":"m","state":"`+state+`",`+chat+`}`); a != b {
		t.Fatalf("`state` on a chat body changed the estimate: %d vs %d", a, b)
	}
}
