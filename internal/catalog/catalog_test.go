package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/config"
)

func TestCatalogDiscoveryAliasingCapabilitiesAnd429(t *testing.T) {
	llamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "" {
			t.Errorf("expected keyless provider request without Authorization header, got %q", auth)
		}
		switch r.URL.Path {
		case "/v1/models":
			w.Write([]byte(`{"data":[{"id":"qwen3.8-flash-next-unsloth-ud-iq4_xs-v31"}]}`))
		case "/props":
			w.Write([]byte(`{"total_slots":4,"modalities":{"vision":false},"default_generation_settings":{"n_ctx":32768}}`))
		case "/slots":
			w.Write([]byte(`[{"is_processing":true},{"is_processing":true},{"is_processing":false},{"is_processing":false}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer llamaSrv.Close()

	vllmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer vllm-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"data":[{"id":"qwen3.8-27b","max_model_len":65536}]}`))
	}))
	defer vllmSrv.Close()

	// Paginated Anthropic /v1/models (page 1 + page 2), then 429 on second sweep.
	var cloudCalls atomic.Int32
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := cloudCalls.Add(1)
		if n >= 3 {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		if r.URL.Query().Get("after_id") == "" {
			w.Write([]byte(`{"data":[{"id":"claude-opus-5-5"}],"has_more":true,"last_id":"claude-opus-5-5"}`))
			return
		}
		w.Write([]byte(`{"data":[{"id":"claude-sonnet-5-5"}],"has_more":false,"last_id":"claude-sonnet-5-5"}`))
	}))
	defer cloudSrv.Close()

	rawYAML := `
version: 2
providers:
  "llamacpp[yoshi]":
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: ` + llamaSrv.URL + `
    local: true
    discover: true
    aliases:
      - match: "qwen3.8-flash-next*"
        as: "qwen3.8-flash-next"
  "vllm[yoshi]":
    endpoint:
      engine: vllm
      dialects: [openai]
      base_url: ` + vllmSrv.URL + `
    local: true
    keys: ["vllm-secret"]
    discover: true
  anthropic:
    endpoint:
      dialects: [anthropic]
      base_url: ` + cloudSrv.URL + `
    local: false
    keys: ["ant-secret"]
    passthrough:
      - "claude-*-5-5"
virtual_keys:
  k1: { name: test, key: vk-1 }
virtual_providers:
  virtual:
    models:
      check:
        type: simple
        route:
          target: anthropic/claude-opus-5-5
          fallbacks:
            - target: anthropic/claude-missing-model
              weight: 100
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

	aliased, ok := cat.Get("llamacpp[yoshi]/qwen3.8-flash-next")
	if !ok || aliased.Status != StatusHealthy || aliased.UpstreamID != "qwen3.8-flash-next-unsloth-ud-iq4_xs-v31" {
		t.Fatalf("unexpected aliased entry: %+v", aliased)
	}
	if aliased.Capabilities == nil || aliased.Capabilities.Vision == nil || *aliased.Capabilities.Vision || *aliased.Capabilities.ContextWindow != 32768 {
		t.Fatalf("unexpected /props capabilities: %+v", aliased.Capabilities)
	}
	slots, ok := cat.ProviderSlots("llamacpp[yoshi]")
	if !ok || slots.Total != 4 || slots.Busy != 2 {
		t.Fatalf("expected 2/4 busy slots, got %+v", slots)
	}

	vllmModel, ok := cat.Get("vllm[yoshi]/qwen3.8-27b")
	if !ok || vllmModel.Status != StatusHealthy || *vllmModel.Capabilities.ContextWindow != 65536 {
		t.Fatalf("unexpected vLLM entry: %+v", vllmModel)
	}

	// Both page 1 (opus) AND page 2 (sonnet) must be discovered healthy!
	opus, ok := cat.Get("anthropic/claude-opus-5-5")
	if !ok || !opus.Exposed || opus.Status != StatusHealthy {
		t.Fatalf("expected healthy exposed anthropic/claude-opus-5-5, got %+v", opus)
	}
	sonnet, ok := cat.Get("anthropic/claude-sonnet-5-5")
	if !ok || !sonnet.Exposed || sonnet.Status != StatusHealthy {
		t.Fatalf("expected page-2 model anthropic/claude-sonnet-5-5 discovered healthy, got %+v", sonnet)
	}
	missing, ok := cat.Get("anthropic/claude-missing-model")
	if !ok || missing.Status != StatusUnhealthy || missing.Exposed {
		t.Fatalf("expected unhealthy non-exposed tracked anthropic/claude-missing-model, got %+v", missing)
	}

	// Second refresh hits 429 on anthropic -> respects Retry-After without flapping opus down.
	cat.RefreshAll(context.Background())
	opusAfter429, _ := cat.Get("anthropic/claude-opus-5-5")
	if opusAfter429.Status != StatusHealthy {
		t.Fatalf("429 probe should preserve cached healthy status during backoff, got %s", opusAfter429.Status)
	}
	cat.RefreshAll(context.Background())
	if got := cloudCalls.Load(); got != 3 {
		t.Fatalf("expected probe backoff to suppress 4th call, got %d calls", got)
	}
}

func TestPassiveHealthScopedToModelAndKeyAndCapped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[{"id":"m-limited"},{"id":"m-fine"}]}`))
	}))
	defer srv.Close()

	rawYAML := `
version: 2
server:
  allow_anonymous: true
providers:
  cloud:
    endpoint:
      dialects: [openai]
      base_url: ` + srv.URL + `
    local: false
    keys: ["key-a", "key-b"]
    passthrough: ["m-limited", "m-fine"]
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

	// 1. Single-key 429 with huge Retry-After on m-limited MUST NOT bench m-fine AND must clamp backoff!
	if got := ParseRetryAfter("3600"); got != MaxRetryAfterBackoff {
		t.Fatalf("expected Retry-After 3600 clamped to %s, got %s", MaxRetryAfterBackoff, got)
	}
	// Multi-key provider: 429 on key-a cools key-a, keeps m-limited healthy for key-b!
	cat.RecordPassiveFailure("cloud", "m-limited", 0, http.StatusTooManyRequests, time.Hour)
	if k, idx := cat.SelectKeyWithIndex("cloud"); k != "key-b" || idx != 1 {
		t.Fatalf("expected 429 on key-a to rotate to key-b, got %q (idx=%d)", k, idx)
	}
	limited, _ := cat.Get("cloud/m-limited")
	if limited.Status != StatusHealthy {
		t.Fatalf("expected cloud/m-limited to stay healthy while key-b is uncooled, got %s", limited.Status)
	}
	// Once ALL keys are cooled by 429, m-limited transitions to rate_limited while m-fine stays healthy!
	cat.RecordPassiveFailure("cloud", "m-limited", 1, http.StatusTooManyRequests, time.Hour)
	limited, _ = cat.Get("cloud/m-limited")
	fine, _ := cat.Get("cloud/m-fine")
	if limited.Status != StatusRateLimited {
		t.Fatalf("expected cloud/m-limited rate_limited after all keys cooled, got %s", limited.Status)
	}
	if fine.Status != StatusHealthy {
		t.Fatalf("expected cloud/m-fine to remain healthy, got %s", fine.Status)
	}
	cat.RecordSuccess("cloud", "m-limited", 0)
	cat.RecordSuccess("cloud", "m-limited", 1)

	// 1b. 403 MUST NOT quarantine a key or take down sibling models!
	cat.RecordPassiveFailure("cloud", "m-limited", 0, http.StatusForbidden, 0)
	cat.RecordPassiveFailure("cloud", "m-limited", 1, http.StatusForbidden, 0)
	fine, _ = cat.Get("cloud/m-fine")
	if fine.Status != StatusHealthy {
		t.Fatalf("expected 403 NOT to quarantine keys or bench m-fine, got %s", fine.Status)
	}

	// 2. Quarantining key-a (401) causes SelectKeyWithIndex to skip key-a and serve key-b.
	cat.RecordPassiveFailure("cloud", "m-fine", 0, http.StatusUnauthorized, 0)
	for i := 0; i < 4; i++ {
		k, idx := cat.SelectKeyWithIndex("cloud")
		if k != "key-b" || idx != 1 {
			t.Fatalf("expected quarantined key-a skipped in favor of key-b, got %q (idx=%d)", k, idx)
		}
	}
	// m-fine stays healthy while key-b is still available.
	fine, _ = cat.Get("cloud/m-fine")
	if fine.Status != StatusHealthy {
		t.Fatalf("expected m-fine healthy while key-b unquarantined, got %s", fine.Status)
	}
	// Quarantining key-b too marks provider models unhealthy.
	cat.RecordPassiveFailure("cloud", "m-fine", 1, http.StatusUnauthorized, 0)
	fine, _ = cat.Get("cloud/m-fine")
	if fine.Status != StatusUnhealthy {
		t.Fatalf("expected m-fine unhealthy when all keys quarantined, got %s", fine.Status)
	}
	// A successful authenticated /v1/models probe lifts quarantine on the probed key!
	cat.RefreshAll(context.Background())
	fine, _ = cat.Get("cloud/m-fine")
	if fine.Status != StatusHealthy {
		t.Fatalf("expected successful authenticated probe to lift key quarantine, got %s", fine.Status)
	}

	// 3. 5xx / 529 / transport errors trip model-scoped unhealthy state.
	cat.RecordPassiveFailure("cloud", "m-fine", 1, 529, 0)
	fine, _ = cat.Get("cloud/m-fine")
	if fine.Status != StatusUnhealthy {
		t.Fatalf("expected 529 to trip model cooldown, got %s", fine.Status)
	}
	cat.RecordSuccess("cloud", "m-fine", 1)
	cat.RecordTransportError("cloud", "m-fine", 1, context.DeadlineExceeded)
	fine, _ = cat.Get("cloud/m-fine")
	if fine.Status != StatusUnhealthy {
		t.Fatalf("expected transport error to trip model cooldown, got %s", fine.Status)
	}
}

func TestConsistentAliasExposureAcrossAvailability(t *testing.T) {
	var serveModel atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveModel.Load() {
			w.Write([]byte(`{"data":[{"id":"qwen-v1"}]}`))
		} else {
			w.Write([]byte(`{"data":[]}`))
		}
	}))
	defer srv.Close()

	rawYAML := `
