package router

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
)

type stubClassifier struct {
	called      int
	lastTarget  string
	lastLocal   bool
	lastClasses []string
	returnClass string
	returnErr   error
	fn          func(target ResolvedTarget, localOnly bool, classes []config.ClassConfig) (string, error)
}

func (s *stubClassifier) Classify(_ context.Context, target ResolvedTarget, localOnly bool, _ string, classes []config.ClassConfig) (string, error) {
	s.called++
	s.lastTarget = target.CanonicalID
	s.lastLocal = localOnly
	s.lastClasses = make([]string, len(classes))
	for i, c := range classes {
		s.lastClasses[i] = c.Name
	}
	if s.fn != nil {
		return s.fn(target, localOnly, classes)
	}
	return s.returnClass, s.returnErr
}

func loadTestRouter(t *testing.T, relPath string, clf Classifier) (*Router, *catalog.Catalog, *config.Config) {
	t.Helper()
	cfg, err := config.LoadFile(filepath.Join("..", "..", relPath), config.LoadOptions{AllowMissingEnv: true})
	if err != nil {
		t.Fatalf("load %s: %v", relPath, err)
	}
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	for _, ref := range cfg.ReferencedRealModels() {
		var caps *config.Capabilities
		if p := cfg.Providers[ref.Provider]; p != nil {
			caps = p.DefaultCapabilities
			if p.Models != nil {
				if m, ok := p.Models[ref.Model]; ok && m != nil && m.Capabilities != nil {
					caps = caps.Merge(m.Capabilities)
				}
			}
		}
		cat.SetModelHealthForTest(ref.String(), catalog.StatusHealthy, caps)
	}
	rt, err := New(cfg, cat, clf)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	return rt, cat, cfg
}

func TestRealWorldRoutingRulesAndCatchAllPrecedence(t *testing.T) {
	clf := &stubClassifier{returnClass: "large"}
	rt, cat, cfg := loadTestRouter(t, "configs/real-world.yaml", clf)
	cat.SetModelHealthForTest("anthropic/claude-sonnet-5-5", catalog.StatusHealthy, nil)

	key := cfg.VirtualKeys["mike"].Key

	dec, err := rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: "review"})
	if err != nil {
		t.Fatalf("route review: %v", err)
	}
	if dec.MatchedRule != "route-reviewer" || dec.Candidates[0].CanonicalID != "anthropic/claude-opus-5-5" {
		t.Fatalf("unexpected review decision: %+v %+v", dec, dec.Candidates)
	}

	// Verify word-boundary semantics (\b) on every regex routing rule in real-world.yaml
	// (positive matches at start-of-string and after non-word separators, plus negative
	// cases where letters precede the suffix or follow it).
	wordBoundaryCases := []struct {
		model    string
		wantRule string // "" means must NOT match any rule (falls through to catch_all)
	}{
		// route-reviewer: r"\breview$"
		{model: "review", wantRule: "route-reviewer"},
		{model: "code-review", wantRule: "route-reviewer"},
		{model: "team/review", wantRule: "route-reviewer"},
		{model: "preview", wantRule: ""},
		{model: "codereview", wantRule: ""},
		{model: "review-v2", wantRule: ""},
		// route-small: r"\bsm(?:al|o)l$"
		{model: "small", wantRule: "route-small"},
		{model: "smol", wantRule: "route-small"},
		{model: "my-small", wantRule: "route-small"},
		{model: "my/smol", wantRule: "route-small"},
		{model: "xsmall", wantRule: ""},
		{model: "verysmol", wantRule: ""},
		{model: "small-v2", wantRule: ""},
		// route-system-one: r"\bs(?:ystem)?-?(?:1|one)$"
		{model: "s1", wantRule: "route-system-one"},
		{model: "system-1", wantRule: "route-system-one"},
		{model: "system-one", wantRule: "route-system-one"},
		{model: "my/systemone", wantRule: "route-system-one"},
		{model: "foo-s-one", wantRule: "route-system-one"},
		{model: "xs1", wantRule: ""},
		{model: "mysystem1", wantRule: ""},
		{model: "system-1-fast", wantRule: ""},
	}
	for _, tc := range wordBoundaryCases {
		t.Run("word-boundary/"+tc.model, func(t *testing.T) {
			got, err := rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: tc.model})
			if err != nil {
				t.Fatalf("route %q: %v", tc.model, err)
			}
			if got.MatchedRule != tc.wantRule {
				t.Fatalf("model %q: MatchedRule = %q, want %q (UsedTopCatchAll=%v)", tc.model, got.MatchedRule, tc.wantRule, got.UsedTopCatchAll)
			}
			if tc.wantRule == "" && !got.UsedTopCatchAll {
				t.Fatalf("model %q: expected fallthrough to catch_all, got %+v", tc.model, got)
			}
		})
	}

	dec, err = rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: "anthropic/claude-sonnet-5-5"})
	if err != nil {
		t.Fatalf("route direct anthropic: %v", err)
	}
	if dec.UsedTopCatchAll || dec.Candidates[0].CanonicalID != "anthropic/claude-sonnet-5-5" {
		t.Fatalf("direct model hijacked by catch-all: %+v", dec)
	}

	dec, err = rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: "auto"})
	if err != nil {
		t.Fatalf("route auto: %v", err)
	}
	if !dec.UsedTopCatchAll || dec.ClassifierModel != "ollaya[yoshi]/jevk5:latest" || dec.Candidates[0].CanonicalID != "strata[yoshi]/qwen3.8-flash-next" {
		t.Fatalf("unexpected auto decision: %+v %+v", dec, dec.Candidates)
	}

	// virtual/coder's primary classifier (ollaya[yoshi]/jevk5:latest) is local, so
	// `:local-only` classifies locally and prunes remote candidates.
	if !rt.Snapshot().VirtualModelLocalCapable("virtual/coder") {
		t.Fatalf("expected virtual/coder to be local-capable")
	}
	clf.called = 0
	dec, err = rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: "virtual/coder:local-only"})
	if err != nil {
		t.Fatalf("route virtual/coder:local-only: %v", err)
	}
	if clf.called != 1 || dec.ClassifierModel != "ollaya[yoshi]/jevk5:latest" || !clf.lastLocal {
		t.Fatalf("expected local classifier with localOnly=true, got called=%d model=%q local=%v", clf.called, dec.ClassifierModel, clf.lastLocal)
	}
	if len(dec.Candidates) != 1 || !dec.Candidates[0].Local || dec.Candidates[0].CanonicalID != "strata[yoshi]/qwen3.8-flash-next" {
		t.Fatalf("expected only local candidate under :local-only, got %+v", dec.Candidates)
	}
}

