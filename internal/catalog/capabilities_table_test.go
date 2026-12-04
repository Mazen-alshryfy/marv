package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/mwpastore/marv/internal/config"
)

func TestEmbeddedCapabilitiesTableLoadsCleanly(t *testing.T) {
	rules, err := loadEmbeddedCapabilities()
	if err != nil {
		t.Fatalf("loadEmbeddedCapabilities: %v", err)
	}
	if len(rules) == 0 {
		t.Fatalf("expected non-empty embedded capabilities table")
	}
}

func TestLookupEmbeddedCapabilitiesMatchingAndFailOpen(t *testing.T) {
	// Direct Anthropic snapshot ID.
	claude := LookupEmbeddedCapabilities("claude-haiku-4-5-20251001")
	if claude == nil || claude.Vision == nil || !*claude.Vision || claude.ContextWindow == nil || *claude.ContextWindow != 200000 {
		t.Fatalf("unexpected claude-haiku-4-5 caps: %+v", claude)
	}

	// OpenRouter org-prefixed + :free suffix.
	r1 := LookupEmbeddedCapabilities("deepseek/deepseek-r1:free")
	if r1 == nil || r1.Vision == nil || *r1.Vision != false || r1.Reasoning == nil || !*r1.Reasoning {
		t.Fatalf("unexpected deepseek-r1 caps: %+v", r1)
	}

	// HuggingFace / local quantized model with mixed case.
	qwenVL := LookupEmbeddedCapabilities("Qwen/Qwen2.5-VL-7B-Instruct-AWQ")
	if qwenVL == nil || qwenVL.Vision == nil || !*qwenVL.Vision {
		t.Fatalf("unexpected qwen2.5-vl caps: %+v", qwenVL)
	}
	qwenCoder := LookupEmbeddedCapabilities("Qwen/Qwen2.5-Coder-32B-Instruct-Q4_K_M")
	if qwenCoder == nil || qwenCoder.Vision == nil || *qwenCoder.Vision != false {
		t.Fatalf("expected qwen2.5-coder to have vision=false, got %+v", qwenCoder)
	}

	// Unknown/private/future/retired models MUST return nil (fail-open).
	for _, unknown := range []string{"", "typesafe/jev-latest", "custom-finetune-7b", "gpt-5-nano", "qwen3.8-vl", "claude-3-5-haiku-20241022"} {
		if got := LookupEmbeddedCapabilities(unknown); got != nil {
			t.Fatalf("expected unknown model %q to return nil (fail-open), got %+v", unknown, got)
		}
	}

	// Mutating a returned *Capabilities must not corrupt the table.
	*claude.Vision = false
	*claude.ContextWindow = 1
	claudeAgain := LookupEmbeddedCapabilities("claude-haiku-4-5-20251001")
	if !*claudeAgain.Vision || *claudeAgain.ContextWindow != 200000 {
		t.Fatalf("mutating returned Capabilities corrupted embedded table: %+v", claudeAgain)
	}
}

