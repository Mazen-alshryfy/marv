package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/mwpastore/marv/internal/config"
)

func TestVirtualModelCapabilityInheritanceAndOverrides(t *testing.T) {
	vllmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen3.8-27b","max_model_len":163840},{"id":"opaque-model"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(vllmSrv.Close)

	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-haiku-4-5"},{"id":"custom-large"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(cloudSrv.Close)

	rawYAML := `
version: 1
server:
  allow_anonymous: true
providers:
  vllm:
    type: vllm
    dialect: openai
    local: true
    base_url: ` + vllmSrv.URL + `
    discover: true
    embedded_capabilities: false
    models:
      qwen3.8-27b:
        capabilities:
          vision: false
          tools: true
          max_output_tokens: 32768
  cloud:
    type: anthropic-compatible
    dialect: anthropic
    local: false
    base_url: ` + cloudSrv.URL + `
    keys: ["k"]
    models:
      custom-large:
        capabilities:
          vision: true
          context_window: 262144
          max_output_tokens: 65536
          thinking_levels: [low, medium, high]
virtual_providers:
  virtual:
    models:
      simple_inherited:
        type: simple
        route:
          target: vllm/qwen3.8-27b
      simple_opaque:
        type: simple
        route:
          target: vllm/opaque-model
      simple_override_ctx:
        type: simple
        route:
          target: vllm/qwen3.8-27b
        capabilities:
          context_window: 131072
      simple_override_out:
        type: simple
        route:
          target: vllm/qwen3.8-27b
        capabilities:
          max_output_tokens: 16384
      simple_table_override_ctx:
        type: simple
        route:
          target: cloud/claude-haiku-4-5
        capabilities:
          context_window: 100000
      simple_explicit_from:
        type: simple
        capabilities_from: cloud/custom-large
        route:
          target: vllm/opaque-model
      complex_default:
        type: complex
        classifier: { target: vllm/opaque-model }
        catch_all: { target: cloud/claude-haiku-4-5 }
        classes:
          - name: small
            signals: ["s"]
            examples: ["e"]
            route: { target: vllm/qwen3.8-27b }
          - name: large
            signals: ["l"]
            examples: ["e"]
            route: { target: cloud/custom-large }
      complex_from_class:
        type: complex
        capabilities_from: large
        classifier: { target: vllm/opaque-model }
        catch_all: { target: cloud/claude-haiku-4-5 }
        classes:
          - name: small
            signals: ["s"]
            examples: ["e"]
            route: { target: vllm/qwen3.8-27b }
          - name: large
            signals: ["l"]
            examples: ["e"]
            route: { target: cloud/custom-large }
      complex_from_catch_all:
        type: complex
        capabilities_from: catch_all
        classifier: { target: vllm/opaque-model }
        catch_all: { target: cloud/claude-haiku-4-5 }
        classes:
          - name: small
            signals: ["s"]
            examples: ["e"]
            route: { target: vllm/qwen3.8-27b }
          - name: large
            signals: ["l"]
            examples: ["e"]
            route: { target: cloud/custom-large }
      chained_vm:
        type: simple
        capabilities_from: virtual/complex_from_class
        capabilities:
          max_output_tokens: 32000
        route:
          target: vllm/opaque-model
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

	// 1. Simple virtual model inherits discovered + configured caps and provenance.
	e, ok := cat.Get("virtual/simple_inherited")
	if !ok || e.Capabilities == nil {
		t.Fatalf("virtual/simple_inherited missing caps: %+v", e)
	}
	if e.CapabilitiesFrom != "vllm/qwen3.8-27b" {
		t.Errorf("CapabilitiesFrom = %q, want vllm/qwen3.8-27b", e.CapabilitiesFrom)
	}
	if e.Capabilities.ContextWindow == nil || *e.Capabilities.ContextWindow != 163840 ||
		e.Capabilities.MaxInputTokens == nil || *e.Capabilities.MaxInputTokens != 163840 ||
		e.Capabilities.MaxOutputTokens == nil || *e.Capabilities.MaxOutputTokens != 32768 ||
		e.Capabilities.Vision == nil || *e.Capabilities.Vision != false ||
		e.Capabilities.Tools == nil || *e.Capabilities.Tools != true {
		t.Errorf("simple_inherited caps = %+v", e.Capabilities)
	}
	if e.CapSources["context_window"].Kind != config.SourceDiscovery {
		t.Errorf("context_window provenance = %+v, want discovery", e.CapSources["context_window"])
	}
	if e.CapSources["max_output_tokens"].Kind != config.SourceModelConfig {
		t.Errorf("max_output_tokens provenance = %+v, want model_config", e.CapSources["max_output_tokens"])
	}

	// 2. Virtual model targeting an opaque model with no caps stays nil.
	opaque, ok := cat.Get("virtual/simple_opaque")
	if !ok {
		t.Fatalf("virtual/simple_opaque missing")
	}
	if opaque.Capabilities != nil || opaque.CapSources != nil {
		t.Errorf("simple_opaque should keep nil caps/sources, got caps=%+v src=%+v", opaque.Capabilities, opaque.CapSources)
	}

	// 3. Overriding context_window on top of discovered vLLM drops mirrored max_input_tokens
	//    so /v1/models max_input_tokens reflects 131072 rather than stale 163840.
	overCtx, _ := cat.Get("virtual/simple_override_ctx")
	if overCtx.Capabilities == nil || overCtx.Capabilities.ContextWindow == nil || *overCtx.Capabilities.ContextWindow != 131072 {
		t.Fatalf("simple_override_ctx ContextWindow = %+v, want 131072", overCtx.Capabilities)
	}
	if overCtx.Capabilities.MaxInputTokens != nil {
		t.Errorf("simple_override_ctx should drop stale mirrored MaxInputTokens, got %d", *overCtx.Capabilities.MaxInputTokens)
	}
	if _, has := overCtx.CapSources["max_input_tokens"]; has {
		t.Errorf("dropped max_input_tokens must not remain in CapSources: %+v", overCtx.CapSources)
	}
	if overCtx.Capabilities.MaxOutputTokens == nil || *overCtx.Capabilities.MaxOutputTokens != 32768 {
		t.Errorf("simple_override_ctx should preserve inherited MaxOutputTokens=32768, got %+v", overCtx.Capabilities.MaxOutputTokens)
	}
	if overCtx.CapSources["context_window"].Kind != config.SourceModelConfig {
		t.Errorf("overridden context_window provenance = %+v, want model_config", overCtx.CapSources["context_window"])
	}

	// 4. Overriding only max_output_tokens keeps discovered context_window and max_input_tokens.
	overOut, _ := cat.Get("virtual/simple_override_out")
	if overOut.Capabilities.ContextWindow == nil || *overOut.Capabilities.ContextWindow != 163840 ||
		overOut.Capabilities.MaxInputTokens == nil || *overOut.Capabilities.MaxInputTokens != 163840 ||
		overOut.Capabilities.MaxOutputTokens == nil || *overOut.Capabilities.MaxOutputTokens != 16384 {
		t.Errorf("simple_override_out caps = %+v", overOut.Capabilities)
	}
	if overOut.CapSources["context_window"].Kind != config.SourceDiscovery ||
		overOut.CapSources["max_output_tokens"].Kind != config.SourceModelConfig {
		t.Errorf("simple_override_out sources = %+v", overOut.CapSources)
	}

	// 5. Overriding context_window on top of an embedded-table model drops embedded-table
	//    token limits as a set while preserving non-limit embedded-table flags.
	tableOver, _ := cat.Get("virtual/simple_table_override_ctx")
	if tableOver.Capabilities.ContextWindow == nil || *tableOver.Capabilities.ContextWindow != 100000 {
		t.Fatalf("simple_table_override_ctx ContextWindow = %+v, want 100000", tableOver.Capabilities)
	}
	if tableOver.Capabilities.MaxOutputTokens != nil || tableOver.Capabilities.MaxInputTokens != nil {
		t.Errorf("embedded-table token limits must be dropped as a set on limit override, got %+v", tableOver.Capabilities)
	}
	if tableOver.Capabilities.Vision == nil || !*tableOver.Capabilities.Vision {
		t.Errorf("non-limit embedded-table capability vision should survive, got %+v", tableOver.Capabilities)
	}
	if tableOver.CapSources["vision"].Kind != config.SourceEmbeddedTable ||
		tableOver.CapSources["context_window"].Kind != config.SourceModelConfig {
		t.Errorf("simple_table_override_ctx sources = %+v", tableOver.CapSources)
	}

	// 6. Simple model with explicit capabilities_from overrides default route.target.
	expl, _ := cat.Get("virtual/simple_explicit_from")
	if expl.CapabilitiesFrom != "cloud/custom-large" ||
		expl.Capabilities == nil || expl.Capabilities.ContextWindow == nil || *expl.Capabilities.ContextWindow != 262144 {
		t.Errorf("simple_explicit_from = %+v", expl)
	}

	// 7. Complex virtual model defaults to classes[0].route.target.
	cDef, _ := cat.Get("virtual/complex_default")
	if cDef.CapabilitiesFrom != "vllm/qwen3.8-27b" ||
		cDef.Capabilities == nil || *cDef.Capabilities.ContextWindow != 163840 {
		t.Errorf("complex_default = %+v", cDef)
	}

	// 8. Complex virtual model with capabilities_from: large inherits from class "large".
	cClass, _ := cat.Get("virtual/complex_from_class")
	if cClass.CapabilitiesFrom != "cloud/custom-large" ||
		cClass.Capabilities == nil || *cClass.Capabilities.ContextWindow != 262144 ||
		!reflect.DeepEqual(cClass.Capabilities.ThinkingLevels, []string{"low", "medium", "high"}) {
		t.Errorf("complex_from_class = %+v", cClass)
	}

	// 9. Complex virtual model with capabilities_from: catch_all inherits from catch_all.target.
	cCatch, _ := cat.Get("virtual/complex_from_catch_all")
	if cCatch.CapabilitiesFrom != "cloud/claude-haiku-4-5" ||
		cCatch.Capabilities == nil || *cCatch.Capabilities.ContextWindow != 200000 ||
		cCatch.CapSources["context_window"].Kind != config.SourceEmbeddedTable {
		t.Errorf("complex_from_catch_all = %+v", cCatch)
	}

	// 10. Chained virtual model inherits from another virtual model and layers its own override.
	chained, _ := cat.Get("virtual/chained_vm")
	if chained.CapabilitiesFrom != "virtual/complex_from_class" {
		t.Errorf("chained_vm CapabilitiesFrom = %q, want virtual/complex_from_class", chained.CapabilitiesFrom)
	}
	if chained.Capabilities == nil || *chained.Capabilities.ContextWindow != 262144 || *chained.Capabilities.MaxOutputTokens != 32000 {
		t.Errorf("chained_vm caps = %+v", chained.Capabilities)
	}
	// Mutating the virtual model's entry must not have affected the target entry.
	largeReal, _ := cat.Get("cloud/custom-large")
	if *largeReal.Capabilities.MaxOutputTokens != 65536 {
		t.Errorf("target entry mutated: %+v", largeReal.Capabilities)
	}

	// 11. Control-plane ApplyConfig updating a class target refreshes the virtual model's caps.
	nextCfg := cfg.Clone()
	nextCfg.VirtualProviders["virtual"].Models["complex_default"].Classes[0].Route.Target = "cloud/custom-large"
	cat.ApplyConfig(nextCfg)
	cDefAfter, _ := cat.Get("virtual/complex_default")
	if cDefAfter.CapabilitiesFrom != "cloud/custom-large" ||
		cDefAfter.Capabilities == nil || *cDefAfter.Capabilities.ContextWindow != 262144 {
		t.Errorf("complex_default after ApplyConfig = %+v", cDefAfter)
	}
}
