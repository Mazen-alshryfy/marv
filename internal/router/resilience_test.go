package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
)

func TestStickySessionsPrivacyIsolationAndGracefulEscalation(t *testing.T) {
	clf := &stubClassifier{returnClass: "small-text"}
	rt, _, cfg := loadTestRouter(t, "configs/testdata/valid-pruning-and-fallback.yaml", clf)
	cfg.Sessions.Enabled = true
	cfg.Sessions.EscalationPolicy = "high_water_mark"
	if err := rt.SwapConfig(cfg); err != nil {
		t.Fatalf("swap config: %v", err)
	}
	key := cfg.VirtualKeys["tester"].Key

	// Turn 1: classifies as `small-text` -> commits pin to `local/tiny-16k` after dispatch.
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
	rt.CommitSessionPin(dec1, dec1.Candidates[0].CanonicalID)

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
	rt.CommitSessionPin(dec2, dec2.Candidates[0].CanonicalID)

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
	rt.CommitSessionPin(dec3, dec3.Candidates[0].CanonicalID)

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
	rt.CommitSessionPin(dec1, dec1.Candidates[0].CanonicalID)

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

func TestStickyHitPreservesFallbacksRulesRouteUpdatesAndResponseModelMode(t *testing.T) {
	rawYAML := `
version: 1
server:
  allow_anonymous: true
  response_model_mode: requested
sessions:
  enabled: true
providers:
  cloud:
    endpoint:
      dialects: [openai]
      base_url: http://127.0.0.1:1
    local: false
    keys: ["k"]
    passthrough: ["a", "b", "c"]
routing:
  rules:
    - name: vip-override
      scope: all
      when: 'headers["x-tier"] == "vip"'
      target: cloud/c
virtual_providers:
  virtual:
    models:
      s:
        type: simple
        response_model_mode: upstream
        route:
          target: cloud/a
          fallbacks:
            - target: cloud/b
              weight: 100
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, _ := catalog.New(cfg, nil)
	cat.SetModelHealthForTest("cloud/a", catalog.StatusHealthy, nil)
	cat.SetModelHealthForTest("cloud/b", catalog.StatusHealthy, nil)
	cat.SetModelHealthForTest("cloud/c", catalog.StatusHealthy, nil)
	rt, err := New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	// Turn 1: pins cloud/a.
	dec1, err := rt.Route(context.Background(), Request{
		RequestedModel: "virtual/s",
		SessionID:      "sess-sticky",
	})
	if err != nil || len(dec1.Candidates) != 2 || dec1.Candidates[0].CanonicalID != "cloud/a" {
		t.Fatalf("turn 1 unexpected: dec=%+v err=%v", dec1, err)
	}
	rt.CommitSessionPin(dec1, "cloud/a")

	// Turn 2 (sticky hit): MUST keep fallback cloud/b AND VM's response_model_mode="upstream"!
	dec2, err := rt.Route(context.Background(), Request{
		RequestedModel: "virtual/s",
		SessionID:      "sess-sticky",
	})
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if !dec2.SessionHit {
		t.Fatalf("expected sticky hit on turn 2")
	}
	if len(dec2.Candidates) != 2 || dec2.Candidates[0].CanonicalID != "cloud/a" || dec2.Candidates[1].CanonicalID != "cloud/b" {
		t.Fatalf("sticky hit must keep fallback plan [cloud/a cloud/b], got %+v", dec2.Candidates)
	}
	if dec2.ResponseModelMode != "upstream" {
		t.Fatalf("sticky hit must preserve VM response_model_mode='upstream', got %q", dec2.ResponseModelMode)
	}

	// Turn 3 (per-request CEL rule): top-level rule MUST override sticky pin!
	dec3, err := rt.Route(context.Background(), Request{
		RequestedModel: "virtual/s",
		SessionID:      "sess-sticky",
		Headers:        map[string]string{"x-tier": "vip"},
	})
	if err != nil {
		t.Fatalf("turn 3: %v", err)
	}
	if dec3.MatchedRule != "vip-override" || dec3.Candidates[0].CanonicalID != "cloud/c" || dec3.SessionHit {
		t.Fatalf("top-level rule must win over sticky pin, got rule=%q hit=%v cands=%+v", dec3.MatchedRule, dec3.SessionHit, dec3.Candidates)
	}

	// Turn 4 (live route update): moving virtual/s -> cloud/b (no cloud/a) MUST take effect on active session!
	updated := cfg.Clone()
	updated.VirtualProviders["virtual"].Models["s"].Route = &config.RouteSpec{Target: "cloud/b"}
	if err := rt.SwapConfig(updated); err != nil {
		t.Fatalf("swap config: %v", err)
	}
	dec4, err := rt.Route(context.Background(), Request{
		RequestedModel: "virtual/s",
		SessionID:      "sess-sticky",
	})
	if err != nil {
		t.Fatalf("turn 4: %v", err)
	}
	if dec4.Candidates[0].CanonicalID != "cloud/b" || dec4.SessionHit {
		t.Fatalf("live route update must reach active pinned session, got hit=%v cands=%+v", dec4.SessionHit, dec4.Candidates)
	}
}

func TestCircuitBreakerErrorsTTFTHalfOpenAndDrain(t *testing.T) {
	now := time.Now()
	cb := NewCircuitBreaker(config.CircuitBreakersConfig{
		Default: config.CircuitBreakerPolicy{
			TTFTThreshold:     config.Duration{Duration: 2 * time.Second},
			TTFTPer1kTokens:   config.Duration{Duration: 500 * time.Millisecond},
			ConsecutiveErrors: 2,
			Cooldown:          config.Duration{Duration: 30 * time.Second},
		},
	}, nil)
	cb.now = func() time.Time { return now }
	pCfg := &config.ProviderConfig{Local: true, GPUPool: "gpu-0"}

	// 1. Two consecutive transport errors trip the breaker Open across the shared GPU pool.
	cb.Release("p1/m1", "p1", pCfg, 0, 500, OutcomeTransportError, "dial_error")
	if ok, _ := cb.Allow("p1/m1", "p1", pCfg); !ok {
		t.Fatalf("expected closed after 1 error")
	}
	cb.Release("p1/m1", "p1", pCfg, 0, 500, OutcomeTransportError, "dial_error")
	if ok, _ := cb.Allow("p1/m1", "p1", pCfg); ok {
		t.Fatalf("expected breaker OPEN after 2 consecutive transport errors")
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
	cb.Release("p1/m1", "p1", pCfg, 100*time.Millisecond, 500, OutcomeSuccess, "")
	if ok, reason := cb.Allow("p1/m1", "p1", pCfg); !ok {
		t.Fatalf("expected breaker closed after canary success, got %s", reason)
	}

	// 3. Token-normalized TTFT: 32k prompt has budget 2s + 32*500ms = 18s -> 10s TTFT must NOT trip!
	cb.Release("p1/m1", "p1", pCfg, 10*time.Second, 32000, OutcomeSuccess, "")
	cb.Release("p1/m1", "p1", pCfg, 10*time.Second, 32000, OutcomeSuccess, "")
	if ok, reason := cb.Allow("p1/m1", "p1", pCfg); !ok {
		t.Fatalf("expected long-context prefill within token-normalized budget not to trip, got %s", reason)
	}

	// 4. Slow TTFT on small prompts (budget 2s) DOES trip breaker!
	cb.Release("p1/m1", "p1", pCfg, 3*time.Second, 500, OutcomeSuccess, "")
	cb.Release("p1/m1", "p1", pCfg, 3*time.Second, 500, OutcomeSuccess, "")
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

func TestCircuitBreakerTwoPhaseAcquireConcurrentAndCanaryDeadline(t *testing.T) {
	now := time.Now()
	cb := NewCircuitBreaker(config.CircuitBreakersConfig{
		Default: config.CircuitBreakerPolicy{
			ConsecutiveErrors: 1,
			Cooldown:          config.Duration{Duration: 10 * time.Second},
		},
	}, nil)
	cb.now = func() time.Time { return now }
	cb.canaryTTL = 30 * time.Second
	pCfg := &config.ProviderConfig{Local: true}

	// Trip BOTH p/a and p/b (and shared provider:p) open via transport errors.
	cb.Release("p/a", "p", pCfg, 0, 100, OutcomeTransportError, "dial")
	cb.Release("p/b", "p", pCfg, 0, 100, OutcomeTransportError, "dial")

	// Advance past cooldown: p/a acquires provider canary; p/b is rejected by provider canary
	// and MUST NOT strand model:p/b in half_open with halfOpenCanary=true!
	now = now.Add(11 * time.Second)
	if ok, reason := cb.Acquire("p/a", "p", pCfg); !ok {
		t.Fatalf("expected p/a canary allowed, got %s", reason)
	}
	if ok, _ := cb.Acquire("p/b", "p", pCfg); ok {
		t.Fatalf("expected p/b blocked while provider:p canary held by p/a")
	}
	// p/a canary succeeds -> closes model:p/a and provider:p.
	cb.Release("p/a", "p", pCfg, 50*time.Millisecond, 100, OutcomeSuccess, "")

	// p/b MUST NOT be permanently stuck in half_open! It should acquire its own canary and close cleanly.
	if ok, reason := cb.Acquire("p/b", "p", pCfg); !ok {
		t.Fatalf("REGRESSION: model:p/b stranded in half_open after failed Acquire: %s", reason)
	}
	cb.Release("p/b", "p", pCfg, 50*time.Millisecond, 100, OutcomeSuccess, "")
	if ok, reason := cb.Allow("p/b", "p", pCfg); !ok {
		t.Fatalf("expected p/b closed after recovery, got %s", reason)
	}

	// Canary deadline safety: simulate a lost Release; after canaryTTL elapses, scope must recover.
	cb.Release("p/a", "p", pCfg, 0, 100, OutcomeTransportError, "dial")
	now = now.Add(11 * time.Second)
	if ok, _ := cb.Acquire("p/a", "p", pCfg); !ok {
		t.Fatalf("expected canary acquired")
	}
	// Intentionally drop Release -> advance past canaryTTL -> next Acquire must succeed!
	now = now.Add(31 * time.Second)
	if ok, reason := cb.Acquire("p/a", "p", pCfg); !ok {
		t.Fatalf("expected stale canary to expire after canaryTTL, got %s", reason)
	}
	cb.Release("p/a", "p", pCfg, 10*time.Millisecond, 100, OutcomeSuccess, "")

	// Concurrent stress test across two models on one local provider: every scope must end closed.
	cbLive := NewCircuitBreaker(config.CircuitBreakersConfig{
		Default: config.CircuitBreakerPolicy{
			ConsecutiveErrors: 1,
			Cooldown:          config.Duration{Duration: 5 * time.Millisecond},
		},
	}, nil)
	cbLive.Release("p/a", "p", pCfg, 0, 100, OutcomeTransportError, "dial")
	cbLive.Release("p/b", "p", pCfg, 0, 100, OutcomeTransportError, "dial")
	time.Sleep(10 * time.Millisecond)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		model := "p/a"
		if i%2 == 1 {
			model = "p/b"
		}
		wg.Add(1)
		go func(m string) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if ok, _ := cbLive.Acquire(m, "p", pCfg); ok {
					time.Sleep(time.Millisecond)
					cbLive.Release(m, "p", pCfg, 5*time.Millisecond, 100, OutcomeSuccess, "")
				}
			}
		}(model)
	}
	wg.Wait()

	// Do one final Acquire/Release per model in case a model was never selected during contention.
	for _, m := range []string{"p/a", "p/b"} {
		if ok, reason := cbLive.Acquire(m, "p", pCfg); !ok {
			t.Fatalf("after concurrent stress, %s should be acquirable, got %s", m, reason)
		}
		cbLive.Release(m, "p", pCfg, 5*time.Millisecond, 100, OutcomeSuccess, "")
	}
	for _, st := range cbLive.Snapshot() {
		if st.State != BreakerClosed || st.InFlight != 0 {
			t.Fatalf("expected every scope closed with inFlight=0, got %+v", st)
		}
	}
}

func TestCircuitBreakerScopingCloudVsPhysicalNeutral429AndClientAbort(t *testing.T) {
	now := time.Now()
	cb := NewCircuitBreaker(config.CircuitBreakersConfig{
		Default: config.CircuitBreakerPolicy{
			ConsecutiveErrors: 2,
			Cooldown:          config.Duration{Duration: 30 * time.Second},
		},
	}, nil)
	cb.now = func() time.Time { return now }

	cloudCfg := &config.ProviderConfig{Local: false} // multi-tenant cloud provider (no gpu_pool)

	// 1. Neutral outcomes (429/401/402 handled by catalog) MUST NOT trip breaker.
	for i := 0; i < 5; i++ {
		cb.Release("cloud/limited", "cloud", cloudCfg, 0, 100, OutcomeNeutral, "429")
	}
	if ok, reason := cb.Allow("cloud/limited", "cloud", cloudCfg); !ok {
		t.Fatalf("429/neutral outcomes must not trip breaker, got %s", reason)
	}

	// 2. Model errors (5xx) on cloud/a trip ONLY model:cloud/a, NEVER cloud/b!
	cb.Release("cloud/a", "cloud", cloudCfg, 0, 100, OutcomeModelError, "503")
	cb.Release("cloud/a", "cloud", cloudCfg, 0, 100, OutcomeModelError, "503")
	if ok, _ := cb.Allow("cloud/a", "cloud", cloudCfg); ok {
		t.Fatalf("expected model:cloud/a open")
	}
	if ok, reason := cb.Allow("cloud/b", "cloud", cloudCfg); !ok {
		t.Fatalf("cloud/a failures must NEVER trip cloud/b on multi-tenant cloud provider, got %s", reason)
	}

	// 3. Client disconnect (OutcomeAborted) on half-open canary MUST NOT close breaker or reset errors!
	now = now.Add(31 * time.Second)
	if ok, reason := cb.Acquire("cloud/a", "cloud", cloudCfg); !ok {
		t.Fatalf("expected half-open canary allowed, got %s", reason)
	}
	cb.Release("cloud/a", "cloud", cloudCfg, 0, 100, OutcomeAborted, "")
	for _, st := range cb.Snapshot() {
		if st.Scope == "model:cloud/a" {
			if st.State == BreakerClosed {
				t.Fatalf("client disconnect MUST NOT close half-open breaker! got %+v", st)
			}
			if st.ConsecutiveErrors < 2 {
				t.Fatalf("client disconnect MUST NOT reset consecutiveErrors! got %+v", st)
			}
		}
	}
	// Another canary should now be able to proceed (canary slot released) and close on true success.
	if ok, reason := cb.Acquire("cloud/a", "cloud", cloudCfg); !ok {
		t.Fatalf("expected canary slot released after abort, got %s", reason)
	}
	cb.Release("cloud/a", "cloud", cloudCfg, 50*time.Millisecond, 100, OutcomeSuccess, "")
	if ok, reason := cb.Allow("cloud/a", "cloud", cloudCfg); !ok {
		t.Fatalf("expected closed after real success, got %s", reason)
	}
}

func TestCircuitBreakerSlotSaturationNoDoubleCountAndStalePollGuard(t *testing.T) {
	now := time.Now()
	rawYAML := `
version: 1
server:
  allow_anonymous: true
providers:
  llama:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: http://127.0.0.1:1
    local: true
    gpu_pool: gpu0
    discover: false
    discover_interval: 30s
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, _ := catalog.New(cfg, nil)
	cb := NewCircuitBreaker(config.CircuitBreakersConfig{
		Default: config.CircuitBreakerPolicy{
			SlotUtilizationOpen:  0.90,
			SlotUtilizationClose: 0.70,
		},
	}, cat)
	cb.now = func() time.Time { return now }
	pCfg := cfg.Providers["llama"]

	// 2-slot server: 1 in-flight request via marv AND polled slots.Busy=1 -> true util is 50%, NOT 100%!
	cat.SetProviderSlotsForTest("llama", catalog.SlotStats{Total: 2, Busy: 1, UpdatedAt: now})
	if ok, reason := cb.Acquire("llama/m1", "llama", pCfg); !ok {
		t.Fatalf("expected first request allowed, got %s", reason)
	}
	if ok, reason := cb.Allow("llama/m1", "llama", pCfg); !ok {
		t.Fatalf("REGRESSION: 1 in-flight + 1 polled busy on 2-slot server must be 50%%, not double-counted 100%%: %s", reason)
	}
	// Second concurrent request reaches 2/2 = 100% >= 90% -> saturated!
	if ok, reason := cb.Acquire("llama/m1", "llama", pCfg); !ok {
		t.Fatalf("expected second slot acquirable, got %s", reason)
	}
	if ok, _ := cb.Allow("llama/m1", "llama", pCfg); ok {
		t.Fatalf("expected saturated at 2/2 in-flight on gpu_pool scope")
	}

	// Release both requests: now inFlight=0 and lastReleasedAt is AFTER the earlier poll.
	// Stale poll from before release (Busy=2/2) MUST NOT keep the idle server falsely saturated!
	now = now.Add(2 * time.Second)
	cat.SetProviderSlotsForTest("llama", catalog.SlotStats{Total: 2, Busy: 2, UpdatedAt: now.Add(-1 * time.Second)})
	cb.Release("llama/m1", "llama", pCfg, 0, 100, OutcomeSuccess, "")
	cb.Release("llama/m1", "llama", pCfg, 0, 100, OutcomeSuccess, "")
	if ok, reason := cb.Allow("llama/m1", "llama", pCfg); !ok {
		t.Fatalf("stale pre-release poll must not keep idle server saturated: %s", reason)
	}
}

func TestDrainStopsClassifierTraffic(t *testing.T) {
	clf := &stubClassifier{returnClass: "fast"}
	rawYAML := `
version: 1
server:
  allow_anonymous: true
providers:
  clfbox:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: http://127.0.0.1:1
    local: true
    discover: false
  worker:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: http://127.0.0.1:2
    local: true
    discover: false
virtual_providers:
  virtual:
    models:
      smart:
        type: complex
        classifier: { target: clfbox/clf-model }
        catch_all: { target: worker/big-model }
        classes:
          - name: fast
            signals: ["short"]
            examples: ["hi"]
            route: { target: worker/fast-model }
          - name: deep
            signals: ["deep"]
            examples: ["prove it"]
            route: { target: worker/big-model }
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, _ := catalog.New(cfg, nil)
	cat.SetModelHealthForTest("clfbox/clf-model", catalog.StatusHealthy, nil)
	cat.SetModelHealthForTest("worker/fast-model", catalog.StatusHealthy, nil)
	cat.SetModelHealthForTest("worker/big-model", catalog.StatusHealthy, nil)
	rt, err := New(cfg, cat, clf)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	// Drain clfbox for maintenance -> classifier MUST NOT be called!
	rt.Breaker().Drain("clfbox", 5*time.Minute, "maintenance")

	// Normal request skips drained classifier and routes straight to catch_all.
	dec, err := rt.Route(context.Background(), Request{RequestedModel: "virtual/smart"})
	if err != nil {
		t.Fatalf("expected catch_all fallback when classifier drained, got err=%v", err)
	}
	if clf.called != 0 || !dec.UsedCatchAll || dec.Candidates[0].CanonicalID != "worker/big-model" {
		t.Fatalf("drained classifier must not be invoked; got called=%d catchAll=%v cands=%+v", clf.called, dec.UsedCatchAll, dec.Candidates)
	}

	// :local-only request MUST fail closed when the only local classifier is drained!
	_, err = rt.Route(context.Background(), Request{RequestedModel: "virtual/smart:local-only"})
	if err == nil {
		t.Fatalf("expected :local-only to fail closed when sole local classifier is drained")
	}
	if clf.called != 0 {
		t.Fatalf("drained classifier must never be called even under :local-only")
	}
}

func TestClassifierUnparseableAnd4xxDoNotTripLocalProviderBreaker(t *testing.T) {
	var mode atomic.Int32 // 0=200 chatty, 1=429, 2=401, 3=500, 4=timeout
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"clf"},{"id":"big"}]}`))
			return
		}
		switch mode.Load() {
		case 0:
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"choices":[{"message":{"content":"I think maybe fast or something?"}}]}`))
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":"rate limited"}`))
		case 2:
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":"bad key"}`))
		case 3:
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"error":"boom"}`))
		case 4:
			time.Sleep(250 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	rawYAML := `
