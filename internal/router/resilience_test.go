package router

import (
	"context"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
)

func TestStickySessionsPrivacyIsolationAndGracefulEscalation(t *testing.T) {
	clf := &stubClassifier{returnClass: "small-text"}
	rt, _, cfg := loadTestRouter(t, "configs/testdata/valid-pruning-and-fallback.yaml", clf)
	// Enable sessions for this test.
	cfg.Sessions.Enabled = true
	cfg.Sessions.EscalationPolicy = "high_water_mark"
	if err := rt.SwapConfig(cfg); err != nil {
		t.Fatalf("swap config: %v", err)
	}
	key := cfg.VirtualKeys["tester"].Key

	// Turn 1: classifies as `small-text` -> pins `local/tiny-16k`.
	dec1, err := rt.Route(context.Background(), Request{
		VirtualKeySecret: key,
		RequestedModel:   "virtual/pruning-lab",
		SessionID:        "sess-1",
		Capabilities:     catalog.RequestCapabilities{EstimatedInputTokens: 500},
	})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if clf.called != 1 || dec1.Candidates[0].CanonicalID != "local/tiny-16k" {
		t.Fatalf("expected turn 1 classified to local/tiny-16k, got called=%d cands=%+v", clf.called, dec1.Candidates)
	}

	// Turn 2 (small prompt, same session): MUST hit sticky cache and skip classifier!
	dec2, err := rt.Route(context.Background(), Request{
		VirtualKeySecret: key,
		RequestedModel:   "virtual/pruning-lab",
		SessionID:        "sess-1",
		Capabilities:     catalog.RequestCapabilities{EstimatedInputTokens: 1000},
	})
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if !dec2.SessionHit || clf.called != 1 || dec2.Candidates[0].CanonicalID != "local/tiny-16k" {
		t.Fatalf("expected sticky hit skipping classifier, got hit=%v called=%d cands=%+v", dec2.SessionHit, clf.called, dec2.Candidates)
	}

	// Turn 3: Prompt grows to 20k tokens (> 14k max_input_tokens on local/tiny-16k) ->
	// MUST gracefully escalate (break pin, re-classify, and pin higher class `tools-text`)!
	clf.returnClass = "tools-text"
	dec3, err := rt.Route(context.Background(), Request{
		VirtualKeySecret: key,
		RequestedModel:   "virtual/pruning-lab",
		SessionID:        "sess-1",
		Capabilities:     catalog.RequestCapabilities{EstimatedInputTokens: 20000},
	})
	if err != nil {
		t.Fatalf("turn 3: %v", err)
	}
	if !dec3.SessionEscalated || clf.called != 2 || dec3.Candidates[0].CanonicalID != "local/mid-64k-tools" {
		t.Fatalf("expected escalation to local/mid-64k-tools, got esc=%v called=%d cands=%+v", dec3.SessionEscalated, clf.called, dec3.Candidates)
	}

	// Turn 4: Image arrives -> `local/mid-64k-tools` has vision=false -> escalates to `vision-local`!
	// Also verifies high_water_mark prevented downgrading back to index 0 (`small-text`).
	clf.returnClass = "vision-local"
	dec4, err := rt.Route(context.Background(), Request{
		VirtualKeySecret: key,
		RequestedModel:   "virtual/pruning-lab",
		SessionID:        "sess-1",
		Capabilities:     catalog.RequestCapabilities{HasImages: true, EstimatedInputTokens: 2000},
	})
	if err != nil {
		t.Fatalf("turn 4: %v", err)
	}
	if !dec4.SessionEscalated || dec4.Candidates[0].CanonicalID != "local/vision-32k" {
		t.Fatalf("expected vision escalation to local/vision-32k, got esc=%v cands=%+v", dec4.SessionEscalated, dec4.Candidates)
	}
}