func TestTypoedLocalOnlyModifiersFailClosedBeforeCatchAll(t *testing.T) {
	clf := &stubClassifier{returnClass: "small"}
	rt, cat, cfg := loadTestRouter(t, "configs/real-world.yaml", clf)
	key := cfg.VirtualKeys["mike"].Key

	// Register real tagged models including one ending in `:local` to prove legitimate tags still work!
	cat.SetModelHealthForTest("llamacpp[iapetus]/llama3:8b", catalog.StatusHealthy, nil)
	cat.SetModelHealthForTest("llamacpp[iapetus]/qwen:local", catalog.StatusHealthy, nil)

	// Every typo'd or unrecognized modifier MUST fail closed with ErrUnknownModifier
	// and NEVER fall through to routing.catch_all (which would route off-prem!).
	typos := []string{
		"virtual/coder:local-onyl",
		"virtual/coder:lcoal-only",
		"virtual/coder:local-only:",
		"virtual/coder:localonly",
		"virtual/coder:local_only",
		"virtual/coder:private",
		"virtual/coder:local-only:extra",
		"auto:local-onyl",
		"review:local-onyl",
	}
	for _, bad := range typos {
		t.Run(bad, func(t *testing.T) {
			dec, err := rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: bad})
			if !errors.Is(err, config.ErrUnknownModifier) {
				t.Fatalf("PRIVACY LEAK: %q expected ErrUnknownModifier, got dec=%+v err=%v", bad, dec, err)
			}
		})
	}

	// Legitimate catalog models with colon tags (including `:local`) MUST still work!
	for _, validTag := range []string{"llamacpp[iapetus]/llama3:8b", "llamacpp[iapetus]/llama3:8b:local-only", "llamacpp[iapetus]/qwen:local"} {
		t.Run("valid-"+validTag, func(t *testing.T) {
			dec, err := rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: validTag})
			if err != nil {
				t.Fatalf("expected legitimate tagged model %q to route, got err=%v", validTag, err)
			}
			if dec.UsedTopCatchAll {
				t.Fatalf("expected legitimate tagged model %q not to hit catch_all", validTag)
			}
		})
	}
}

