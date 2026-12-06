package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mwpastore/marv/internal/config"
)

func ptr[T any](v T) *T { return &v }

func TestParseModelsResponseAnthropicVendorFields(t *testing.T) {
	body := []byte(`{"data":[
	  {"id":"claude-opus-5-5","type":"model","max_input_tokens":1000000,"max_tokens":128000,
	   "capabilities":{"image_input":{"supported":true},"structured_outputs":{"supported":true},
	     "thinking":{"supported":true},
	     "effort":{"supported":true,"low":{"supported":true},"medium":{"supported":true},"high":{"supported":true},"xhigh":null,"max":{"supported":false}}}},
	  {"id":"claude-legacy-text","max_input_tokens":200000,"max_tokens":null,
	   "capabilities":{"image_input":{"supported":false},"thinking":{"supported":false},
	     "effort":{"supported":false,"high":{"supported":true}}}},
	  {"id":"claude-nuanced-verdicts",
	   "capabilities":{"image_input":{},"structured_outputs":{"supported":null},"thinking":{"supported":true}}},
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
	if len(models) != 4 {
		t.Fatalf("expected 4 models (empty ID skipped), got %d", len(models))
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

	// An object present WITHOUT a verdict ({}, {"supported":null}) states
	// nothing and must not become a known false.
	nuanced := models["claude-nuanced-verdicts"].capabilities
	if nuanced == nil || nuanced.Vision != nil || nuanced.StructuredOutputs != nil {
		t.Fatalf("present-without-verdict must stay nil, got %+v", nuanced)
	}
	if nuanced.Reasoning == nil || !*nuanced.Reasoning {
		t.Fatalf("stated thinking.supported=true must map, got %+v", nuanced)
	}

	// A bare ID with nothing stated yields no capabilities at all.
	if models["claude-plain"].capabilities != nil {
		t.Fatalf("expected nil capabilities for bare model, got %+v", models["claude-plain"].capabilities)
	}
}

// The exact reproduction set from PR #72 review: generically named keys under
// foreign shapes must degrade the field, never fail discovery for the provider.
func TestParseModelsResponseForeignShapesDegradeFieldOnly(t *testing.T) {
	bodies := []string{
		`{"data":[{"id":"m","capabilities":["chat","vision"]}]}`,
		`{"data":[{"id":"m","capabilities":"chat"}]}`,
		`{"data":[{"id":"m","max_tokens":"4096"}]}`,
		`{"data":[{"id":"m","max_tokens":4096.0}]}`,
		`{"data":[{"id":"m","max_input_tokens":1e6}]}`,
		`{"data":[{"id":"m","max_input_tokens":10.5}]}`,
		`{"data":[{"id":"m","architecture":"transformer"}]}`,
		`{"data":[{"id":"m","context_length":"32768"}]}`,
		`{"data":[{"id":"m","supported_parameters":"tools"}]}`,
		`{"data":[{"id":"m","reasoning":null}]}`,
		`{"data":[{"id":"m","reasoning":{}}]}`,
		`{"data":[{"id":"m","reasoning":{"supported":false},"capabilities":{"image_input":{"supported":true}}}]}`,
		`{"data":[{"id":"m","max_tokens":1e300}]}`,
		`{"data":[{"id":"m","max_input_tokens":2147483648}]}`,
		`{"data":[{"id":"m","reasoning":true}]}`,
		`{"data":[{"id":"m","top_provider":"none"},{"id":"n","context_length":100}]}`,
		`{"data":[{"id":"m","capabilities":{"image_input":"yes","thinking":{"supported":"maybe"},"effort":7}}]}`,
	}
	for _, body := range bodies {
		models, _, _, err := parseModelsResponse([]byte(body))
		if err != nil {
			t.Errorf("foreign shape failed discovery: %v\nbody: %s", err, body)
			continue
		}
		if _, ok := models["m"]; !ok && !strings.Contains(body, `"id":""`) {
			t.Errorf("entry lost to foreign shape: %s", body)
		}
		for id, m := range models {
			if m == nil || (m.capabilities != nil && m.capabilities.ContextWindow != nil && *m.capabilities.ContextWindow <= 0) {
				t.Errorf("%s: non-positive window leaked for %q", body, id)
			}
		}
	}

	// Integral floats and exponent notation ARE accepted numbers.
	models, _, _, err := parseModelsResponse([]byte(`{"data":[
	  {"id":"floaty","max_tokens":4096.0},
	  {"id":"sci","max_input_tokens":1e6}
	]}`))
	if err != nil {
		t.Fatalf("integral-number decode failed: %v", err)
	}
	if c := models["floaty"].capabilities; c == nil || c.MaxOutputTokens == nil || *c.MaxOutputTokens != 4096 {
		t.Errorf("max_tokens 4096.0 should map to 4096, got %+v", models["floaty"].capabilities)
	}
	if c := models["sci"].capabilities; c == nil || c.MaxInputTokens == nil || *c.MaxInputTokens != 1000000 {
		t.Errorf("max_input_tokens 1e6 should map to 1000000, got %+v", models["sci"].capabilities)
	}

	// A malformed sibling inside capabilities does not sink its siblings.
	models, _, _, err = parseModelsResponse([]byte(
		`{"data":[{"id":"mixed","capabilities":{"image_input":"yes","thinking":{"supported":true}}}]}`))
	if err != nil {
		t.Fatalf("malformed sibling failed: %v", err)
	}
	c := models["mixed"].capabilities
	if c == nil || c.Vision != nil || c.Reasoning == nil || !*c.Reasoning {
		t.Fatalf("good sibling lost to bad one: %+v", c)
	}
}

// live-shaped OpenRouter entry subset: multimodal+reasoning, text-only, a
// window/top_provider disagreement, and a minimal entry missing everything.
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
  {"id":"deepseek/deepseek-chat","context_length":163840,
   "architecture":{"input_modalities":["text"]},
   "top_provider":{"context_length":128000,"max_completion_tokens":16000}},
  {"id":"bare/entry"}
]}`

func TestParseOpenRouterModelsResponseMapping(t *testing.T) {
	models, hasMore, _, err := parseModelsResponse([]byte(openRouterFixture))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if hasMore {
		t.Fatal("OpenRouter lists are single-page; hasMore must be false")
	}
	if len(models) != 4 {
		t.Fatalf("expected 4 models, got %d", len(models))
	}

	rich := models["qwen/qwen4-35b-a3b"].capabilities
	if rich == nil || rich.ContextWindow == nil || *rich.ContextWindow != 1048576 {
		t.Fatalf("unexpected window: %+v", rich)
	}
	if rich.MaxInputTokens != nil {
		t.Fatalf("max_input_tokens must never be derived, got %d", *rich.MaxInputTokens)
	}
	// max_completion_tokens describes one endpoint and is often synthesized;
	// it must never become a hard reject limit.
	if rich.MaxOutputTokens != nil {
		t.Fatalf("top_provider.max_completion_tokens must NOT be mapped, got %d", *rich.MaxOutputTokens)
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

	// Window comes from the model-wide top-level figure only; a disagreeing
	// top_provider window must neither win nor mix sources, and its completion
	// cap stays unmapped.
	ds := models["deepseek/deepseek-chat"].capabilities
	if ds == nil || ds.ContextWindow == nil || *ds.ContextWindow != 163840 || ds.MaxOutputTokens != nil {
		t.Fatalf("window must come from top-level context_length: %+v", ds)
	}

	// A bare entry with nothing stated maps to no capabilities at all.
	if models["bare/entry"].capabilities != nil {
		t.Fatalf("expected nil capabilities for bare entry, got %+v", models["bare/entry"].capabilities)
	}
}

// A reasoning OBJECT present does not assert support: mere presence is not a
// positive statement ({"mandatory":false} appears on OpenRouter models with no
// reasoning parameter today). Only non-empty supported_efforts implies it.
func TestReasoningObjectAloneDoesNotAssertSupport(t *testing.T) {
	for name, body := range map[string]string{
		"null":       `{"data":[{"id":"m","reasoning":null}]}`,
		"empty":      `{"data":[{"id":"m","reasoning":{}}]}`,
		"says-false": `{"data":[{"id":"m","reasoning":{"supported":false},"mandatory":false}]}`,
		"no-efforts": `{"data":[{"id":"m","reasoning":{"default_enabled":true}}]}`,
	} {
		models, _, _, err := parseModelsResponse([]byte(body))
		if err != nil {
			t.Fatalf("%s: parse: %v", name, err)
		}
		caps := models["m"].capabilities
		if caps != nil && (caps.Reasoning != nil || caps.ThinkingLevels != nil) {
			t.Errorf("%s: reasoning asserted without a positive statement: %+v", name, caps)
		}
	}

	// The one positive sub-statement DOES imply support, together with its levels.
	models, _, _, err := parseModelsResponse([]byte(
		`{"data":[{"id":"m","reasoning":{"supported_efforts":["high","medium"]}}]}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	caps := models["m"].capabilities
	if caps == nil || caps.Reasoning == nil || !*caps.Reasoning {
		t.Fatalf("supported_efforts must imply reasoning, got %+v", caps)
	}
	if got := strings.Join(caps.ThinkingLevels, ","); got != "medium,high" {
		t.Errorf("levels = %q, want medium,high", got)
	}
}

// Window + input maximum come from exactly one source per entry, in the fixed
// order max_model_len > Anthropic max_input_tokens > OpenRouter context_length
// (PR #72 review). The reviewer's exact repro pairs must resolve the served /
// stated figure, never mix two sources into one pair.
func TestWindowPrecedenceSingleSource(t *testing.T) {
	cases := []struct {
		name        string
		body        string
		window      int
		inputTokens *int
	}{
		{"vllm beats anthropic input",
			`{"data":[{"id":"m","max_model_len":32768,"max_input_tokens":200000}]}`,
			32768, ptr(32768)},
		{"vllm beats context_length",
			`{"data":[{"id":"m","max_model_len":32768,"context_length":131072}]}`,
			32768, ptr(32768)},
		{"anthropic input beats context_length",
			`{"data":[{"id":"m","max_input_tokens":200000,"context_length":131072}]}`,
			200000, ptr(200000)},
		{"context_length alone states window only",
			`{"data":[{"id":"m","context_length":131072}]}`,
			131072, nil},
	}
	for _, tc := range cases {
		models, _, _, err := parseModelsResponse([]byte(tc.body))
		if err != nil {
			t.Fatalf("%s: parse: %v", tc.name, err)
		}
		caps := models["m"].capabilities
		if caps == nil || caps.ContextWindow == nil || *caps.ContextWindow != tc.window {
			t.Errorf("%s: window = %+v, want %d", tc.name, caps, tc.window)
			continue
		}
		if tc.inputTokens == nil {
			if caps.MaxInputTokens != nil {
				t.Errorf("%s: input maximum must stay unstated, got %d", tc.name, *caps.MaxInputTokens)
			}
		} else if caps.MaxInputTokens == nil || *caps.MaxInputTokens != *tc.inputTokens {
			t.Errorf("%s: input maximum = %+v, want %d", tc.name, caps.MaxInputTokens, *tc.inputTokens)
		}
	}
}

// Out-of-range numbers are rejected by construction, not by platform luck.
func TestLenientIntUpperBound(t *testing.T) {
	for _, body := range [...]string{
		`{"data":[{"id":"m","max_tokens":1e300}]}`,
		`{"data":[{"id":"m","max_input_tokens":2147483648}]}`,
		`{"data":[{"id":"m","context_length":9.3e18}]}`,
	} {
		models, _, _, err := parseModelsResponse([]byte(body))
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if caps := models["m"].capabilities; caps != nil {
			t.Errorf("%s: out-of-range number mapped: %+v", body, caps)
		}
	}
}

// Mixed generic + OpenRouter-shaped entries in ONE list: interpretation is
// per entry, so neither shape blinds the other.
func TestParseModelsResponseMixedShapeEntries(t *testing.T) {
	models, _, _, err := parseModelsResponse([]byte(`{"data":[
	  {"id":"local-model","max_model_len":65536},
	  {"id":"vendor/model","context_length":131072,"supported_parameters":["tools"]}
	]}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	local := models["local-model"].capabilities
	if local == nil || local.ContextWindow == nil || *local.ContextWindow != 65536 {
		t.Fatalf("vLLM entry misrouted: %+v", local)
	}
	vendor := models["vendor/model"].capabilities
	if vendor == nil || vendor.ContextWindow == nil || *vendor.ContextWindow != 131072 ||
		vendor.Tools == nil || !*vendor.Tools {
		t.Fatalf("OpenRouter-shaped entry after a plain one discovered nothing: %+v", vendor)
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
		// Vendor fields must survive BOTH pages of a paginated list.
		if r.URL.Query().Get("after_id") == "" {
			w.Write([]byte(`{"data":[
			  {"id":"claude-opus-5-5","max_input_tokens":1000000,"max_tokens":128000,
			   "capabilities":{"image_input":{"supported":true},"thinking":{"supported":true},
			     "effort":{"supported":true,"low":{"supported":true},"medium":{"supported":true},"high":{"supported":true}}}}
			],"has_more":true,"last_id":"claude-opus-5-5"}`))
			return
		}
		w.Write([]byte(`{"data":[
		  {"id":"claude-sonnet-5-5","max_input_tokens":1000000,
		   "capabilities":{"image_input":{"supported":true}}}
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

	// Page 2 model: same treatment, its own stated fields only. The entry
	// resolves against the embedded-table row for this ID (which still supplies
	// tools et al.), so assert per-field provenance, not absence.
	sonnet, ok := cat.Get("anthropic/claude-sonnet-5-5")
	if !ok || sonnet.Status != StatusHealthy {
		t.Fatalf("unexpected page-2 entry: %+v", sonnet)
	}
	if sonnet.Capabilities == nil || sonnet.Capabilities.ContextWindow == nil || *sonnet.Capabilities.ContextWindow != 1000000 {
		t.Fatalf("page-2 window wrong: %+v", sonnet.Capabilities)
	}
	if src := sonnet.CapSources.Source("context_window"); src == nil || src.Kind != config.SourceDiscovery {
		t.Fatalf("page-2 context_window provenance = %+v, want discovery", src)
	}
	if src := sonnet.CapSources.Source("tools"); src == nil || src.Kind != config.SourceEmbeddedTable {
		t.Fatalf("page-2 tools provenance = %+v, want embedded_table (API states no tools capability)", src)
	}

	orModel, ok := cat.Get("openrouter/qwen/qwen4-35b-a3b")
	if !ok || orModel.Status != StatusHealthy {
		t.Fatalf("unexpected openrouter entry: %+v", orModel)
	}
	if orModel.Capabilities == nil || orModel.Capabilities.ContextWindow == nil || *orModel.Capabilities.ContextWindow != 1048576 ||
		orModel.Capabilities.Tools == nil || !*orModel.Capabilities.Tools ||
		orModel.Capabilities.MaxOutputTokens != nil {
		t.Fatalf("openrouter vendor metadata not discovered: %+v", orModel.Capabilities)
	}
	if src := orModel.CapSources.Source("context_window"); src == nil || src.Kind != config.SourceDiscovery {
		t.Fatalf("context_window provenance = %+v, want discovery", src)
	}
}
