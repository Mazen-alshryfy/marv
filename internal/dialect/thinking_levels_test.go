package dialect

import (
	"encoding/json"
	"testing"
)

// decodeTranslatable decodes a translated request body, failing the test on error.
func decodeTranslatable(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("decode translated body: %v (%s)", err, body)
	}
	return m
}

// effortOf returns output_config.effort of a translated Anthropic request ("" when absent).
func effortOf(t *testing.T, m map[string]any) string {
	t.Helper()
	oc, _ := m["output_config"].(map[string]any)
	if oc == nil {
		return ""
	}
	e, _ := oc["effort"].(string)
	return e
}

func TestOpenAIToAnthropicThinkingLevelMapping(t *testing.T) {
	body := `{"model":"claude-opus-5-5","reasoning_effort":"high","messages":[{"role":"user","content":"q"}]}`

	t.Run("nearest-ties-up into declared levels", func(t *testing.T) {
		var gotReq, gotEff string
		opts := &RequestOptions{
			ThinkingLevels: []string{"medium", "xhigh"},
			OnThinkingAdjustment: func(requested, effective string) {
				gotReq, gotEff = requested, effective
			},
		}
		out, err := TranslateRequest(OpenAI, Anthropic, []byte(body), "claude-opus-5-5", opts)
		if err != nil {
			t.Fatalf("TranslateRequest: %v", err)
		}
		if got := effortOf(t, decodeTranslatable(t, out)); got != "xhigh" {
			t.Fatalf("requested high on {medium,xhigh}: effort = %q, want xhigh (nearest, ties up)", got)
		}
		if gotReq != "high" || gotEff != "xhigh" {
			t.Fatalf("adjustment hook: got (%q,%q), want (high,xhigh)", gotReq, gotEff)
		}
	})

	t.Run("undeclared levels keep the xhigh-to-high downgrade", func(t *testing.T) {
		var gotReq, gotEff string
		opts := &RequestOptions{OnThinkingAdjustment: func(requested, effective string) {
			gotReq, gotEff = requested, effective
		}}
		out, err := TranslateRequest(OpenAI, Anthropic,
			[]byte(`{"reasoning_effort":"xhigh","messages":[{"role":"user","content":"q"}]}`), "claude-opus-5-5", opts)
		if err != nil {
			t.Fatalf("TranslateRequest: %v", err)
		}
		if got := effortOf(t, decodeTranslatable(t, out)); got != "high" {
			t.Fatalf("xhigh with undeclared levels: effort = %q, want high", got)
		}
		if gotReq != "xhigh" || gotEff != "high" {
			t.Fatalf("adjustment hook: got (%q,%q), want (xhigh,high)", gotReq, gotEff)
		}
	})

	t.Run("declared xhigh passes through", func(t *testing.T) {
		called := false
		opts := &RequestOptions{
			ThinkingLevels: []string{"low", "medium", "high", "xhigh"},
			OnThinkingAdjustment: func(string, string) {
				called = true
			},
		}
		out, err := TranslateRequest(OpenAI, Anthropic,
			[]byte(`{"reasoning_effort":"xhigh","messages":[{"role":"user","content":"q"}]}`), "claude-opus-5-5", opts)
		if err != nil {
			t.Fatalf("TranslateRequest: %v", err)
		}
		if got := effortOf(t, decodeTranslatable(t, out)); got != "xhigh" {
			t.Fatalf("xhigh with xhigh declared: effort = %q, want xhigh", got)
		}
		if called {
			t.Fatal("adjustment hook must not fire when the level is supported")
		}
	})

	t.Run("max maps to xhigh when declared", func(t *testing.T) {
		out, err := TranslateRequest(OpenAI, Anthropic,
			[]byte(`{"reasoning_effort":"max","messages":[{"role":"user","content":"q"}]}`), "claude-opus-5-5",
			&RequestOptions{ThinkingLevels: []string{"low", "medium", "high", "xhigh"}})
		if err != nil {
			t.Fatalf("TranslateRequest: %v", err)
		}
		if got := effortOf(t, decodeTranslatable(t, out)); got != "xhigh" {
			t.Fatalf("max with xhigh declared: effort = %q, want xhigh", got)
		}
	})

	t.Run("budget-only request is mapped through the same policy", func(t *testing.T) {
		var gotReq, gotEff string
		opts := &RequestOptions{
			ThinkingLevels: []string{"medium", "xhigh"},
			OnThinkingAdjustment: func(requested, effective string) {
				gotReq, gotEff = requested, effective
			},
		}
		// No reasoning_effort: the candidate comes from the budget ladder (16384 ->
		// high), then maps onto {medium, xhigh} like an explicit request would.
		out, err := TranslateRequest(OpenAI, Anthropic, []byte(`{
			"reasoning": {"max_tokens": 16384},
			"messages": [{"role":"user","content":"q"}]
		}`), "claude-opus-5-5", opts)
		if err != nil {
			t.Fatalf("TranslateRequest: %v", err)
		}
		if got := effortOf(t, decodeTranslatable(t, out)); got != "xhigh" {
			t.Fatalf("budget-only on {medium,xhigh}: effort = %q, want xhigh; body must not carry an unsupported level", got)
		}
		if gotReq != "high" || gotEff != "xhigh" {
			t.Fatalf("adjustment hook: got (%q,%q), want (high,xhigh)", gotReq, gotEff)
		}
	})

	t.Run("effort none with a budget falls back to the budget ladder", func(t *testing.T) {
		// reasoning.effort "none" alongside reasoning.max_tokens: "none" never becomes
		// an output_config.effort value beside adaptive thinking, so the budget wins.
		out, err := TranslateRequest(OpenAI, Anthropic, []byte(`{
			"reasoning": {"effort": "none", "max_tokens": 4096},
			"messages": [{"role":"user","content":"q"}]
		}`), "claude-opus-5-5", &RequestOptions{ThinkingLevels: []string{"low", "medium", "high"}})
		if err != nil {
			t.Fatalf("TranslateRequest: %v", err)
		}
		if got := effortOf(t, decodeTranslatable(t, out)); got != "medium" {
			t.Fatalf("none+budget: effort = %q, want medium (budget ladder); body: %s", got, out)
		}
	})
}

