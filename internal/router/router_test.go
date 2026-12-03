package router

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
)

type stubClassifier struct {
	called        int
	lastTarget    string
	lastClasses   []string
	returnClass   string
	returnErr     error
}

func (s *stubClassifier) Classify(_ context.Context, target ResolvedTarget, _ string, classes []config.ClassConfig) (string, error) {
	s.called++
	s.lastTarget = target.CanonicalID
	s.lastClasses = make([]string, len(classes))
	for i, c := range classes {
		s.lastClasses[i] = c.Name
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
	// Mark all referenced/configured models healthy by default for routing unit tests.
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
	// Also expose a passed-through Anthropic model.
	cat.SetModelHealthForTest("anthropic/claude-sonnet-5-5", catalog.StatusHealthy, nil)

	key := cfg.VirtualKeys["mike"].Key

	// 1. Rule 1: matches `system-1` -> virtual/system-1 -> typesafe/jev-latest.
	dec, err := rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: "system-1"})
	if err != nil {
		t.Fatalf("route system-1: %v", err)
	}
	if dec.MatchedRule != "route-system-1" || dec.Candidates[0].CanonicalID != "typesafe/jev-latest" {
		t.Fatalf("unexpected system-1 decision: %+v %+v", dec, dec.Candidates)
	}

	// 2. Known passed-through model must NOT be hijacked by routing.catch_all!
	dec, err = rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: "anthropic/claude-sonnet-5-5"})
	if err != nil {
		t.Fatalf("route direct anthropic: %v", err)
	}
	if dec.UsedTopCatchAll || dec.Candidates[0].CanonicalID != "anthropic/claude-sonnet-5-5" {
		t.Fatalf("direct model hijacked by catch-all: %+v", dec)
	}

	// 3. Unknown model string -> routing.catch_all -> virtual/coder -> classifier picks "large" -> strata[yoshi]/qwen3.8-flash-next.
	dec, err = rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: "auto"})
	if err != nil {
		t.Fatalf("route auto: %v", err)
	}
	if !dec.UsedTopCatchAll || dec.ClassifierModel != "typesafe/jev-latest" || dec.Candidates[0].CanonicalID != "strata[yoshi]/qwen3.8-flash-next" {
		t.Fatalf("unexpected auto decision: %+v %+v", dec, dec.Candidates)
	}

	// 4. `virtual/coder:local-only` -> promotes local_fallback classifier (`llamacpp[iapetus]/ternary-bonsai-2.5-27b`)
	//    AND strips OpenRouter cloud fallback from large class!
	clf.called = 0
	dec, err = rt.Route(context.Background(), Request{VirtualKeySecret: key, RequestedModel: "virtual/coder:local-only"})
	if err != nil {
		t.Fatalf("route virtual/coder:local-only: %v", err)
	}
	if dec.ClassifierModel != "llamacpp[iapetus]/ternary-bonsai-2.5-27b" {
		t.Fatalf("expected local_fallback classifier, got %q", dec.ClassifierModel)
	}
	if len(dec.Candidates) != 1 || !dec.Candidates[0].Local || dec.Candidates[0].CanonicalID != "strata[yoshi]/qwen3.8-flash-next" {
		t.Fatalf("expected only local candidate under :local-only, got %+v", dec.Candidates)
	}
}

func TestLocalOnlyFailClosedMatrix(t *testing.T) {
	clf := &stubClassifier{returnClass: "heavy"}
	rt, _, cfg := loadTestRouter(t, "configs/testdata/valid-local-only-privacy.yaml", clf)

	normalKey := cfg.VirtualKeys["normal-user"].Key
	strictKey := cfg.VirtualKeys["strict-local-user"].Key

	// 1. cloud-with-local-fallback:local-only -> promotes local-box/small-8b.
	dec, err := rt.Route(context.Background(), Request{VirtualKeySecret: normalKey, RequestedModel: "virtual/cloud-with-local-fallback:local-only"})
	if err != nil || len(dec.Candidates) != 1 || dec.Candidates[0].CanonicalID != "local-box/small-8b" {
		t.Fatalf("expected local_fallback promotion, got dec=%+v err=%v", dec, err)
	}

	// 2. cloud-only-no-fallback:local-only -> MUST fail closed!
	_, err = rt.Route(context.Background(), Request{VirtualKeySecret: normalKey, RequestedModel: "virtual/cloud-only-no-fallback:local-only"})
	if !errors.Is(err, ErrLocalOnlyViolation) {
		t.Fatalf("expected ErrLocalOnlyViolation for cloud-only model, got %v", err)
	}

	// 3. Virtual key with force_local_only: true enforces local-only even WITHOUT `:local-only` suffix!
	_, err = rt.Route(context.Background(), Request{VirtualKeySecret: strictKey, RequestedModel: "virtual/cloud-only-no-fallback"})
	if !errors.Is(err, ErrLocalOnlyViolation) {
		t.Fatalf("expected ErrLocalOnlyViolation for force_local_only key, got %v", err)
	}

	// 4. hybrid-complex with force_local_only key -> promotes local classifier AND local_fallback on `heavy` class.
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

	// Scenario A: Image request prunes `small-text` & `tools-text` (vision=false), leaving 1 class (`vision-local`).
	// Spec v0.3: ALWAYS 2-way classify (sole class vs bail_out)!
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

	// Scenario B: Huge 100k-token prompt prunes ALL 3 classes -> 0 surviving -> skip classifier -> catch_all
	// WITHOUT capability-checking catch_all (`local/catchall-32k-text` is forwarded as-is!).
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

	// Scenario C: Dead-end prevention!
	// `tools-text` has primary `local/mid-64k-tools` (unhealthy) and fallback `local/tiny-16k` (tools=false, healthy).
	// A tool-calling request must prune `tools-text` because its ONLY healthy fallback lacks `tools`!
	// Meanwhile `vision-local` has primary `local/vision-32k` (unhealthy) and fallback `cloud/claude-200k-vision` (tools=true, healthy),
	// so `vision-local` SURVIVES health+capability pruning and falls back to `cloud/claude-200k-vision`!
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
}
