package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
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
	claude := LookupEmbeddedCapabilities("claude-sonnet-4-5-20250929")
	if claude == nil || claude.Vision == nil || !*claude.Vision || claude.ContextWindow == nil || *claude.ContextWindow != 200000 {
		t.Fatalf("unexpected claude-sonnet-4-5 caps: %+v", claude)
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

	// Specific Haiku 3.5 rule wins before Sonnet 3.5 rule.
	haiku := LookupEmbeddedCapabilities("claude-3-5-haiku-20241022")
	if haiku == nil || haiku.Vision == nil || *haiku.Vision != false {
		t.Fatalf("expected claude-3-5-haiku vision=false, got %+v", haiku)
	}

	// Unknown/private/future models MUST return nil (fail-open).
	for _, unknown := range []string{"", "typesafe/jev-latest", "custom-finetune-7b", "gpt-5-nano", "qwen3.8-vl"} {
		if got := LookupEmbeddedCapabilities(unknown); got != nil {
			t.Fatalf("expected unknown model %q to return nil (fail-open), got %+v", unknown, got)
		}
	}

	// Mutating a returned *Capabilities must not corrupt the table.
	*claude.Vision = false
	*claude.ContextWindow = 1
	claudeAgain := LookupEmbeddedCapabilities("claude-sonnet-4-5-20250929")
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
    type: vllm
    dialect: openai
    local: true
    discover: true
    base_url: ` + srv.URL + `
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
