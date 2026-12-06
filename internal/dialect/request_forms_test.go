package dialect

import (
	"testing"
)

// A declared request form overrides the rule derived from the upstream model
// name, in both directions; leaving it unset keeps the name rule.
func TestDeclaredThinkingFormOverridesNameRule(t *testing.T) {
	body := `{"model":"x","reasoning_effort":"high","messages":[{"role":"user","content":"q"}]}`
	thinkingType := func(model string, opts *RequestOptions) string {
		t.Helper()
		out, err := TranslateRequest(OpenAI, Anthropic, []byte(body), model, opts)
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		th, _ := decodeTranslatable(t, out)["thinking"].(map[string]any)
		if th == nil {
			return ""
		}
		typ, _ := th["type"].(string)
		return typ
	}

	// A deployment name the name rule cannot recognise gets the manual form by default.
	if got := thinkingType("prod-deployment-7", nil); got != "enabled" {
		t.Fatalf("unrecognised name, nothing declared: thinking.type = %q, want enabled", got)
	}
	if got := thinkingType("prod-deployment-7", &RequestOptions{ThinkingForm: "adaptive"}); got != "adaptive" {
		t.Fatalf("declared adaptive: thinking.type = %q", got)
	}
	// And the other way: a name the rule reads as adaptive can be declared manual or none.
	if got := thinkingType("claude-opus-5-5", nil); got != "adaptive" {
		t.Fatalf("name rule: thinking.type = %q, want adaptive", got)
	}
	if got := thinkingType("claude-opus-5-5", &RequestOptions{ThinkingForm: "manual"}); got != "enabled" {
		t.Fatalf("declared manual: thinking.type = %q, want enabled", got)
	}
	if got := thinkingType("claude-opus-5-5", &RequestOptions{ThinkingForm: "none"}); got != "" {
		t.Fatalf("declared none: thinking must not be sent, got type %q", got)
	}
	// An unknown value is not a declaration.
	if got := thinkingType("claude-opus-5-5", &RequestOptions{ThinkingForm: "bogus"}); got != "adaptive" {
		t.Fatalf("unknown form must keep the name rule, got %q", got)
	}

	// "none" also sends no effort, and leaves the output limit alone.
	out, err := TranslateRequest(OpenAI, Anthropic, []byte(body), "claude-opus-5-5", &RequestOptions{ThinkingForm: "none"})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	m := decodeTranslatable(t, out)
	if _, ok := m["output_config"]; ok {
		t.Fatalf("declared none must not send output_config: %s", out)
	}
	if got, _ := m["max_tokens"].(float64); int(got) != defaultAnthropicMaxTokens {
		t.Fatalf("declared none must not grow max_tokens for a thinking budget: %v", m["max_tokens"])
	}
}

func TestDeclaredSamplingParamsOverridesNameRule(t *testing.T) {
	body := `{"model":"x","temperature":0.3,"top_p":0.9,"messages":[{"role":"user","content":"q"}]}`
	sent := func(model string, opts *RequestOptions) bool {
		t.Helper()
		out, err := TranslateRequest(OpenAI, Anthropic, []byte(body), model, opts)
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		m := decodeTranslatable(t, out)
		_, temp := m["temperature"]
		_, topP := m["top_p"]
		if temp != topP {
			t.Fatalf("temperature and top_p must be kept or dropped together: %s", out)
		}
		return temp
	}
	yes, no := true, false
	if !sent("prod-deployment-7", nil) {
		t.Fatalf("unrecognised name, nothing declared: sampling parameters must pass through")
	}
	if sent("prod-deployment-7", &RequestOptions{SamplingParams: &no}) {
		t.Fatalf("declared sampling_params: false must drop temperature and top_p")
	}
	if sent("claude-opus-5-5", nil) {
		t.Fatalf("name rule must drop sampling parameters for claude-opus-5-5")
	}
	if !sent("claude-opus-5-5", &RequestOptions{SamplingParams: &yes}) {
		t.Fatalf("declared sampling_params: true must keep temperature and top_p")
	}
}

// Toward an OpenAI upstream there is no model-name rule, but a declared
// sampling_params: false is honoured there too.
func TestDeclaredSamplingParamsTowardOpenAI(t *testing.T) {
	body := `{"model":"x","max_tokens":10,"temperature":0.3,"top_p":0.9,"messages":[{"role":"user","content":"q"}]}`
	sent := func(opts *RequestOptions) bool {
		t.Helper()
		out, err := TranslateRequest(Anthropic, OpenAI, []byte(body), "gpt-5.4-mini", opts)
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		m := decodeTranslatable(t, out)
		_, temp := m["temperature"]
		_, topP := m["top_p"]
		if temp != topP {
			t.Fatalf("temperature and top_p must be kept or dropped together: %s", out)
		}
		return temp
	}
	yes, no := true, false
	if !sent(nil) || !sent(&RequestOptions{SamplingParams: &yes}) {
		t.Fatalf("undeclared or true: sampling parameters must pass through to an OpenAI upstream")
	}
	if sent(&RequestOptions{SamplingParams: &no}) {
		t.Fatalf("declared sampling_params: false must drop temperature and top_p toward OpenAI too")
	}
}

func TestDeclaredOutputLimitFieldOverridesNameRule(t *testing.T) {
	body := `{"model":"x","max_tokens":123,"messages":[{"role":"user","content":"q"}]}`
	field := func(model string, opts *RequestOptions) string {
		t.Helper()
		out, err := TranslateRequest(Anthropic, OpenAI, []byte(body), model, opts)
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		m := decodeTranslatable(t, out)
		_, mt := m["max_tokens"]
		_, mct := m["max_completion_tokens"]
		switch {
		case mt && !mct:
			return "max_tokens"
		case mct && !mt:
			return "max_completion_tokens"
		}
		t.Fatalf("exactly one output-limit field must be sent: %s", out)
		return ""
	}
	if got := field("my-azure-deployment", nil); got != "max_tokens" {
		t.Fatalf("unrecognised name, nothing declared: %s", got)
	}
	if got := field("my-azure-deployment", &RequestOptions{OutputLimitField: "max_completion_tokens"}); got != "max_completion_tokens" {
		t.Fatalf("declared max_completion_tokens: %s", got)
	}
	if got := field("gpt-5.4-mini", nil); got != "max_completion_tokens" {
		t.Fatalf("name rule: %s", got)
	}
	if got := field("gpt-5.4-mini", &RequestOptions{OutputLimitField: "max_tokens"}); got != "max_tokens" {
		t.Fatalf("declared max_tokens: %s", got)
	}
}