func TestResolveCapsPrecedenceWithEmbeddedTable(t *testing.T) {
	// Serve a local vLLM model whose runtime max_model_len (32768) is smaller than the
	// embedded static context_window (131072), plus an alias pointing to a known upstream ID.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[
				{"id":"Qwen/Qwen3-32B-AWQ","max_model_len":32768},
				{"id":"meta-llama/Llama-3.3-70B-Instruct-FP8","max_model_len":65536}
			]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	rawYAML := `
version: 1
server:
  allow_anonymous: true
providers:
  local_vllm:
    endpoint:
      engine: vllm
      dialects: [openai]
      base_url: ` + srv.URL + `
    local: true
    discover: true
    aliases:
      - match: "meta-llama/Llama-3.3-70B*"
        as: "my-llama"
    default_capabilities:
      max_output_tokens: 4096
    models:
      "Qwen/Qwen3-32B-AWQ":
        capabilities:
          max_output_tokens: 8192
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	cat.RefreshAll(context.Background())

	// 1. Qwen/Qwen3-32B-AWQ:
	//    - vision=false, reasoning=true from embedded table
	//    - context_window=32768 from runtime discovery (overrides embedded 131072!)
	//    - max_output_tokens=8192 from per-model override (overrides default_capabilities 4096!)
	qwen, ok := cat.Get("local_vllm/Qwen/Qwen3-32B-AWQ")
	if !ok || qwen.Capabilities == nil {
		t.Fatalf("expected Qwen/Qwen3-32B-AWQ entry, got %+v", qwen)
	}
	c := qwen.Capabilities
	if c.Vision == nil || *c.Vision != false || c.Reasoning == nil || !*c.Reasoning {
		t.Fatalf("expected embedded vision=false, reasoning=true, got %+v", c)
	}
	if c.ContextWindow == nil || *c.ContextWindow != 32768 {
		t.Fatalf("expected runtime-discovered context_window=32768 to override embedded 131072, got %+v", c.ContextWindow)
	}
	if c.MaxOutputTokens == nil || *c.MaxOutputTokens != 8192 {
		t.Fatalf("expected per-model override max_output_tokens=8192, got %+v", c.MaxOutputTokens)
	}

	// 2. Aliased model `local_vllm/my-llama` inherits embedded Llama-3.3-70B capabilities via upstreamID,
	//    runtime max_model_len=65536, and provider default_capabilities max_output_tokens=4096!
	llama, ok := cat.Get("local_vllm/my-llama")
	if !ok || llama.Capabilities == nil {
		t.Fatalf("expected aliased my-llama entry, got %+v", llama)
	}
	lc := llama.Capabilities
	if lc.Vision == nil || *lc.Vision != false || lc.Tools == nil || !*lc.Tools {
		t.Fatalf("expected alias to inherit embedded vision=false, tools=true from upstreamID, got %+v", lc)
	}
	if lc.ContextWindow == nil || *lc.ContextWindow != 65536 {
		t.Fatalf("expected runtime context_window=65536, got %+v", lc.ContextWindow)
	}
	if lc.MaxOutputTokens == nil || *lc.MaxOutputTokens != 4096 {
		t.Fatalf("expected provider default max_output_tokens=4096, got %+v", lc.MaxOutputTokens)
	}
}

// Every rule's examples must select that rule, not an earlier one that shadows it.
func TestEmbeddedCapabilitiesRuleExamplesSelectTheirRule(t *testing.T) {
	rules, err := loadEmbeddedCapabilities()
	if err != nil {
		t.Fatalf("loadEmbeddedCapabilities: %v", err)
	}
	for i, rule := range rules {
		if len(rule.Examples) == 0 {
			t.Errorf("rule %d %q has no examples", i, rule.Match)
		}
		for _, ex := range rule.Examples {
			if got := matchEmbeddedRule(rules, normalizeModelCandidates(ex)); got != i {
				name := "no rule"
				if got >= 0 {
					name = rules[got].Match
				}
				t.Errorf("example %q of rule %d %q selected %s (index %d)", ex, i, rule.Match, name, got)
			}
		}
		// max_input_tokens appears only where the vendor publishes it next to a
		// larger context window (see the table header).
		if c := rule.Capabilities; c.MaxInputTokens != nil && (c.ContextWindow == nil || *c.MaxInputTokens >= *c.ContextWindow) {
			t.Errorf("rule %q sets max_input_tokens without a larger context_window", rule.Match)
		}
	}
}

// Near-misses of every family: newer releases and non-chat variants that share a
// prefix with a rule must stay unmatched (fail open), not inherit a neighbour's
// limits or `false` values.
func TestEmbeddedCapabilitiesNearMissesFailOpen(t *testing.T) {
	for _, id := range []string{
		// Not-yet-released neighbours of the current Claude lineup (dashed and dotted).
		"claude-opus-4-9", "claude-opus-5-6", "anthropic/claude-opus-5.6", "claude-opus-6", "claude-opus-5-5-1",
		"claude-sonnet-4-7", "claude-sonnet-5-6", "claude-sonnet-6", "anthropic/claude-sonnet-6",
		"claude-haiku-5", "claude-haiku-5-6", "claude-haiku-6",
		"claude-fable-5-3", "claude-fable-6", "anthropic/claude-fable-5.3",
		"claude-mythos-5-3", "claude-mythos-6", "claude-mythos-preview",
		// Removed from the table: verification-gated (Mythos), retired, shut down or rerouted.
		"claude-mythos-5", "claude-mythos-5-1", "claude-mythos-5-2",
		"claude-sonnet-4-5", "claude-sonnet-4-5-20250929", "claude-sonnet-4-5@20250929", "anthropic/claude-sonnet-4.5",
		"claude-opus-4-1", "claude-opus-4-1-20250805", "claude-opus-4-0", "claude-opus-4-20250514",
		"claude-sonnet-4-0", "claude-sonnet-4-20250514",
		"gpt-4.1-nano", "gpt-4.1-nano-2025-04-14", "o1", "o1-2024-12-17", "o3-mini", "o3-mini-2025-01-31",
		"o4-mini", "o4-mini-2025-04-16", "o3", "o3-2025-04-16",
		"gemini-2.5-pro", "google/gemini-2.5-pro", "gemini-2.5-flash", "gemini-2.0-flash", "gemini-2.0-flash-001",
		"anthropic/claude-opus-4.8:batch", "anthropic/claude-opus-5.5:batch", "anthropic/claude-3.7-sonnet:thinking",
		"gpt-4o-audio-preview", "gpt-4o-transcribe", "gpt-4o-mini-tts", "gpt-4o-mini-realtime-preview",
		"gpt-4o-2024-05-13", "gpt-4.1-turbo", "o3-pro", "o1-mini", "o1-preview",
		"gemini-2.5-flash-image", "gemini-2.5-flash-preview-tts", "gemini-2.5-flash-lite", "gemini-2.0-flash-lite",
		"deepseek-v3.2", "deepseek-v3.1", "deepseek-chat", "deepseek-reasoner",
		"qwen2.5-omni-7b", "qwen2.5-math-7b-instruct", "qwen3-omni-30b-a3b-instruct", "qwen3.5-32b",
		"llama-3.1-nemotron-nano-vl-8b-v1", "llama-4-behemoth",
		"mistral-large-2512", "mistral-large-4-0", "mistral-large-latest", "devstral-2512", "devstral-small-latest",
		"codestral-embed", "codestral-latest",
		"kimi-k2.5", "kimi-k2.6", "kimi-k2.7-code", "kimi-k2-thinking", "moonshotai/kimi-k2-thinking",
		// GPT-5 family: shut down (or days from it), access-gated, moving aliases,
		// undocumented snapshots, and releases the table does not name.
		"gpt-5", "gpt-5-2025-08-07", "gpt-5-mini", "gpt-5-mini-2025-08-07", "gpt-5-nano-2025-08-07",
		"gpt-5-pro", "gpt-5-pro-2025-10-06", "gpt-5-codex", "gpt-5-chat-latest",
		"gpt-5.1-codex", "gpt-5.1-codex-max", "gpt-5.1-codex-mini", "gpt-5.1-chat-latest",
		"gpt-5.2-codex", "gpt-5.2-chat-latest", "gpt-5.3", "gpt-5.3-chat-latest",
		"gpt-5.4-cyber", "gpt-5.5-cyber-preview", "gpt-5.6-cyber", "gpt-5.5-mini", "gpt-5.6-pro",
		"gpt-5.6-sol-2027-01-15", "gpt-5.4-2026-01-01", "gpt-5.7", "gpt-6.2-sol", "openai/gpt-5",
	} {
		if got := LookupEmbeddedCapabilities(id); got != nil {
			t.Errorf("near-miss %q matched the embedded table: %+v", id, got)
		}
	}
}

func TestNormalizeModelCandidates(t *testing.T) {
	for in, want := range map[string]string{
		"anthropic/claude-opus-4.5":        "claude-opus-4-5",
		"deepseek/deepseek-r1:free:online": "deepseek-r1",
	} {
		got := normalizeModelCandidates(in)
		found := false
		for _, c := range got {
			found = found || c == want
		}
		if !found {
			t.Errorf("normalizeModelCandidates(%q) = %v, want it to contain %q", in, got, want)
		}
	}
	// Variant-selecting tags are not stripped.
	if got := normalizeModelCandidates("anthropic/claude-opus-4.6:thinking"); len(got) == 0 || got[0] != "anthropic/claude-opus-4.6:thinking" {
		t.Errorf(":thinking must not be stripped, got %v", got)
	}
}

func TestParseEmbeddedCapabilitiesIsStrict(t *testing.T) {
	for name, doc := range map[string]string{
		"misspelled capability": "models:\n  - match: a\n    source: s\n    capabilities:\n      max_output_token: 1\n",
		"unknown rule key":      "models:\n  - match: a\n    source: s\n    sauce: x\n    capabilities: {vision: true}\n",
		"no capabilities":       "models:\n  - match: a\n    source: s\n",
		"no source":             "models:\n  - match: a\n    capabilities: {vision: true}\n",
		"empty match":           "models:\n  - match: \"\"\n    source: s\n    capabilities: {vision: true}\n",
		"bad glob":              "models:\n  - match: \"{a\"\n    source: s\n    capabilities: {vision: true}\n",
		"empty table":           "models: []\n",
	} {
		if _, err := parseEmbeddedCapabilities([]byte(doc)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := parseEmbeddedCapabilities([]byte("models:\n  - match: a\n    source: s\n    capabilities: {vision: true}\n")); err != nil {
		t.Errorf("valid doc rejected: %v", err)
	}
}

func intp(i int) *int { return &i }

// An alias name is an operator-chosen label; only the upstream ID identifies the model.
func TestResolveCapsLooksUpUpstreamIDOnly(t *testing.T) {
	remote := &config.ProviderConfig{}

	// Familiar alias name -> local VL model: upstream decides (vision true, no gpt-4o-mini limits).
	c, _ := resolveCaps(remote, "gpt-4o-mini", "Qwen/Qwen2.5-VL-7B-Instruct", nil)
	if c.Vision == nil || !*c.Vision || c.MaxOutputTokens != nil || c.ContextWindow != nil {
		t.Fatalf("alias gpt-4o-mini -> Qwen2.5-VL: want upstream caps (vision=true, no limits), got %+v", c)
	}
	if err := CheckCapabilities(c, RequestCapabilities{HasImages: true, RequestedMaxOutput: 32000}); err != nil {
		t.Fatalf("image request to aliased VL model rejected: %v", err)
	}

	// Familiar alias name -> unknown upstream: nothing from the table.
	c, _ = resolveCaps(remote, "claude-haiku-4-5", "my-private-finetune", nil)
	if !reflect.DeepEqual(*c, config.Capabilities{}) {
		t.Fatalf("alias claude-haiku-4-5 -> unknown upstream: want empty caps, got %+v", c)
	}

	// Alias with no resolved upstream (zero hits): nothing from the table either.
	c, _ = resolveCaps(remote, "gpt-4o", "", nil)
	if !reflect.DeepEqual(*c, config.Capabilities{}) {
		t.Fatalf("zero-hit alias gpt-4o: want empty caps, got %+v", c)
	}
}

// An operator's context_window must not be undercut by table limits it did not set.
func TestResolveCapsDoesNotMixTokenLimitSources(t *testing.T) {
	big := RequestCapabilities{EstimatedInputTokens: 500000, RequestedMaxOutput: 100000}

	// Provider default sets only context_window.
	p := &config.ProviderConfig{DefaultCapabilities: &config.Capabilities{ContextWindow: intp(1000000)}}
	c, _ := resolveCaps(p, "claude-haiku-4-5", "claude-haiku-4-5", nil)
	if c.MaxInputTokens != nil || c.MaxOutputTokens != nil || *c.ContextWindow != 1000000 {
		t.Fatalf("default context_window override: want only cw=1000000, got cw=%v in=%v out=%v", c.ContextWindow, c.MaxInputTokens, c.MaxOutputTokens)
	}
	if err := CheckCapabilities(c, big); err != nil {
		t.Fatalf("operator's 1M context_window defeated: %v", err)
	}
	if c.Vision == nil || !*c.Vision {
		t.Fatalf("non-limit table values must still apply, got %+v", c)
	}

	// Per-model override sets only context_window (smaller than the table's).
	p = &config.ProviderConfig{Models: map[string]*config.ModelOverrideCfg{
		"gpt-4.1": {Capabilities: &config.Capabilities{ContextWindow: intp(32768)}},
	}}
	c, _ = resolveCaps(p, "gpt-4.1", "gpt-4.1", nil)
	if c.MaxInputTokens != nil || c.MaxOutputTokens != nil || *c.ContextWindow != 32768 {
		t.Fatalf("per-model context_window override: want only cw=32768, got cw=%v in=%v out=%v", c.ContextWindow, c.MaxInputTokens, c.MaxOutputTokens)
	}

	// Discovery sets a window smaller than the table's max_output_tokens.
	c, _ = resolveCaps(&config.ProviderConfig{}, "gpt-4.1", "gpt-4.1", &config.Capabilities{ContextWindow: intp(16384), MaxInputTokens: intp(16384)})
	if c.MaxOutputTokens != nil {
		t.Fatalf("discovered 16k window kept table max_output_tokens=%d", *c.MaxOutputTokens)
	}

	// No higher layer sets a limit: the table's limits apply.
	c, _ = resolveCaps(&config.ProviderConfig{}, "claude-haiku-4-5", "claude-haiku-4-5", nil)
	if c.ContextWindow == nil || *c.ContextWindow != 200000 || c.MaxOutputTokens == nil || *c.MaxOutputTokens != 64000 {
		t.Fatalf("table limits missing: %+v", c)
	}
}

func TestResolveCapsLocalProviderTakesNoTableLimits(t *testing.T) {
	c, _ := resolveCaps(&config.ProviderConfig{Local: true}, "gpt-4.1", "gpt-4.1", nil)
	if c.ContextWindow != nil || c.MaxInputTokens != nil || c.MaxOutputTokens != nil {
		t.Fatalf("local provider took table limits: %+v", c)
	}
	if c.Vision == nil || !*c.Vision {
		t.Fatalf("local provider should still take table flags, got %+v", c)
	}
}

func TestResolveCapsEmbeddedCapabilitiesOptOut(t *testing.T) {
	cfg, err := config.Load([]byte(`