version: 2
server:
  allow_anonymous: true
providers:
  cloud:
    endpoint:
      dialects: [openai]
      base_url: ` + srv.URL + `
    local: false
    aliases:
      - match: "qwen-*"
        as: "qwen-internal"
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, _ := New(cfg, nil)

	// Without passthrough on a non-local provider, alias must NEVER become Exposed even when live.
	serveModel.Store(false)
	cat.RefreshAll(context.Background())
	e0, _ := cat.Get("cloud/qwen-internal")
	serveModel.Store(true)
	cat.RefreshAll(context.Background())
	e1, _ := cat.Get("cloud/qwen-internal")
	if e0.Exposed || e1.Exposed {
		t.Fatalf("non-local alias without passthrough should stay Exposed=false regardless of hits, got e0=%v e1=%v", e0.Exposed, e1.Exposed)
	}
}

func TestFailOpenCapabilityChecks(t *testing.T) {
	f := false
	tr := true
	ctx16k := 16384
	maxOut4k := 4096

	if err := CheckCapabilities(nil, RequestCapabilities{HasImages: true, EstimatedInputTokens: 50000}); err != nil {
		t.Fatalf("expected unknown capabilities to fail open, got %v", err)
	}
	if err := CheckCapabilities(&config.Capabilities{}, RequestCapabilities{HasImages: true, EstimatedInputTokens: 50000}); err != nil {
		t.Fatalf("expected empty capabilities to fail open, got %v", err)
	}
	if err := CheckCapabilities(&config.Capabilities{Vision: &f}, RequestCapabilities{HasImages: true}); err == nil {
		t.Fatalf("expected vision=false to reject image request")
	}
	if err := CheckCapabilities(&config.Capabilities{Vision: &tr}, RequestCapabilities{HasImages: true}); err != nil {
		t.Fatalf("expected vision=true to allow image request, got %v", err)
	}
	if err := CheckCapabilities(&config.Capabilities{ContextWindow: &ctx16k}, RequestCapabilities{EstimatedInputTokens: 12000, RequestedMaxOutput: 8000}); err == nil {
		t.Fatalf("expected total tokens > context_window to fail")
	}
	if err := CheckCapabilities(&config.Capabilities{MaxOutputTokens: &maxOut4k}, RequestCapabilities{RequestedMaxOutput: 8192}); err == nil {
		t.Fatalf("expected requested max_tokens > max_output_tokens to fail")
	}
}