func TestAnthropicToOpenAIThinkingLevelMapping(t *testing.T) {
	t.Run("xhigh folds to high with undeclared levels", func(t *testing.T) {
		var gotReq, gotEff string
		opts := &RequestOptions{OnThinkingAdjustment: func(requested, effective string) {
			gotReq, gotEff = requested, effective
		}}
		out, err := TranslateRequest(Anthropic, OpenAI, []byte(`{
			"max_tokens": 1024,
			"output_config": {"effort": "xhigh"},
			"messages": [{"role":"user","content":"q"}]
		}`), "gpt-5", opts)
		if err != nil {
			t.Fatalf("TranslateRequest: %v", err)
		}
		m := decodeTranslatable(t, out)
		if m["reasoning_effort"] != "high" {
			t.Fatalf("xhigh with undeclared levels: reasoning_effort = %v, want high", m["reasoning_effort"])
		}
		if gotReq != "xhigh" || gotEff != "high" {
			t.Fatalf("adjustment hook: got (%q,%q), want (xhigh,high)", gotReq, gotEff)
		}
	})

	t.Run("xhigh passes when the upstream declares it", func(t *testing.T) {
		out, err := TranslateRequest(Anthropic, OpenAI, []byte(`{
			"max_tokens": 1024,
			"output_config": {"effort": "xhigh"},
			"messages": [{"role":"user","content":"q"}]
		}`), "some-xhigh-model", &RequestOptions{ThinkingLevels: []string{"low", "medium", "high", "xhigh"}})
		if err != nil {
			t.Fatalf("TranslateRequest: %v", err)
		}
		if m := decodeTranslatable(t, out); m["reasoning_effort"] != "xhigh" {
			t.Fatalf("declared xhigh: reasoning_effort = %v, want xhigh", m["reasoning_effort"])
		}
	})

	t.Run("budget-derived level is constrained to declared set", func(t *testing.T) {
		var gotReq, gotEff string
		opts := &RequestOptions{
			ThinkingLevels: []string{"low", "high"},
			OnThinkingAdjustment: func(requested, effective string) {
				gotReq, gotEff = requested, effective
			},
		}
		out, err := TranslateRequest(Anthropic, OpenAI, []byte(`{
			"max_tokens": 1024,
			"thinking": {"type": "enabled", "budget_tokens": 4096},
			"messages": [{"role":"user","content":"q"}]
		}`), "no-medium-model", opts)
		if err != nil {
			t.Fatalf("TranslateRequest: %v", err)
		}
		if m := decodeTranslatable(t, out); m["reasoning_effort"] != "high" {
			t.Fatalf("medium on {low,high}: reasoning_effort = %v, want high (tie up)", m["reasoning_effort"])
		}
		if gotReq != "medium" || gotEff != "high" {
			t.Fatalf("adjustment hook: got (%q,%q), want (medium,high)", gotReq, gotEff)
		}
	})

	t.Run("effort none stays absent", func(t *testing.T) {
		out, err := TranslateRequest(Anthropic, OpenAI, []byte(`{
			"max_tokens": 1024,
			"output_config": {"effort": "none"},
			"messages": [{"role":"user","content":"q"}]
		}`), "gpt-5", nil)
		if err != nil {
			t.Fatalf("TranslateRequest: %v", err)
		}
		if m := decodeTranslatable(t, out); m["reasoning_effort"] != nil {
			t.Fatalf("effort none must not synthesize reasoning_effort, got %v", m["reasoning_effort"])
		}
	})
}