version: 1
server:
  allow_anonymous: true
circuit_breakers:
  default:
    consecutive_errors: 2
    cooldown: 30s
providers:
  local:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: ` + srv.URL + `
    local: true
    discover: true
virtual_providers:
  virtual:
    models:
      smart:
        type: complex
        classifier:
          target: local/clf
        catch_all:
          target: local/big
        classes:
          - name: fast
            signals: ["short question"]
            examples: ["hi"]
            route:
              target: local/big
          - name: deep
            signals: ["complex task"]
            examples: ["design a distributed consensus protocol"]
            route:
              target: local/big
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, _ := catalog.New(cfg, nil)
	cat.RefreshAll(context.Background())
	clf := NewHTTPClassifier(cat, 80*time.Millisecond)
	rt, err := New(cfg, cat, clf)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	// 1. Repeated 200 unparseable responses, 429s, and 401s MUST fall back to catch_all
	// WITHOUT tripping EITHER the classifier model breaker OR the shared local provider breaker!
	for _, m := range []int32{0, 0, 1, 1, 2, 2} {
		// Clear catalog cooldown/quarantine between 4xx modes so every iteration actually invokes the classifier.
		cat.RecordSuccess("local", "clf", 0)
		mode.Store(m)
		dec, err := rt.Route(context.Background(), Request{
			RequestedModel: "virtual/smart",
			PromptExcerpt:  "hello",
		})
		if err != nil || !dec.UsedCatchAll || dec.Candidates[0].CanonicalID != "local/big" {
			t.Fatalf("mode %d: expected catch_all local/big, got dec=%+v err=%v", m, dec, err)
		}
	}
	localPCfg := cfg.Providers["local"]
	if ok, reason := rt.Breaker().Allow("local/clf", "local", localPCfg); !ok {
		t.Fatalf("REGRESSION: unparseable/4xx classifier errors tripped local/clf breaker (%s)", reason)
	}
	if ok, reason := rt.Breaker().Allow("local/big", "local", localPCfg); !ok {
		t.Fatalf("REGRESSION: unparseable/4xx classifier errors tripped shared local provider breaker (%s)", reason)
	}

	// 2. Repeated classifier timeouts (tight 80ms classifier timeout) trip ONLY local/clf model scope,
	// NEVER the shared local provider breaker needed by local/big!
	cat.RecordSuccess("local", "clf", 0)
	mode.Store(4)
	for i := 0; i < 2; i++ {
		dec, err := rt.Route(context.Background(), Request{
			RequestedModel: "virtual/smart",
			PromptExcerpt:  "hello",
		})
		if err != nil || !dec.UsedCatchAll {
			t.Fatalf("timeout %d: expected catch_all, got dec=%+v err=%v", i, dec, err)
		}
	}
	if ok, _ := rt.Breaker().Allow("local/clf", "local", localPCfg); ok {
		t.Fatalf("expected local/clf model breaker to open after 2 consecutive classifier timeouts")
	}
	if ok, reason := rt.Breaker().Allow("local/big", "local", localPCfg); !ok {
		t.Fatalf("REGRESSION: classifier timeout tripped shared local provider breaker blocking local/big (%s)", reason)
	}
}

