package catalog

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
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
version: 2
server:
  allow_anonymous: true
providers:
  vllm:
    endpoint:
      engine: vllm
      dialects: [openai]
      base_url: ` + vllmSrv.URL + `
    local: true
    discover: true
    embedded_capabilities: false
    models:
      qwen3.8-27b:
        capabilities:
          vision: false
          tools: true
          max_output_tokens: 32768
  cloud:
    endpoint:
      dialects: [anthropic]
      base_url: ` + cloudSrv.URL + `
    local: false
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
      simple_widen_ctx:
        type: simple
        route:
          target: vllm/qwen3.8-27b
        capabilities:
          context_window: 262144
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
      simple_table_widen:
        type: simple
        route:
          target: cloud/claude-haiku-4-5
        capabilities:
          context_window: 262144
      simple_explicit_from:
        type: simple
        capabilities_from: cloud/custom-large
        route:
          target: vllm/opaque-model
      simple_caps_only_unrouted:
        type: simple
        capabilities_from: cloud/claude-sonnet-5-5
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
      complex_manual_only:
        type: complex
        capabilities:
          context_window: 100000
          max_output_tokens: 16384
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
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	cat, err := New(cfg, logger)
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

	// 3. Narrowing context_window below inherited discovered max_input_tokens drops
	//    the now-impossible inherited max_input_tokens so /v1/models reflects 131072.
	overCtx, _ := cat.Get("virtual/simple_override_ctx")
	if overCtx.Capabilities == nil || overCtx.Capabilities.ContextWindow == nil || *overCtx.Capabilities.ContextWindow != 131072 {
		t.Fatalf("simple_override_ctx ContextWindow = %+v, want 131072", overCtx.Capabilities)
	}
	if overCtx.Capabilities.MaxInputTokens != nil {
		t.Errorf("simple_override_ctx should drop stale MaxInputTokens > ContextWindow, got %d", *overCtx.Capabilities.MaxInputTokens)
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

	// 3b. Widening context_window above inherited discovered max_input_tokens keeps
	//     the known inherited max_input_tokens (does not discard it) and emits a
	//     deduplicated warning log.
	widenCtx, _ := cat.Get("virtual/simple_widen_ctx")
	if widenCtx.Capabilities == nil || widenCtx.Capabilities.ContextWindow == nil || *widenCtx.Capabilities.ContextWindow != 262144 {
		t.Fatalf("simple_widen_ctx ContextWindow = %+v, want 262144", widenCtx.Capabilities)
	}
	if widenCtx.Capabilities.MaxInputTokens == nil || *widenCtx.Capabilities.MaxInputTokens != 163840 {
		t.Errorf("widening context_window must preserve inherited MaxInputTokens=163840, got %+v", widenCtx.Capabilities.MaxInputTokens)
	}
	if widenCtx.CapSources["max_input_tokens"].Kind != config.SourceDiscovery {
		t.Errorf("simple_widen_ctx max_input_tokens source = %+v, want discovery", widenCtx.CapSources["max_input_tokens"])
	}
	cat.RefreshAll(context.Background()) // second refresh must not duplicate warning
	warnCount := strings.Count(logBuf.String(), "virtual_model=virtual/simple_widen_ctx")
	if warnCount != 1 {
		t.Errorf("expected exactly 1 deduplicated warn log for simple_widen_ctx, got %d:\n%s", warnCount, logBuf.String())
	}
	if strings.Contains(logBuf.String(), "virtual_model=virtual/simple_override_ctx") {
		t.Errorf("narrowing override must not trigger exceed warning:\n%s", logBuf.String())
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

	// 5b. Overriding context_window ABOVE a stale embedded-table limit must not
	// warn: the table limits are dropped as a set, so nothing contradictory
	// survives in the published entry (regression for the pre-drop comparison).
	tableWiden, _ := cat.Get("virtual/simple_table_widen")
	if tableWiden.Capabilities == nil || tableWiden.Capabilities.ContextWindow == nil || *tableWiden.Capabilities.ContextWindow != 262144 {
		t.Fatalf("simple_table_widen ContextWindow = %+v", tableWiden.Capabilities)
	}
	if tableWiden.Capabilities.MaxInputTokens != nil || tableWiden.Capabilities.MaxOutputTokens != nil {
		t.Errorf("embedded-table token limits must be dropped as a set, got %+v", tableWiden.Capabilities)
	}
	if strings.Contains(logBuf.String(), "virtual_model=virtual/simple_table_widen") {
		t.Errorf("stale table limits dropped by the override must not trigger an exceed warning:\n%s", logBuf.String())
	}

	// 6. Simple model with explicit capabilities_from overrides default route.target.
	expl, _ := cat.Get("virtual/simple_explicit_from")
	if expl.CapabilitiesFrom != "cloud/custom-large" ||
		expl.Capabilities == nil || expl.Capabilities.ContextWindow == nil || *expl.Capabilities.ContextWindow != 262144 {
		t.Errorf("simple_explicit_from = %+v", expl)
	}

	// 6b. Caps-only real target (not routed, exposed, or discovered) still resolves
	//     embedded-table / config capabilities without synthesizing a catalog entry.
	capsOnly, _ := cat.Get("virtual/simple_caps_only_unrouted")
	if capsOnly.CapabilitiesFrom != "cloud/claude-sonnet-5-5" ||
		capsOnly.Capabilities == nil || capsOnly.Capabilities.MaxOutputTokens == nil || *capsOnly.Capabilities.MaxOutputTokens != 128000 ||
		capsOnly.CapSources["max_output_tokens"].Kind != config.SourceEmbeddedTable {
		t.Errorf("simple_caps_only_unrouted = %+v", capsOnly)
	}
	if _, tracked := cat.Get("cloud/claude-sonnet-5-5"); tracked {
		t.Errorf("caps-only real target cloud/claude-sonnet-5-5 must not be auto-enrolled into catalog.models")
	}

	// 7. Complex virtual model without capabilities_from does NOT inherit classes[0]
	//    (keeps nil capabilities until operator opts in).
	cDef, _ := cat.Get("virtual/complex_default")
	if cDef.CapabilitiesFrom != "" || cDef.Capabilities != nil || cDef.CapSources != nil {
		t.Errorf("complex_default without capabilities_from should keep empty/nil caps, got %+v", cDef)
	}

	// 7b. Complex virtual model without capabilities_from but with manual capabilities
	//     publishes only its declared capabilities (attributed to model_config).
	cManual, _ := cat.Get("virtual/complex_manual_only")
	if cManual.CapabilitiesFrom != "" ||
		cManual.Capabilities == nil || *cManual.Capabilities.ContextWindow != 100000 || *cManual.Capabilities.MaxOutputTokens != 16384 ||
		cManual.CapSources["context_window"].Kind != config.SourceModelConfig {
		t.Errorf("complex_manual_only = %+v", cManual)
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
	nextCfg.VirtualProviders["virtual"].Models["complex_from_class"].Classes[1].Route.Target = "vllm/qwen3.8-27b"
	cat.ApplyConfig(nextCfg)
	cClassAfter, _ := cat.Get("virtual/complex_from_class")
	if cClassAfter.CapabilitiesFrom != "vllm/qwen3.8-27b" ||
		cClassAfter.Capabilities == nil || *cClassAfter.Capabilities.ContextWindow != 163840 {
		t.Errorf("complex_from_class after ApplyConfig = %+v", cClassAfter)
	}

	// 12. Warn dedupe is bounded per (vm, target, field): raising the widened
	// override further via the control plane must not log again.
	widened := cfg.Clone()
	*widened.VirtualProviders["virtual"].Models["simple_widen_ctx"].Capabilities.ContextWindow = 524288
	cat.ApplyConfig(widened)
	widenEntry, _ := cat.Get("virtual/simple_widen_ctx")
	if widenEntry.Capabilities == nil || *widenEntry.Capabilities.ContextWindow != 524288 {
		t.Errorf("simple_widen_ctx after widening = %+v", widenEntry.Capabilities)
	}
	if n := strings.Count(logBuf.String(), "virtual_model=virtual/simple_widen_ctx"); n != 1 {
		t.Errorf("changed override values must stay deduplicated per field, got %d warns:\n%s", n, logBuf.String())
	}
}
