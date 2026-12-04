package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mwpastore/marv/internal/config"
)

func TestParseModelsResponseAnthropicVendorFields(t *testing.T) {
	body := []byte(`{"data":[
	  {"id":"claude-opus-5-5","type":"model","max_input_tokens":1000000,"max_tokens":128000,
	   "capabilities":{"image_input":{"supported":true},"structured_outputs":{"supported":true},
	     "thinking":{"supported":true},
	     "effort":{"supported":true,"low":{"supported":true},"medium":{"supported":true},"high":{"supported":true},"xhigh":null,"max":{"supported":false}}}},
	  {"id":"claude-legacy-text","max_input_tokens":200000,"max_tokens":null,
	   "capabilities":{"image_input":{"supported":false},"thinking":{"supported":false},
	     "effort":{"supported":false,"high":{"supported":true}}}},
	  {"id":"claude-plain"},
	  {"id":"","max_input_tokens":5}
	],"has_more":true,"last_id":"claude-plain"}`)

	models, hasMore, lastID, err := parseModelsResponse(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !hasMore || lastID != "claude-plain" {
		t.Fatalf("pagination fields changed: hasMore=%v lastID=%q", hasMore, lastID)
	}
	if len(models) != 3 {
		t.Fatalf("expected 3 models (empty ID skipped), got %d", len(models))
	}

	full := models["claude-opus-5-5"].capabilities
	if full == nil || full.ContextWindow == nil || *full.ContextWindow != 1000000 ||
		full.MaxInputTokens == nil || *full.MaxInputTokens != 1000000 ||
		full.MaxOutputTokens == nil || *full.MaxOutputTokens != 128000 {
		t.Fatalf("unexpected limits for full model: %+v", full)
	}
	if full.Vision == nil || !*full.Vision || full.StructuredOutputs == nil || !*full.StructuredOutputs ||
		full.Reasoning == nil || !*full.Reasoning {
		t.Fatalf("unexpected flags for full model: %+v", full)
	}
	if got := strings.Join(full.ThinkingLevels, ","); got != "low,medium,high" {
		t.Errorf("effort levels = %q, want low,medium,high (xhigh null and max unsupported excluded)", got)
	}

	// stated false stays false; unstated (null max_tokens, no structured_outputs
	// key) stays nil — the API only speaks for what it states.
	textOnly := models["claude-legacy-text"].capabilities
	if textOnly == nil || textOnly.ContextWindow == nil || *textOnly.ContextWindow != 200000 ||
		textOnly.MaxOutputTokens != nil {
		t.Fatalf("unexpected limits for text-only model: %+v", textOnly)
	}
	if textOnly.Vision == nil || *textOnly.Vision || textOnly.Reasoning == nil || *textOnly.Reasoning {
		t.Fatalf("expected stated-false vision/reasoning, got %+v", textOnly)
	}
	if textOnly.StructuredOutputs != nil {
		t.Fatalf("expected unstated structured_outputs to stay nil, got %+v", *textOnly.StructuredOutputs)
	}
	// effort.supported=false gates the whole level set even when a level flag
	// contradicts it.
	if textOnly.ThinkingLevels != nil {
		t.Fatalf("gated effort must not yield levels, got %v", textOnly.ThinkingLevels)
	}

	// A bare ID with nothing stated yields no capabilities at all.
	if models["claude-plain"].capabilities != nil {
		t.Fatalf("expected nil capabilities for bare model, got %+v", models["claude-plain"].capabilities)
	}
}

// live-shaped OpenRouter entry subset: multimodal+reasoning, text-only, and a
// minimal entry missing every optional object.
const openRouterFixture = `{"data":[
  {"id":"qwen/qwen4-35b-a3b","canonical_slug":"qwen/qwen4-35b-a3b-20261203","created":1796350868,
   "context_length":1048576,
   "architecture":{"modality":"text+image->text","input_modalities":["text","image"],"output_modalities":["text"],"tokenizer":"Qwen"},
   "top_provider":{"context_length":1048576,"max_completion_tokens":65536,"is_moderated":false},
   "supported_parameters":["temperature","tools","tool_choice","structured_outputs","reasoning"],
   "reasoning":{"mandatory":false,"default_enabled":true,"supported_efforts":["xhigh","high","low","none","ultra"],"default_effort":"high"}},
  {"id":"some/text-only","canonical_slug":"some/text-only-20260101","context_length":32768,
   "architecture":{"input_modalities":["text"]},
   "top_provider":{"context_length":32768,"max_completion_tokens":8192},
   "supported_parameters":["temperature","stop"]},
  {"id":"bare/entry"}
]}`

func TestLooksLikeOpenRouterModelsList(t *testing.T) {
	if !looksLikeOpenRouterModelsList([]byte(openRouterFixture)) {
		t.Fatal("live-shaped OpenRouter list not recognized")
	}
	for name, body := range map[string]string{
		"openai-style":    `{"object":"list","data":[{"id":"gpt-4o","owned_by":"openai"}]}`,
		"vllm-style":      `{"data":[{"id":"qwen3-27b","max_model_len":65536}]}`,
		"anthropic-style": `{"data":[{"id":"claude-opus-5-5"}],"has_more":false}`,
		"empty-data":      `{"data":[]}`,
		"not-an-envelope": `{"models":[{"name":"jev-latest"}]}`,
		"garbage":         `not json`,
		"type-safe-shape": `{"data":[{"id":"x","max_model_len":1}]}`,
	} {
		if looksLikeOpenRouterModelsList([]byte(body)) {
			t.Errorf("%s list misdetected as OpenRouter", name)
		}
	}
}

func TestParseOpenRouterModelsResponseMapping(t *testing.T) {
	models, hasMore, _, err := parseModelsResponse([]byte(openRouterFixture))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if hasMore {
		t.Fatal("OpenRouter lists are single-page; hasMore must be false")
	}
	if len(models) != 3 {
		t.Fatalf("expected 3 models, got %d", len(models))
	}

	rich := models["qwen/qwen4-35b-a3b"].capabilities
	if rich == nil || rich.ContextWindow == nil || *rich.ContextWindow != 1048576 ||
		rich.MaxOutputTokens == nil || *rich.MaxOutputTokens != 65536 {
		t.Fatalf("unexpected limits: %+v", rich)
	}
	if rich.MaxInputTokens != nil {
		t.Fatalf("max_input_tokens must never be derived from context - completion, got %d", *rich.MaxInputTokens)
	}
	if rich.Vision == nil || !*rich.Vision || rich.Tools == nil || !*rich.Tools ||
		rich.StructuredOutputs == nil || !*rich.StructuredOutputs || rich.Reasoning == nil || !*rich.Reasoning {
		t.Fatalf("unexpected flags: %+v", rich)
	}
	// Canonical scale order, "none" dropped (request-level decision), unknown
	// names like "ultra" ignored.
	if got := strings.Join(rich.ThinkingLevels, ","); got != "low,high,xhigh" {
		t.Errorf("supported_efforts mapped to %q, want low,high,xhigh", got)
	}

	textOnly := models["some/text-only"].capabilities
	if textOnly == nil || textOnly.Vision == nil || *textOnly.Vision {
		t.Fatalf("text-only modalities must state vision=false, got %+v", textOnly)
	}
	// Parameters absent from supported_parameters stay unknown (nil), never
	// inferred false: marv's checks fail open on nil.
	if textOnly.Tools != nil || textOnly.StructuredOutputs != nil || textOnly.Reasoning != nil {
		t.Fatalf("absent parameters must stay nil, got %+v", textOnly)
	}
	if textOnly.ThinkingLevels != nil {
		t.Fatalf("no reasoning object must leave thinking levels unset, got %v", textOnly.ThinkingLevels)
	}

	// A bare entry with nothing stated maps to no capabilities at all.
	if models["bare/entry"].capabilities != nil {
		t.Fatalf("expected nil capabilities for bare entry, got %+v", models["bare/entry"].capabilities)
	}
}

func TestDiscoveredVendorCapsOverrideEmbeddedTable(t *testing.T) {
	// claude-opus-5-5 is an embedded-table row (context_window 1000000,
	// max_output_tokens 128000, vision/tools/structured_outputs/reasoning true).
	pCfg := &config.ProviderConfig{}
	discovered := &config.Capabilities{ContextWindow: ptr(200000), MaxInputTokens: ptr(200000), MaxOutputTokens: ptr(64000)}
	caps, prov := resolveCaps(pCfg, "claude-opus-5-5", "claude-opus-5-5", discovered)

	if *caps.ContextWindow != 200000 || *caps.MaxInputTokens != 200000 || *caps.MaxOutputTokens != 64000 {
		t.Fatalf("discovered limits did not win over table: %+v", caps)
	}
	for _, field := range [...]string{"context_window", "max_input_tokens", "max_output_tokens"} {
		if src := prov.Source(field); src == nil || src.Kind != config.SourceDiscovery {
			t.Errorf("field %q provenance = %+v, want discovery", field, src)
		}
	}
	// Discovery set token limits, so the table's limits drop as a set; its
	// non-limit flags survive underneath the discovered layer.
	if caps.Tools == nil || !*caps.Tools {
		t.Fatalf("table tools=true should survive under discovered layer: %+v", caps)
	}
	if src := prov.Source("tools"); src == nil || src.Kind != config.SourceEmbeddedTable {
		t.Errorf("tools provenance = %+v, want embedded_table", src)
	}
}

func TestCatalogDiscoversAnthropicAndOpenRouterMetadata(t *testing.T) {
	anthropicSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[
		  {"id":"claude-opus-5-5","max_input_tokens":1000000,"max_tokens":128000,
		   "capabilities":{"image_input":{"supported":true},"thinking":{"supported":true},
		     "effort":{"supported":true,"low":{"supported":true},"medium":{"supported":true},"high":{"supported":true}}}}
		],"has_more":false}`))
	}))
	defer anthropicSrv.Close()
	openRouterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(openRouterFixture))
	}))
	defer openRouterSrv.Close()

	rawYAML := `
version: 2
providers:
  anthropic:
    endpoint:
      dialects: [anthropic]
      base_url: ` + anthropicSrv.URL + `
    local: false
    keys: ["ant-secret"]
    passthrough:
      - "claude-*-5-5"
  openrouter:
    endpoint:
      dialects: [openai]
      base_url: ` + openRouterSrv.URL + `
    local: false
    keys: ["or-key"]
    passthrough:
      - "qwen/*"
virtual_keys:
  k1: { name: test, key: vk-1 }
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	cat.RefreshAll(context.Background())

	opus, ok := cat.Get("anthropic/claude-opus-5-5")
	if !ok || opus.Status != StatusHealthy {
		t.Fatalf("unexpected anthropic entry: %+v", opus)
	}
	if opus.Capabilities == nil || opus.Capabilities.ContextWindow == nil || *opus.Capabilities.ContextWindow != 1000000 ||
		opus.Capabilities.MaxOutputTokens == nil || *opus.Capabilities.MaxOutputTokens != 128000 ||
		opus.Capabilities.Vision == nil || !*opus.Capabilities.Vision ||
		opus.Capabilities.Reasoning == nil || !*opus.Capabilities.Reasoning {
		t.Fatalf("anthropic vendor metadata not discovered: %+v", opus.Capabilities)
	}
	if src := opus.CapSources.Source("context_window"); src == nil || src.Kind != config.SourceDiscovery {
		t.Fatalf("context_window provenance = %+v, want discovery", src)
	}
	if got := strings.Join(opus.Capabilities.ThinkingLevels, ","); got != "low,medium,high" {
		t.Errorf("discovered effort levels = %q, want low,medium,high", got)
	}
	if src := opus.CapSources.Source("thinking_levels"); src == nil || src.Kind != config.SourceDiscovery {
		t.Fatalf("thinking_levels provenance = %+v, want discovery", src)
	}

	orModel, ok := cat.Get("openrouter/qwen/qwen4-35b-a3b")
	if !ok || orModel.Status != StatusHealthy {
		t.Fatalf("unexpected openrouter entry: %+v", orModel)
	}
	if orModel.Capabilities == nil || orModel.Capabilities.ContextWindow == nil || *orModel.Capabilities.ContextWindow != 1048576 ||
		orModel.Capabilities.MaxOutputTokens == nil || *orModel.Capabilities.MaxOutputTokens != 65536 ||
		orModel.Capabilities.Tools == nil || !*orModel.Capabilities.Tools {
		t.Fatalf("openrouter vendor metadata not discovered: %+v", orModel.Capabilities)
	}
	if src := orModel.CapSources.Source("max_output_tokens"); src == nil || src.Kind != config.SourceDiscovery {
		t.Fatalf("max_output_tokens provenance = %+v, want discovery", src)
	}
}

func ptr[T any](v T) *T { return &v }