func TestServingTierVariantExposureAndAnnotation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[
			{"id":"google/gemini-2.5-pro"},
			{"id":"google/gemini-2.5-pro:free"},
			{"id":"google/gemini-2.5-pro:free:online"},
			{"id":"google/gemini-2.5-pro:local-only"},
			{"id":"meta-llama/llama-3.1-8b-instruct"},
			{"id":"meta-llama/llama-3.1-8b-instruct:free"},
			{"id":"orphan/model:beta"},
			{"id":"exact/team-model"},
			{"id":"exact/team-model:solo"},
			{"id":"priv/hidden-model"},
			{"id":"priv/hidden-model:beta"},
			{"id":"leak/team-tier-2.5-pro"},
			{"id":"leak/team-tier-2.5-pro:solo"},
			{"id":"wld/w-model"},
			{"id":"wld/w-model:free"},
			{"id":"wld/w-model:free:online"}
		]}`))
	}))
	defer srv.Close()

	rawYAML := `
version: 2
providers:
  aggregator:
    endpoint:
      dialects: [openai]
      base_url: ` + srv.URL + `
    local: false
    passthrough:
      - "*-2.5-pro"
      - "exact/team-model"
      - "priv/hidden-model:*"
      - "wld/*:free"
    models:
      "google/gemini-2.5-pro":
        capabilities:
          vision: false
      "google/gemini-2.5-pro:free":
        capabilities:
          max_output_tokens: 1024
      "vanishing/model-x":
        capabilities:
          vision: true
    aliases:
      - match: "leak/team-tier-2.5-pro:solo"
        as: "bargain"