func TestStickySessionLocalOnlyNeverLeaksCloudPin(t *testing.T) {
	clf := &stubClassifier{returnClass: "heavy"}
	rt, _, cfg := loadTestRouter(t, "configs/testdata/valid-local-only-privacy.yaml", clf)
	cfg.Sessions.Enabled = true
	_ = rt.SwapConfig(cfg)
	key := cfg.VirtualKeys["normal-user"].Key

	// Turn 1: normal request pins cloud-openai/gpt-5 under session "s-priv".
	dec1, err := rt.Route(context.Background(), Request{
		VirtualKeySecret: key,
		RequestedModel:   "virtual/hybrid-complex",
		SessionID:        "s-priv",
	})
	if err != nil || dec1.Candidates[0].CanonicalID != "cloud-openai/gpt-5" {
		t.Fatalf("expected turn 1 cloud pin, got dec=%+v err=%v", dec1, err)
	}

	// Turn 2: same session switches to `:local-only` -> MUST NOT reuse cloud pin!
	dec2, err := rt.Route(context.Background(), Request{
		VirtualKeySecret: key,
		RequestedModel:   "virtual/hybrid-complex:local-only",
		SessionID:        "s-priv",
	})
	if err != nil || !dec2.Candidates[0].Local || dec2.Candidates[0].CanonicalID != "local-box/medium-27b" {
		t.Fatalf("PRIVACY BUG: :local-only must isolate session key and route locally, got dec=%+v err=%v", dec2, err)
	}
}

func TestCircuitBreakerErrorsTTFTHalfOpenAndDrain(t *testing.T) {
	now := time.Now()
	cb := NewCircuitBreaker(config.CircuitBreakersConfig{
		Default: config.CircuitBreakerPolicy{
			TTFTThreshold:     config.Duration{Duration: 2 * time.Second},
			ConsecutiveErrors: 2,
			Cooldown:          config.Duration{Duration: 30 * time.Second},
		},
	}, nil)
	cb.now = func() time.Time { return now }
	pCfg := &config.ProviderConfig{Local: true, GPUPool: "gpu-0"}

	// 1. Two consecutive errors trip the breaker Open across the shared GPU pool.
	cb.Release("p1/m1", "p1", pCfg, 0, 500, true, "503")
	if ok, _ := cb.Allow("p1/m1", "p1", pCfg); !ok {
		t.Fatalf("expected closed after 1 error")
	}
	cb.Release("p1/m1", "p1", pCfg, 0, 500, true, "503")
	if ok, _ := cb.Allow("p1/m1", "p1", pCfg); ok {
		t.Fatalf("expected breaker OPEN after 2 consecutive errors")
	}
	// Another model on the SAME shared GPU pool must also see the pool breaker open!
	if ok, _ := cb.Allow("p1/m2", "p1", pCfg); ok {
		t.Fatalf("expected shared gpu-0 pool breaker to protect p1/m2 as well")
	}

	// 2. Advance past cooldown -> Half-Open allows ONLY ONE canary request!
	now = now.Add(31 * time.Second)
	if ok, reason := cb.Acquire("p1/m1", "p1", pCfg); !ok {
		t.Fatalf("expected first half-open canary allowed, got %s", reason)
	}
	if ok, _ := cb.Acquire("p1/m1", "p1", pCfg); ok {
		t.Fatalf("expected second concurrent request blocked while half-open canary in flight")
	}
	// Canary succeeds -> breaker closes!
	cb.Release("p1/m1", "p1", pCfg, 100*time.Millisecond, 500, false, "")
	if ok, reason := cb.Allow("p1/m1", "p1", pCfg); !ok {
		t.Fatalf("expected breaker closed after canary success, got %s", reason)
	}

	// 3. Slow TTFT on >16k long-context prefill must NOT trip breaker!
	cb.Release("p1/m1", "p1", pCfg, 10*time.Second, 32000, false, "")
	cb.Release("p1/m1", "p1", pCfg, 10*time.Second, 32000, false, "")
	if ok, reason := cb.Allow("p1/m1", "p1", pCfg); !ok {
		t.Fatalf("expected long-context prefill exempt from raw TTFT trips, got %s", reason)
	}

	// 4. Slow TTFT on small prompts DOES trip breaker!
	cb.Release("p1/m1", "p1", pCfg, 3*time.Second, 500, false, "")
	cb.Release("p1/m1", "p1", pCfg, 3*time.Second, 500, false, "")
	if ok, _ := cb.Allow("p1/m1", "p1", pCfg); ok {
		t.Fatalf("expected breaker open after repeated slow TTFT on small prompts")
	}

	// 5. TTL-bounded drain works and auto-expires.
	now = now.Add(40 * time.Second)
	cb.Drain("p1", 10*time.Second, "maintenance")
	if ok, _ := cb.Allow("p1/m1", "p1", pCfg); ok {
		t.Fatalf("expected p1 drained")
	}
	now = now.Add(11 * time.Second)
	if ok, reason := cb.Allow("p1/m1", "p1", pCfg); !ok {
		t.Fatalf("expected drain to auto-expire, got %s", reason)
	}
}