func TestCircuitBreakerGPUPoolSlotsArePerProvider(t *testing.T) {
	now := time.Now()
	rawYAML := `
version: 1
server:
  allow_anonymous: true
providers:
  la:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: http://127.0.0.1:1
    local: true
    gpu_pool: gpu0
  lb:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: http://127.0.0.1:2
    local: true
    gpu_pool: gpu0
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, _ := catalog.New(cfg, nil)
	cat.SetProviderSlotsForTest("la", catalog.SlotStats{Total: 2, Busy: 0, UpdatedAt: now})
	cat.SetProviderSlotsForTest("lb", catalog.SlotStats{Total: 2, Busy: 0, UpdatedAt: now})

	cb := NewCircuitBreaker(config.CircuitBreakersConfig{
		Default: config.CircuitBreakerPolicy{
			SlotUtilizationOpen:  0.90,
			SlotUtilizationClose: 0.70,
			ConsecutiveErrors:    3,
			Cooldown:             config.Duration{Duration: 30 * time.Second},
		},
	}, cat)
	cb.now = func() time.Time { return now }
	laCfg := cfg.Providers["la"]
	lbCfg := cfg.Providers["lb"]

	// Acquire 2 slots on provider la in gpu_pool "gpu0" -> saturates la (2/2 = 1.0 >= 0.90).
	if ok, reason := cb.Acquire("la/m1", "la", laCfg); !ok {
		t.Fatalf("la acquire 1 should succeed: %s", reason)
	}
	if ok, reason := cb.Acquire("la/m1", "la", laCfg); !ok {
		t.Fatalf("la acquire 2 should succeed: %s", reason)
	}
	// la is now saturated.
	if ok, _ := cb.Allow("la/m1", "la", laCfg); ok {
		t.Fatalf("expected la/m1 saturated at 2/2 slots")
	}
	// Sibling provider lb in the SAME gpu_pool "gpu0" has 0/2 slots in-flight -> MUST NOT be saturated!
	if ok, reason := cb.Allow("lb/m2", "lb", lbCfg); !ok {
		t.Fatalf("REGRESSION: gpu_pool saturation leaked from provider la onto sibling lb (%s)", reason)
	}
	// Release both on la -> la recovers cleanly below 0.70 hysteresis close threshold.
	cb.Release("la/m1", "la", laCfg, 10*time.Millisecond, 0, OutcomeSuccess, "")
	cb.Release("la/m1", "la", laCfg, 10*time.Millisecond, 0, OutcomeSuccess, "")
	if ok, reason := cb.Allow("la/m1", "la", laCfg); !ok {
		t.Fatalf("expected la/m1 to recover after releasing slots, got %s", reason)
	}
}

func TestCircuitBreakerPreTripReleaseDoesNotDecideHalfOpenCanary(t *testing.T) {
	cb := NewCircuitBreaker(config.CircuitBreakersConfig{
		Default: config.CircuitBreakerPolicy{
			ConsecutiveErrors: 2,
			Cooldown:          config.Duration{Duration: 10 * time.Second},
		},
	}, nil)
	now := time.Now()
	cb.now = func() time.Time { return now }
	pCfg := &config.ProviderConfig{Local: false}

	// 1. Pre-trip request acquires while closed.
	preTripTok, ok, reason, _ := cb.AcquireTokenWithRetryAfter("p/m", "p", pCfg)
	if !ok {
		t.Fatalf("pre-trip acquire failed: %s", reason)
	}

	// 2. Two other requests fail and open the breaker.
	for i := 0; i < 2; i++ {
		tok, ok, _, _ := cb.AcquireTokenWithRetryAfter("p/m", "p", pCfg)
		if !ok {
			t.Fatalf("fail acquire %d failed", i)
		}
		cb.ReleaseWithToken(tok, "p/m", "p", pCfg, 10*time.Millisecond, 0, OutcomeModelError, "500")
	}

	// 3. Cooldown elapses; canary acquires and transitions scope to half_open.
	now = now.Add(11 * time.Second)
	canaryTok, ok, reason, _ := cb.AcquireTokenWithRetryAfter("p/m", "p", pCfg)
	if !ok || !canaryTok.modelCanary {
		t.Fatalf("expected half-open canary acquire, got ok=%v tok=%+v reason=%s", ok, canaryTok, reason)
	}

	// 4. Pre-trip request finishes with OutcomeSuccess -> MUST NOT close the breaker or clear the canary!
	cb.ReleaseWithToken(preTripTok, "p/m", "p", pCfg, 10*time.Millisecond, 0, OutcomeSuccess, "")
	if ok, _ := cb.Allow("p/m", "p", pCfg); ok {
		t.Fatalf("REGRESSION: pre-trip non-canary release closed or cleared half-open canary!")
	}
	var foundHalfOpen bool
	for _, st := range cb.Snapshot() {
		if st.Scope == "model:p/m" {
			foundHalfOpen = st.State == BreakerHalfOpen && st.InFlight == 1
		}
	}
	if !foundHalfOpen {
		t.Fatalf("expected model:p/m to remain half_open with in_flight=1, got %+v", cb.Snapshot())
	}

	// 5. Real canary finishes with OutcomeSuccess -> NOW closes cleanly with in_flight=0.
	cb.ReleaseWithToken(canaryTok, "p/m", "p", pCfg, 10*time.Millisecond, 0, OutcomeSuccess, "")
	if ok, reason := cb.Allow("p/m", "p", pCfg); !ok {
		t.Fatalf("expected canary success to close breaker, got %s", reason)
	}
	for _, st := range cb.Snapshot() {
		if st.Scope == "model:p/m" && (st.State != BreakerClosed || st.InFlight != 0) {
			t.Fatalf("expected model:p/m closed with in_flight=0, got %+v", st)
		}
	}
}

func TestCircuitBreakerSupersededCanaryDoesNotDecideVerdict(t *testing.T) {
	cb := NewCircuitBreaker(config.CircuitBreakersConfig{
		Default: config.CircuitBreakerPolicy{
			ConsecutiveErrors: 2,
			Cooldown:          config.Duration{Duration: 10 * time.Second},
		},
	}, nil)
	now := time.Now()
	cb.now = func() time.Time { return now }
	cb.canaryTTL = time.Minute
	pCfg := &config.ProviderConfig{Local: false}

	for i := 0; i < 2; i++ {
		tok, _, _, _ := cb.AcquireTokenWithRetryAfter("p/m", "p", pCfg)
		cb.ReleaseWithToken(tok, "p/m", "p", pCfg, 0, 0, OutcomeModelError, "500")
	}

	// First canary is a long stream that outlives the canary deadline.
	now = now.Add(11 * time.Second)
	first, ok, reason, _ := cb.AcquireTokenWithRetryAfter("p/m", "p", pCfg)
	if !ok || !first.modelCanary {
		t.Fatalf("expected first canary, got ok=%v reason=%s", ok, reason)
	}
	now = now.Add(2 * time.Minute)
	second, ok, reason, _ := cb.AcquireTokenWithRetryAfter("p/m", "p", pCfg)
	if !ok || !second.modelCanary {
		t.Fatalf("expected a second canary after the deadline lapsed, got ok=%v reason=%s", ok, reason)
	}

	// The superseded canary finishing must neither close the scope nor free the canary slot.
	cb.ReleaseWithToken(first, "p/m", "p", pCfg, 0, 0, OutcomeSuccess, "")
	if ok, _ := cb.Allow("p/m", "p", pCfg); ok {
		t.Fatalf("superseded canary closed the scope or cleared the current canary's claim")
	}
	if st := scopeState(cb, "model:p/m"); st != BreakerHalfOpen {
		t.Fatalf("expected half_open while the current canary is in flight, got %s", st)
	}

	// The current canary still decides.
	cb.ReleaseWithToken(second, "p/m", "p", pCfg, 0, 0, OutcomeSuccess, "")
	if st := scopeState(cb, "model:p/m"); st != BreakerClosed {
		t.Fatalf("expected current canary success to close the scope, got %s", st)
	}
}

func scopeState(cb *CircuitBreaker, scope string) BreakerState {
	for _, st := range cb.Snapshot() {
		if st.Scope == scope {
			return st.State
		}
	}
	return ""
}