func TestServingTierVariantsRouteAsFirstClassModels(t *testing.T) {
	rawYAML := `
version: 2
providers:
  aggregator:
    endpoint:
      dialects: [openai]
      base_url: https://aggregator.example.com
    local: false
  localgg:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: http://127.0.0.1:9090
    local: true
virtual_keys:
  k1: { name: k1, key: s1 }
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, _ := catalog.New(cfg, nil)
	// As if discovery had surfaced these exposed variants downstream.
	cat.SetModelHealthForTest("aggregator/google/gemini-2.5-pro:free", catalog.StatusHealthy, nil)
	cat.SetModelHealthForTest("aggregator/ollama-ish/llama3:8b", catalog.StatusHealthy, nil)
	cat.SetModelHealthForTest("localgg/model-a:fp8", catalog.StatusHealthy, nil)
	rt, err := New(cfg, cat, &stubClassifier{returnClass: "x"})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	key := cfg.VirtualKeys["k1"].Key

	// An exposed ":free" variant routes as a plain passthrough target ...
	for _, model := range []string{
		"aggregator/google/gemini-2.5-pro:free",
		"aggregator/ollama-ish/llama3:8b",
		// ... and composes with the :local-only modifier (stripped before the
		// fail-closed check runs against the remaining known ID).
		"localgg/model-a:fp8:local-only",
	} {
		dec, err := rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: model})
		if err != nil {
			t.Fatalf("expected %q to route, got err=%v", model, err)
		}
		if dec.UsedTopCatchAll || len(dec.Candidates) == 0 || dec.Candidates[0].CanonicalID != strings.TrimSuffix(model, ":local-only") {
			t.Fatalf("unexpected decision for %q: %+v", model, dec)
		}
	}

	// :local-only composing onto an EXPOSED non-local variant must fail closed at
	// the privacy layer (not at the modifier check).
	if _, err := rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: "aggregator/google/gemini-2.5-pro:free:local-only"}); !errors.Is(err, ErrLocalOnlyViolation) {
		t.Fatalf("expected ErrLocalOnlyViolation for non-local variant :local-only, got err=%v", err)
	}

	// A ":suffix" ID that no provider lists and nothing references still fails closed.
	for _, bad := range []string{
		"aggregator/google/gemini-2.5-pro:nitro",
		"aggregator/nope/nope:whatever:local-only",
	} {
		dec, err := rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: bad})
		if !errors.Is(err, config.ErrUnknownModifier) {
			t.Fatalf("PRIVACY LEAK: %q expected ErrUnknownModifier, got dec=%+v err=%v", bad, dec, err)
		}
	}
}

func TestVirtualModelRoutesToVariantTarget(t *testing.T) {
	rawYAML := `
version: 2
providers:
  aggregator:
    endpoint:
      dialects: [openai]
      base_url: https://aggregator.example.com
    local: false
virtual_keys:
  k1: { name: k1, key: s1 }
virtual_providers:
  virtual:
    models:
      tiered:
        type: simple
        route:
          target: aggregator/google/gemini-2.5-pro:free
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, _ := catalog.New(cfg, nil)
	// Route-referenced variant: tracked by the catalog but NOT exposed downstream.
	cat.SetModelHealthForTest("aggregator/google/gemini-2.5-pro:free", catalog.StatusHealthy, nil)
	rt, err := New(cfg, cat, &stubClassifier{returnClass: "x"})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	key := cfg.VirtualKeys["k1"].Key
	dec, err := rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: "virtual/tiered"})
	if err != nil {
		t.Fatalf("route virtual targeting a variant: %v", err)
	}
	if len(dec.Candidates) == 0 || dec.Candidates[0].CanonicalID != "aggregator/google/gemini-2.5-pro:free" || dec.Candidates[0].UpstreamModel != "google/gemini-2.5-pro:free" {
		t.Fatalf("unexpected virtual->variant decision: %+v", dec.Candidates)
	}

	// The variant itself is not requestable directly while unexposed.
	if _, err := rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: "aggregator/google/gemini-2.5-pro:free"}); !errors.Is(err, config.ErrUnknownModifier) {
		t.Fatalf("expected unexposed variant to fail closed when requested directly, got err=%v", err)
	}
}