version: 1
server:
  allow_anonymous: true
providers:
  cloud:
    endpoint:
      dialects: [anthropic]
      base_url: https://api.anthropic.com
    keys: [sk-test]
    embedded_capabilities: false
`), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	p := cfg.Providers["cloud"]
	if p.UseEmbeddedCapabilities() {
		t.Fatalf("embedded_capabilities: false not honoured by UseEmbeddedCapabilities")
	}
	c, _ := resolveCaps(p, "claude-haiku-4-5", "claude-haiku-4-5", nil)
	if !reflect.DeepEqual(*c, config.Capabilities{}) {
		t.Fatalf("embedded_capabilities: false still applied the table: %+v", c)
	}
}

// Requests that passed before the table existed must not be rejected by it for
// models it does not know, and current limits must be the vendor's.
func TestEmbeddedTableDoesNotRejectNewerModels(t *testing.T) {
	for _, tc := range []struct {
		id  string
		req RequestCapabilities
	}{
		{"claude-opus-5-6", RequestCapabilities{RequestedMaxOutput: 200000, EstimatedInputTokens: 900000}},
		{"claude-sonnet-6", RequestCapabilities{RequestedMaxOutput: 200000, EstimatedInputTokens: 900000}},
		{"claude-opus-4-8", RequestCapabilities{RequestedMaxOutput: 128000, EstimatedInputTokens: 500000}},
		{"anthropic/claude-opus-5.5", RequestCapabilities{HasImages: true, RequestedMaxOutput: 128000, EstimatedInputTokens: 800000}},
		{"claude-fable-5-2", RequestCapabilities{HasImages: true, RequestedMaxOutput: 128000, EstimatedInputTokens: 800000}},
		{"gemini-2.5-pro", RequestCapabilities{RequestedMaxOutput: 100000, EstimatedInputTokens: 2000000}},
		{"anthropic/claude-opus-4.6", RequestCapabilities{RequestedMaxOutput: 128000, EstimatedInputTokens: 500000}},
		{"claude-sonnet-4-6", RequestCapabilities{RequestedMaxOutput: 128000, EstimatedInputTokens: 500000}},
		{"moonshotai/kimi-k2.5", RequestCapabilities{HasImages: true, EstimatedInputTokens: 200000}},
		{"mistral-large-2512", RequestCapabilities{HasImages: true}},
		{"qwen2.5-omni-7b", RequestCapabilities{HasImages: true}},
		{"deepseek-ai/DeepSeek-R1-Distill-Qwen-32B", RequestCapabilities{EstimatedInputTokens: 150000}},
		{"meta-llama/Llama-4-Scout-17B-16E-Instruct", RequestCapabilities{HasImages: true, EstimatedInputTokens: 500000}},
	} {
		c, _ := resolveCaps(&config.ProviderConfig{}, tc.id, tc.id, nil)
		if err := CheckCapabilities(c, tc.req); err != nil {
			t.Errorf("%s: request rejected by embedded table: %v (caps %+v)", tc.id, err, c)
		}
	}
}

// Current Claude models carry the limits on their model pages (1M / 128K).
func TestEmbeddedCapabilitiesCurrentClaudeLimits(t *testing.T) {
	for _, id := range []string{
		"claude-opus-4-7", "claude-opus-4-8", "claude-opus-5", "claude-sonnet-5",
		"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5",
		"claude-fable-5", "claude-fable-5-1", "claude-fable-5-2",
		"anthropic/claude-sonnet-5.5",
	} {
		c := LookupEmbeddedCapabilities(id)
		if c == nil || c.ContextWindow == nil || *c.ContextWindow != 1000000 || c.MaxOutputTokens == nil || *c.MaxOutputTokens != 128000 ||
			c.Vision == nil || !*c.Vision || c.Tools == nil || !*c.Tools {
			t.Errorf("%s: want vision+tools, 1M context / 128K output, got %+v", id, c)
		}
		if err := CheckCapabilities(c, RequestCapabilities{RequestedMaxOutput: 128001}); err == nil {
			t.Errorf("%s: 128001 max_tokens should exceed the documented 128K", id)
		}
	}
}

// GPT-5 family rows carry the figures on OpenAI's model pages: 128,000 max
// output, and a 1,050,000 or 400,000 context window.
func TestEmbeddedCapabilitiesGPT5Limits(t *testing.T) {
	for _, tc := range []struct {
		id         string
		ctx        int
		structured bool // the page lists structured outputs
		maxIn      int  // the page's "Maximum input tokens", 0 when it states none
	}{
		{"gpt-5.6-sol", 1050000, true, 922000}, {"gpt-5.6", 1050000, true, 922000}, {"openai/gpt-5.6-sol", 1050000, true, 922000},
		{"gpt-5.6-terra", 1050000, true, 922000}, {"gpt-5.6-luna", 1050000, true, 922000},
		{"gpt-5.5", 1050000, true, 0}, {"gpt-5.5-2026-04-23", 1050000, true, 0},
		{"gpt-5.5-pro", 1050000, true, 0}, {"gpt-5.5-pro-2026-04-23", 1050000, true, 0},
		{"gpt-5.4", 1050000, true, 0}, {"gpt-5.4-2026-03-05", 1050000, true, 0},
		{"gpt-5.4-pro", 1050000, false, 0}, {"gpt-5.4-pro-2026-03-05", 1050000, false, 0},
		{"gpt-5.4-mini", 400000, true, 272000}, {"gpt-5.4-mini-2026-03-17", 400000, true, 272000},
		{"gpt-5.4-nano", 400000, true, 272000}, {"gpt-5.4-nano-2026-03-17", 400000, true, 272000},
		{"gpt-5.3-codex", 400000, true, 272000},
		{"gpt-5.2", 400000, true, 0}, {"gpt-5.2-2025-12-11", 400000, true, 0},
		{"gpt-5.2-pro", 400000, false, 0}, {"gpt-5.2-pro-2025-12-11", 400000, false, 0},
		{"gpt-5.1", 400000, true, 0}, {"gpt-5.1-2025-11-13", 400000, true, 0},
	} {
		c := LookupEmbeddedCapabilities(tc.id)
		if c == nil {
			t.Errorf("%s: not in the table", tc.id)
			continue
		}
		if c.ContextWindow == nil || *c.ContextWindow != tc.ctx || c.MaxOutputTokens == nil || *c.MaxOutputTokens != 128000 {
			t.Errorf("%s: want %d context / 128000 output, got %+v", tc.id, tc.ctx, c)
		}
		if tc.maxIn == 0 && c.MaxInputTokens != nil {
			t.Errorf("%s: the page states no maximum input, got max_input_tokens %d", tc.id, *c.MaxInputTokens)
		}
		if tc.maxIn != 0 && (c.MaxInputTokens == nil || *c.MaxInputTokens != tc.maxIn) {
			t.Errorf("%s: want max_input_tokens %d from the page, got %v", tc.id, tc.maxIn, c.MaxInputTokens)
		}
		if c.Vision == nil || !*c.Vision || c.Tools == nil || !*c.Tools || c.Reasoning == nil || !*c.Reasoning {
			t.Errorf("%s: want vision, tools and reasoning true, got %+v", tc.id, c)
		}
		if tc.structured != (c.StructuredOutputs != nil && *c.StructuredOutputs) || (!tc.structured && c.StructuredOutputs != nil) {
			t.Errorf("%s: structured_outputs want %v (unset when the page does not list it), got %v", tc.id, tc.structured, c.StructuredOutputs)
		}
		// max_completion_tokens is read into RequestedMaxOutput (tokenest), so this
		// is the check a Chat Completions request with max_completion_tokens meets.
		if err := CheckCapabilities(c, RequestCapabilities{RequestedMaxOutput: 128001}); err == nil {
			t.Errorf("%s: 128001 output tokens should exceed the documented 128,000", tc.id)
		}
		within := tc.ctx - 128000
		if tc.maxIn != 0 {
			within = tc.maxIn
		}
		if err := CheckCapabilities(c, RequestCapabilities{HasImages: true, HasTools: true, RequestedMaxOutput: 1000, EstimatedInputTokens: within}); err != nil {
			t.Errorf("%s: a request within the documented limits was rejected: %v", tc.id, err)
		}
	}
}

// The embedded-table parser validates thinking_levels like a config override, so
// a typo in a future table row fails loudly at load instead of shipping into translation.
func TestParseEmbeddedCapabilitiesValidatesThinkingLevels(t *testing.T) {
	row := func(levels string) []byte {
		return []byte("models:\n  - match: \"m1\"\n    source: https://example.test/m1\n    examples: [\"m1\"]\n    capabilities:\n      reasoning: true\n" + levels)
	}
	if _, err := parseEmbeddedCapabilities(row("      thinking_levels: [low, ultra]\n")); err == nil ||
		!strings.Contains(err.Error(), "unknown thinking level") {
		t.Fatalf("want unknown-level error from table parse, got: %v", err)
	}
	if _, err := parseEmbeddedCapabilities(row("      thinking_levels: []\n")); err == nil ||
		!strings.Contains(err.Error(), "must not be empty") {
		t.Fatalf("want empty-list rejection from table parse, got: %v", err)
	}
	rules, err := parseEmbeddedCapabilities(row("      thinking_levels: [XHIGH, low]\n"))
	if err != nil {
		t.Fatalf("valid levels rejected: %v", err)
	}
	got := rules[0].Capabilities.ThinkingLevels
	if len(got) != 2 || got[0] != "low" || got[1] != "xhigh" {
		t.Fatalf("table levels not normalized: %q", got)
	}
}
