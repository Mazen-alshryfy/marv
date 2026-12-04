package tokenest

import (
	"fmt"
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