func TestLazyComplexVirtualFallbackResolution(t *testing.T) {
	rawYAML := `
version: 2
providers:
  local:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: http://127.0.0.1:8081
    local: true
virtual_keys:
  k1: { name: k1, key: s1 }
virtual_providers:
  virtual:
    models:
      inner:
        type: complex
        response_model_mode: upstream
        classifier: { target: local/clf }
        catch_all: { target: local/inner-ca }
        classes:
          - name: ia
            signals: ["a"]
            examples: ["a"]
            route: { target: local/inner-a }
          - name: ib
            signals: ["b"]
            examples: ["b"]
            route: { target: local/inner-b }
      outer:
        type: complex
        response_model_mode: requested
        classifier: { target: local/clf }
        catch_all: { target: local/outer-ca }
        classes:
          - name: fast
            signals: ["fast"]
            examples: ["hi"]
            route:
              target: local/small
              fallbacks:
                - target: virtual/inner
                  weight: 100
          - name: slow
            signals: ["slow"]
            examples: ["deep"]
            route: { target: local/large }
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, _ := catalog.New(cfg, nil)
	for _, m := range []string{"local/clf", "local/small", "local/large", "local/outer-ca", "local/inner-ca", "local/inner-a", "local/inner-b"} {
		cat.SetModelHealthForTest(m, catalog.StatusHealthy, nil)
	}

	clf := &stubClassifier{
		fn: func(_ ResolvedTarget, _ bool, classes []config.ClassConfig) (string, error) {
			return classes[0].Name, nil
		},
	}
	rt, err := New(cfg, cat, clf)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	req := Request{VirtualKeySecret: "s1", RequestedModel: "virtual/outer"}
	dec, err := rt.Route(context.Background(), req)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}

	// Primary is healthy -> inner fallback VM classifier MUST NOT have been invoked!
	if clf.called != 1 {
		t.Fatalf("expected exactly 1 classifier call (lazy fallback), got %d", clf.called)
	}
	if len(dec.VirtualPath) != 1 || dec.VirtualPath[0] != "virtual/outer" {
		t.Fatalf("expected VirtualPath=[virtual/outer], got %v", dec.VirtualPath)
	}
	if dec.ResponseModelMode != "requested" {
		t.Fatalf("expected outer response_model_mode=requested preserved, got %q", dec.ResponseModelMode)
	}
	if len(dec.Plan) != 2 || dec.Plan[0].Target == nil || dec.Plan[0].Target.CanonicalID != "local/small" || dec.Plan[1].Deferred == nil || dec.Plan[1].Deferred.TargetID != "virtual/inner" {
		t.Fatalf("unexpected plan: %+v", dec.Plan)
	}

	// Only when the proxy falls through to the deferred fallback does inner classify run!
	steps, err := rt.ResolveDeferred(context.Background(), req, dec, dec.Plan[1].Deferred)
	if err != nil {
		t.Fatalf("ResolveDeferred: %v", err)
	}
	if clf.called != 2 {
		t.Fatalf("expected 2nd classifier call on lazy fallback expansion, got %d", clf.called)
	}
	if len(steps) == 0 || steps[0].Target == nil || steps[0].Target.CanonicalID != "local/inner-a" {
		t.Fatalf("expected local/inner-a from deferred fallback, got %+v", steps)
	}
}

func TestClassifierErrorSanitizedAndFallbackCandidatesTried(t *testing.T) {
	rawYAML := `
version: 2
providers:
  local:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: http://127.0.0.1:8081
    local: true
virtual_keys:
  k1: { name: k1, key: s1 }
virtual_providers:
  virtual:
    models:
      cx:
        type: complex
        classifier:
          target: local/clf-1
          fallbacks:
            - target: local/clf-2
              weight: 100
        catch_all: { target: local/ca }
        classes:
          - name: a
            signals: ["a"]
            examples: ["a"]
            route: { target: local/a }
          - name: b
            signals: ["b"]
            examples: ["b"]
            route: { target: local/b }
`
	cfg, _ := config.Load([]byte(rawYAML), config.LoadOptions{})
	cat, _ := catalog.New(cfg, nil)
	for _, m := range []string{"local/clf-1", "local/clf-2", "local/ca", "local/a", "local/b"} {
		cat.SetModelHealthForTest(m, catalog.StatusHealthy, nil)
	}

	// 1. Primary classifier fails, fallback classifier clf-2 succeeds!
	clfFallback := &stubClassifier{
		fn: func(target ResolvedTarget, _ bool, _ []config.ClassConfig) (string, error) {
			if target.CanonicalID == "local/clf-1" {
				return "", errors.New("classifier HTTP 500: db password=hunter2 at 10.0.0.5")
			}
			return "b", nil
		},
	}
	rt, _ := New(cfg, cat, clfFallback)
	dec, err := rt.Route(context.Background(), Request{VirtualKeySecret: "s1", RequestedModel: "virtual/cx"})
	if err != nil {
		t.Fatalf("expected fallback classifier to succeed, got %v", err)
	}
	if clfFallback.called != 2 || dec.Candidates[0].CanonicalID != "local/b" {
		t.Fatalf("expected clf-2 fallback -> local/b, got calls=%d cands=%+v", clfFallback.called, dec.Candidates)
	}

	// 2. Both classifiers fail -> catch_all used, X-Marv-Route has fixed `class=error` with NO secret/URL leak!
	clfBothFail := &stubClassifier{
		returnErr: errors.New("classifier HTTP 500: internal: db password=hunter2 at http://10.0.0.5:8080"),
	}
	rt2, _ := New(cfg, cat, clfBothFail)
	dec2, err := rt2.Route(context.Background(), Request{VirtualKeySecret: "s1", RequestedModel: "virtual/cx"})
	if err != nil {
		t.Fatalf("expected catch_all recovery on classifier error, got %v", err)
	}
	hdr := dec2.FormatRouteHeader()
	if strings.Contains(hdr, "hunter2") || strings.Contains(hdr, "10.0.0.5") {
		t.Fatalf("INFO LEAK in X-Marv-Route header: %q", hdr)
	}
	if dec2.ClassifierChoice != "error" || !strings.Contains(hdr, "class=error") {
		t.Fatalf("expected fixed class=error in decision/header, got choice=%q hdr=%q", dec2.ClassifierChoice, hdr)
	}
	if !strings.Contains(dec2.ClassifierError, "hunter2") {
		t.Fatalf("expected diagnostic detail preserved in log-only ClassifierError, got %q", dec2.ClassifierError)
	}

	// 3. HTTPClassifier pre-egress guard rejects non-local target when localOnly=true!
	httpClf := NewHTTPClassifier(cat, 0)
	_, err = httpClf.Classify(context.Background(), ResolvedTarget{
		CanonicalID: "cloud/clf",
		Local:       false,
		ProviderCfg: &config.ProviderConfig{Local: false, Endpoint: config.ProviderEndpoint{BaseURL: "http://127.0.0.1:1"}},
	}, true, "secret", cfg.VirtualProviders["virtual"].Models["cx"].Classes)
	if !errors.Is(err, ErrLocalOnlyViolation) {
		t.Fatalf("expected HTTPClassifier pre-egress ErrLocalOnlyViolation, got %v", err)
	}
}

func TestLocalFallbackPriorityAndDeduplication(t *testing.T) {
	rawYAML := `
version: 2
providers:
  local:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: http://127.0.0.1:8081
    local: true
virtual_keys:
  k1: { name: k1, key: s1 }
virtual_providers:
  virtual:
    models:
      m:
        type: simple
        route:
          target: local/primary
          local_fallback: local/fb-priority
          fallbacks:
            - target: local/fb-other
              weight: 50
            - target: local/fb-priority
              weight: 50
`
	cfg, _ := config.Load([]byte(rawYAML), config.LoadOptions{})
	cat, _ := catalog.New(cfg, nil)
	for _, m := range []string{"local/primary", "local/fb-priority", "local/fb-other"} {
		cat.SetModelHealthForTest(m, catalog.StatusHealthy, nil)
	}
	rt, _ := New(cfg, cat, nil)
	// Force weightedOrder to always pick index 0 (which would put fb-other before fb-priority if shuffled).
	rt.randFloat = func() float64 { return 0.0 }

	dec, err := rt.Route(context.Background(), Request{VirtualKeySecret: "s1", RequestedModel: "virtual/m:local-only"})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if len(dec.Candidates) != 3 {
		t.Fatalf("expected 3 deduplicated candidates, got %d: %+v", len(dec.Candidates), dec.Candidates)
	}
	if dec.Candidates[0].CanonicalID != "local/primary" || dec.Candidates[1].CanonicalID != "local/fb-priority" || dec.Candidates[2].CanonicalID != "local/fb-other" {
		t.Fatalf("expected local_fallback strictly first after primary with no duplicates, got %+v", dec.Candidates)
	}
}

func TestLocalOnlyFailClosedMatrix(t *testing.T) {
	clf := &stubClassifier{returnClass: "heavy"}
	rt, _, cfg := loadTestRouter(t, "configs/testdata/valid-local-only-privacy.yaml", clf)

	normalKey := cfg.VirtualKeys["normal-user"].Key
	strictKey := cfg.VirtualKeys["strict-local-user"].Key

	dec, err := rt.Route(context.Background(), Request{VirtualKeySecret: normalKey, RequestedModel: "virtual/cloud-with-local-fallback:local-only"})
	if err != nil || len(dec.Candidates) != 1 || dec.Candidates[0].CanonicalID != "local-box/small-8b" {
		t.Fatalf("expected local_fallback promotion, got dec=%+v err=%v", dec, err)
	}

	_, err = rt.Route(context.Background(), Request{VirtualKeySecret: normalKey, RequestedModel: "virtual/cloud-only-no-fallback:local-only"})
	if !errors.Is(err, ErrLocalOnlyViolation) {
		t.Fatalf("expected ErrLocalOnlyViolation for cloud-only model, got %v", err)
	}

	_, err = rt.Route(context.Background(), Request{VirtualKeySecret: strictKey, RequestedModel: "virtual/cloud-only-no-fallback"})
	if !errors.Is(err, ErrLocalOnlyViolation) {
		t.Fatalf("expected ErrLocalOnlyViolation for force_local_only key, got %v", err)
	}

	dec, err = rt.Route(context.Background(), Request{VirtualKeySecret: strictKey, RequestedModel: "virtual/hybrid-complex"})
	if err != nil {
		t.Fatalf("expected hybrid-complex to succeed locally, got %v", err)
	}
	if dec.ClassifierModel != "local-box/small-8b" || dec.Candidates[0].CanonicalID != "local-box/medium-27b" {
		t.Fatalf("unexpected local hybrid-complex decision: %+v %+v", dec, dec.Candidates)
	}
}

func TestPreClassificationPruningAndCatchAllSemantics(t *testing.T) {
	clf := &stubClassifier{}
	rt, cat, cfg := loadTestRouter(t, "configs/testdata/valid-pruning-and-fallback.yaml", clf)
	key := cfg.VirtualKeys["tester"].Key

	clf.called = 0
	clf.returnClass = "vision-local"
	dec, err := rt.Route(context.Background(), Request{
		VirtualKeySecret: key,
		RequestedModel:   "virtual/pruning-lab",
		Capabilities:     catalog.RequestCapabilities{HasImages: true, EstimatedInputTokens: 2000},
	})
	if err != nil {
		t.Fatalf("scenario A failed: %v", err)
	}
	if clf.called != 1 || len(clf.lastClasses) != 1 || clf.lastClasses[0] != "vision-local" {
		t.Fatalf("expected 2-way classify with [vision-local], got called=%d classes=%v", clf.called, clf.lastClasses)
	}
	if dec.Candidates[0].CanonicalID != "local/vision-32k" {
		t.Fatalf("expected local/vision-32k, got %+v", dec.Candidates)
	}
	// Verify pruned classes are attributed to virtual/pruning-lab.
	if len(dec.PrunedClasses) != 2 || dec.PrunedClasses[0].VirtualModel != "virtual/pruning-lab" {
		t.Fatalf("expected per-VM PrunedClasses attribution, got %+v", dec.PrunedClasses)
	}

	clf.called = 0
	dec, err = rt.Route(context.Background(), Request{
		VirtualKeySecret: key,
		RequestedModel:   "virtual/pruning-lab",
		Capabilities:     catalog.RequestCapabilities{EstimatedInputTokens: 100000},
	})
	if err != nil {
		t.Fatalf("scenario B failed: %v", err)
	}
	if clf.called != 0 || !dec.UsedCatchAll || dec.Candidates[0].CanonicalID != "local/catchall-32k-text" {
		t.Fatalf("expected skip classifier -> catch_all without capability block, got called=%d dec=%+v cands=%+v", clf.called, dec, dec.Candidates)
	}

	cat.SetModelHealthForTest("local/mid-64k-tools", catalog.StatusUnhealthy, nil)
	cat.SetModelHealthForTest("local/vision-32k", catalog.StatusUnhealthy, nil)
	clf.called = 0
	clf.returnClass = "vision-local"
	dec, err = rt.Route(context.Background(), Request{
		VirtualKeySecret: key,
		RequestedModel:   "virtual/pruning-lab",
		Capabilities:     catalog.RequestCapabilities{HasTools: true, EstimatedInputTokens: 5000},
	})
	if err != nil {
		t.Fatalf("scenario C failed: %v", err)
	}
	if clf.called != 1 || len(clf.lastClasses) != 1 || clf.lastClasses[0] != "vision-local" {
		t.Fatalf("expected only vision-local to survive (tools-text dead-end pruned), got classes=%v pruned=%v", clf.lastClasses, dec.PrunedClasses)
	}
	if dec.Candidates[0].CanonicalID != "cloud/claude-200k-vision" {
		t.Fatalf("expected fallback to cloud/claude-200k-vision, got %+v", dec.Candidates)
	}

	// Direct real model capability rejection returns typed ErrCapabilityMismatch (400 in proxy).
	_, err = rt.Route(context.Background(), Request{
		VirtualKeySecret: key,
		RequestedModel:   "local/tiny-16k",
		Capabilities:     catalog.RequestCapabilities{HasImages: true},
	})
	if !errors.Is(err, ErrCapabilityMismatch) {
		t.Fatalf("expected ErrCapabilityMismatch on direct real model, got %v", err)
	}
}

type slowClassifier struct {
	delay  time.Duration
	called int
}

func (s *slowClassifier) Classify(ctx context.Context, _ ResolvedTarget, _ bool, _ string, _ []config.ClassConfig) (string, error) {
	s.called++
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(s.delay):
		return "", errors.New("classifier failed")
	}
}

func TestClassifierSharedTimeoutBudgetAndCELWarnResetOnSwap(t *testing.T) {
	rawYAML := `
version: 2
server:
  allow_anonymous: true
  timeouts:
    classifier: 120ms
providers:
  local:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: http://127.0.0.1:8081
    local: true
routing:
  rules:
    - name: hdr-rule
      when: 'headers["x-missing"] == "yes"'
      target: local/a
virtual_providers:
  virtual:
    models:
      cx:
        type: complex
        classifier:
          target: local/clf-1
          fallbacks:
            - target: local/clf-2
              weight: 50
            - target: local/clf-3
              weight: 50
        catch_all: { target: local/ca }
        classes:
          - name: a
            signals: ["a"]
            examples: ["a"]
            route: { target: local/a }
          - name: b
            signals: ["b"]
            examples: ["b"]
            route: { target: local/b }
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, _ := catalog.New(cfg, nil)
	for _, m := range []string{"local/clf-1", "local/clf-2", "local/clf-3", "local/ca", "local/a", "local/b"} {
		cat.SetModelHealthForTest(m, catalog.StatusHealthy, nil)
	}

	// 1. Shared classifier timeout budget: 3 candidates each taking 90ms MUST stop at ~120ms, not 270ms!
	clf := &slowClassifier{delay: 90 * time.Millisecond}
	rt, _ := New(cfg, cat, clf)
	start := time.Now()
	dec, err := rt.Route(context.Background(), Request{RequestedModel: "virtual/cx"})
	elapsed := time.Since(start)
	if err != nil || !dec.UsedCatchAll {
		t.Fatalf("expected catch_all after shared classifier timeout, got dec=%+v err=%v", dec, err)
	}
	if elapsed > 220*time.Millisecond {
		t.Fatalf("expected shared classifier timeout budget (~120ms), took %s (calls=%d)", elapsed, clf.called)
	}

	// 2. celWarned lives on Snapshot, so SwapConfig gets a fresh map.
	snap1 := rt.Snapshot()
	if _, ok := snap1.celWarned.Load("0:hdr-rule"); !ok {
		t.Fatalf("expected CEL eval error recorded on snap1")
	}
	if err := rt.SwapConfig(cfg); err != nil {
		t.Fatalf("SwapConfig: %v", err)
	}
	snap2 := rt.Snapshot()
	if _, ok := snap2.celWarned.Load("0:hdr-rule"); ok {
		t.Fatalf("expected fresh celWarned map after SwapConfig")
	}
}