virtual_keys:
  k1: { name: test, key: vk-1 }
virtual_providers:
  virtual:
    models:
      check:
        type: simple
        route:
          target: aggregator/google/gemini-2.5-pro:free
          fallbacks:
            - target: aggregator/meta-llama/llama-3.1-8b-instruct
              weight: 20
            - target: aggregator/meta-llama/llama-3.1-8b-instruct:free
              weight: 20
            - target: aggregator/priv/hidden-model
              weight: 20
            - target: aggregator/vanishing/model-x
              weight: 20
            - target: aggregator/vanishing/model-x:free
              weight: 20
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

	base, ok := cat.Get("aggregator/google/gemini-2.5-pro")
	if !ok || !base.Exposed || base.VariantOf != "" {
		t.Fatalf("unexpected base entry: %+v", base)
	}

	// The ":free" variant inherits its base's exposure from the "*-2.5-pro" glob
	// (which matches the base exactly and NOT the variant) and is annotated.
	variant, ok := cat.Get("aggregator/google/gemini-2.5-pro:free")
	if !ok || !variant.Exposed || variant.UpstreamID != "google/gemini-2.5-pro:free" {
		t.Fatalf("expected exposed variant entry, got %+v", variant)
	}
	if variant.VariantOf != "aggregator/google/gemini-2.5-pro" {
		t.Fatalf("expected variant annotation, got %q", variant.VariantOf)
	}

	// Stacked suffixes resolve transitively ("…:free:online" sees "…:free").
	stacked, ok := cat.Get("aggregator/google/gemini-2.5-pro:free:online")
	if !ok || !stacked.Exposed || stacked.VariantOf != "aggregator/google/gemini-2.5-pro:free" {
		t.Fatalf("expected exposed stacked variant linked to its parent, got %+v", stacked)
	}

	// The reserved ":local-only" token is never a serving-tier identity: even with
	// a glob-named base it stays unlisted.
	if e, ok := cat.Get("aggregator/google/gemini-2.5-pro:local-only"); ok {
		t.Fatalf("reserved :local-only suffix must not become a variant entry, got %+v", e)
	}

	// An exact passthrough enumeration exposes only the named model: the ":solo"
	// sibling is NOT dragged in by inheritance.
	exactBase, ok := cat.Get("aggregator/exact/team-model")
	if !ok || !exactBase.Exposed {
		t.Fatalf("expected exactly-passthroughed base exposed, got %+v", exactBase)
	}
	if e, ok := cat.Get("aggregator/exact/team-model:solo"); ok {
		t.Fatalf("exact passthrough must not inherit variants, got %+v", e)
	}

	// A variant whose base was never discovered and that nothing references is
	// not listed at all (discovery alone never exposes remote providers).
	if e, ok := cat.Get("aggregator/orphan/model:beta"); ok {
		t.Fatalf("expected orphan variant to stay unlisted, got %+v", e)
	}

	// Routing-referenced (non-globbed, non-exposed) IDs are still tracked. A
	// referenced variant whose base is itself route-only (unexposed) carries no
	// annotation — same anti-dangling rule as below.
	refVariant, ok := cat.Get("aggregator/meta-llama/llama-3.1-8b-instruct:free")
	if !ok || refVariant.Exposed {
		t.Fatalf("expected referenced variant tracked but unexposed, got %+v", refVariant)
	}
	if refVariant.VariantOf != "" {
		t.Fatalf("expected no annotation for route-only base, got %q", refVariant.VariantOf)
	}

	// ... but never to an UNEXPOSED base: priv/hidden-model is exposed only via
	// the "priv/hidden-model:*" glob on the variant itself, while its base exists
	// solely as a routing reference — no dangling annotation there.
	privVariant, ok := cat.Get("aggregator/priv/hidden-model:beta")
	if !ok || !privVariant.Exposed {
		t.Fatalf("expected glob-exposed variant, got %+v", privVariant)
	}
	if privVariant.VariantOf != "" {
		t.Fatalf("annotation must not dangle at an unexposed base, got %q", privVariant.VariantOf)
	}
	privBase, ok := cat.Get("aggregator/priv/hidden-model")
	if !ok || privBase.Exposed {
		t.Fatalf("expected referenced-only base tracked but unexposed, got %+v", privBase)
	}

	// An aliased variant never leaks its raw upstream ID through the annotation.
	if bargain, ok := cat.Get("aggregator/bargain"); !ok {
		t.Fatalf("expected alias entry")
	} else if bargain.VariantOf != "" {
		t.Fatalf("alias leaked upstream variant link: %q", bargain.VariantOf)
	}

	// Operator capability overrides configured on the base apply to its variant.
	if variant.Capabilities == nil || variant.Capabilities.Vision == nil || *variant.Capabilities.Vision {
		t.Fatalf("expected inherited vision:false override on variant, got %+v", variant.Capabilities)
	}

	// Exposure inheritance steps parent-by-parent through wildcard-exposed
	// intermediates: "wld/*:free" glob-exposes "wld/w-model:free", which then
	// exposes the stacked ":free:online" even though neither matches a root-level
	// glob and the root "wld/w-model" stays unexposed.
	if e, ok := cat.Get("aggregator/wld/w-model"); ok && e.Exposed {
		t.Fatalf("root of an intermediate-wildcard chain must stay unexposed, got %+v", e)
	}
	wFree, ok := cat.Get("aggregator/wld/w-model:free")
	if !ok || !wFree.Exposed {
		t.Fatalf("expected wildcard-glob-exposed variant, got %+v", wFree)
	}
	if wFree.VariantOf != "" {
		t.Fatalf("no annotation while the base stays unexposed, got %q", wFree.VariantOf)
	}
	wDeep, ok := cat.Get("aggregator/wld/w-model:free:online")
	if !ok || !wDeep.Exposed || wDeep.VariantOf != "aggregator/wld/w-model:free" {
		t.Fatalf("expected transitively inherited stacked variant, got %+v", wDeep)
	}

	// Partial variant overrides LAYER on top of base guardrails instead of
	// replacing them: vision:false from the base survives alongside the variant's
	// own max_output_tokens.
	if variant.Capabilities == nil || variant.Capabilities.MaxOutputTokens == nil || *variant.Capabilities.MaxOutputTokens != 1024 {
		t.Fatalf("expected variant's own max_output_tokens override, got %+v", variant.Capabilities)
	}
	if variant.Capabilities == nil || variant.Capabilities.Vision == nil || *variant.Capabilities.Vision {
		t.Fatalf("base vision:false guardrail must survive partial variant override, got %+v", variant.Capabilities)
	}

	// ensureTracked entries (routing-referenced but absent from upstream
	// discovery) inherit base capability overrides too — the merge needs only
	// config, never discovery state.
	vanishFree, ok := cat.Get("aggregator/vanishing/model-x:free")
	if !ok || vanishFree.Exposed {
		t.Fatalf("expected referenced pre-discovery variant tracked but unexposed, got %+v", vanishFree)
	}
	if vanishFree.Capabilities == nil || vanishFree.Capabilities.Vision == nil || !*vanishFree.Capabilities.Vision {
		t.Fatalf("pre-discovery variant must inherit base vision:true override, got %+v", vanishFree.Capabilities)
	}
	if vanishFree.VariantOf != "" {
		t.Fatalf("pre-discovery variant must not annotate an unexposed base, got %q", vanishFree.VariantOf)
	}

	// Routing-referencing the variant enrolls it (health-check tracked).
	if !containsRef(cfg.ReferencedRealModels(), "aggregator/google/gemini-2.5-pro:free") {
		t.Fatalf("route target with :free suffix missing from ReferencedRealModels: %+v", cfg.ReferencedRealModels())
	}

	exposedIDs := map[string]bool{}
	for _, e := range cat.ListExposed() {
		exposedIDs[e.ID] = true
	}
	if !exposedIDs["aggregator/google/gemini-2.5-pro:free"] {
		t.Fatalf("variant missing from ListExposed: %v", exposedIDs)
	}
}