func TestSnapshotVirtualModelLocalCapable(t *testing.T) {
	var nilSnap *Snapshot
	if nilSnap.VirtualModelLocalCapable("virtual/a") {
		t.Fatalf("nil snapshot must return false")
	}

	providers := map[string]*config.ProviderConfig{
		"local": {Endpoint: config.ProviderEndpoint{Engine: config.EngineLlamaCpp, Dialects: []string{"openai"}, BaseURL: "http://127.0.0.1:8081"}, Local: true},
		"cloud": {Endpoint: config.ProviderEndpoint{Dialects: []string{"openai"}, BaseURL: "https://api.openai.com"}, Local: false},
	}

	makeSnap := func(maxDepth int, vms map[string]*config.VirtualModel) *Snapshot {
		return &Snapshot{
			Cfg: &config.Config{
				Server:    config.ServerConfig{MaxNestingDepth: maxDepth},
				Providers: providers,
			},
			VirtualModels: vms,
		}
	}

	snap := makeSnap(2, map[string]*config.VirtualModel{
		"v/local-primary": {
			Type:  "simple",
			Route: &config.RouteSpec{Target: "local/m1"},
		},
		"v/cloud-with-local-fb": {
			Type:  "simple",
			Route: &config.RouteSpec{Target: "cloud/m1", LocalFallback: "local/m1"},
		},
		"v/cloud-only": {
			Type:  "simple",
			Route: &config.RouteSpec{Target: "cloud/m1"},
		},
		"v/cx-local": {
			Type:       "complex",
			Classifier: &config.RouteSpec{Target: "cloud/clf", LocalFallback: "local/clf"},
			CatchAll:   &config.RouteSpec{Target: "cloud/ca"},
			Classes: []config.ClassConfig{
				{Name: "a", Route: &config.RouteSpec{Target: "local/a"}},
			},
		},
		"v/cx-cloud-clf": {
			Type:       "complex",
			Classifier: &config.RouteSpec{Target: "cloud/clf"},
			CatchAll:   &config.RouteSpec{Target: "local/ca"},
		},
		"v/cx-no-local-body": {
			Type:       "complex",
			Classifier: &config.RouteSpec{Target: "local/clf"},
			CatchAll:   &config.RouteSpec{Target: "cloud/ca"},
			Classes: []config.ClassConfig{
				{Name: "a", Route: &config.RouteSpec{Target: "cloud/a"}},
			},
		},
		// Depth chain: depth 0 (root) -> depth 1 (mid) -> depth 2 (leaf) -> depth 3 (deep-leaf)
		"v/leaf": {
			Type:       "complex",
			Classifier: &config.RouteSpec{Target: "local/clf"},
			CatchAll:   &config.RouteSpec{Target: "local/ca"},
		},
		"v/mid": {
			Type:       "complex",
			Classifier: &config.RouteSpec{Target: "local/clf"},
			CatchAll:   &config.RouteSpec{Target: "v/leaf"},
		},
		"v/root-ok": {
			Type:       "complex",
			Classifier: &config.RouteSpec{Target: "local/clf"},
			CatchAll:   &config.RouteSpec{Target: "v/mid"},
		},
		"v/too-deep": {
			Type:       "complex",
			Classifier: &config.RouteSpec{Target: "local/clf"},
			CatchAll:   &config.RouteSpec{Target: "v/root-ok"},
		},
		// Cycle must terminate and return false.
		"v/cyc-a": {Type: "simple", Route: &config.RouteSpec{Target: "v/cyc-b"}},
		"v/cyc-b": {Type: "simple", Route: &config.RouteSpec{Target: "v/cyc-a"}},
	})

	cases := []struct {
		id   string
		want bool
	}{
		{"v/unknown", false},
		{"v/local-primary", true},
		{"v/cloud-with-local-fb", true},
		{"v/cloud-only", false},
		{"v/cx-local", true},
		{"v/cx-cloud-clf", false},
		{"v/cx-no-local-body", false},
		{"v/root-ok", true},   // root(0) -> mid(1) -> leaf(2) <= MaxNestingDepth(2)
		{"v/too-deep", false}, // too-deep(0) -> root(1) -> mid(2) -> leaf(3) > MaxNestingDepth(2)
		{"v/cyc-a", false},
	}
	for _, tc := range cases {
		if got := snap.VirtualModelLocalCapable(tc.id); got != tc.want {
			t.Errorf("VirtualModelLocalCapable(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}
}