func containsRef(refs []config.ModelRef, want string) bool {
	for _, r := range refs {
		if r.String() == want {
			return true
		}
	}
	return false
}

// A key is found again by its fingerprint whatever its position or cooldown, and looking
// it up does not move the rotation.
func TestSelectKeyByFingerprint(t *testing.T) {
	cfg, err := config.Load([]byte(`
version: 2
server:
  allow_anonymous: true
providers:
  cloud:
    endpoint:
      base_url: http://127.0.0.1:1
    keys: ["key-a", "key-b", "key-c"]
    passthrough: ["m"]
  keyless:
    endpoint:
      base_url: http://127.0.0.1:1
    local: true
    passthrough: ["m"]
`), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	fp := KeyFingerprint("key-b")
	if fp == "" || fp == KeyFingerprint("key-a") || KeyFingerprint("") != "" {
		t.Fatalf("fingerprint %q", fp)
	}
	// Quarantined and cooling down: still the key that is asked for.
	cat.RecordPassiveFailure("cloud", "m", 1, http.StatusUnauthorized, 0)
	for i := 0; i < 3; i++ {
		if k, idx, ok := cat.SelectKeyByFingerprint("cloud", fp); !ok || k != "key-b" || idx != 1 {
			t.Fatalf("by fingerprint: %q idx=%d ok=%v", k, idx, ok)
		}
	}
	if k, _ := cat.SelectKeyWithIndex("cloud"); k != "key-a" {
		t.Fatalf("fingerprint lookups moved the rotation: next key %q", k)
	}
	for _, tc := range [][2]string{{"cloud", KeyFingerprint("key-z")}, {"cloud", ""}, {"keyless", ""}, {"nope", fp}} {
		if k, idx, ok := cat.SelectKeyByFingerprint(tc[0], tc[1]); ok || k != "" || idx != -1 {
			t.Errorf("%v: got %q idx=%d ok=%v, want no key", tc, k, idx, ok)
		}
	}
}
