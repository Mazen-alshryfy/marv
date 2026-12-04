package router

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
)

func TestVLLMQueueDepthHysteresisStalenessAndSpillover(t *testing.T) {
	now := time.Now()
	rawYAML := `
version: 1
server:
  allow_anonymous: true
circuit_breakers:
  default:
    queue_depth_open: 4
    queue_depth_close: 2
providers:
  v1:
    endpoint:
      engine: vllm
      dialects: [openai]
      base_url: http://127.0.0.1:1
    local: true
    discover_interval: 20s
    passthrough: ["m"]
  cloud:
    endpoint:
      dialects: [openai]
      base_url: http://127.0.0.1:2
    local: false
    keys: ["k"]
    passthrough: ["m"]
virtual_providers:
  virtual:
    models:
      coder:
        type: simple
        route:
          target: v1/m
          fallbacks:
            - target: cloud/m
              weight: 100
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	// Verify Clone preserves QueueDepthClose pointer independently.
	cloned := cfg.Clone()
	if cloned.CircuitBreakers.Default.QueueDepthClose == nil || *cloned.CircuitBreakers.Default.QueueDepthClose != 2 {
		t.Fatalf("expected cloned QueueDepthClose=2, got %v", cloned.CircuitBreakers.Default.QueueDepthClose)
	}
	*cloned.CircuitBreakers.Default.QueueDepthClose = 0
	if *cfg.CircuitBreakers.Default.QueueDepthClose != 2 {
		t.Fatalf("mutating clone affected original QueueDepthClose")
	}

	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	cat.SetModelHealthForTest("v1/m", catalog.StatusHealthy, nil)
	cat.SetModelHealthForTest("cloud/m", catalog.StatusHealthy, nil)

	rt, err := New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("router: %v", err)
	}
	curNow := now
	rt.Breaker().now = func() time.Time { return curNow }

	// Below threshold (waiting=3 < 4): v1/m is primary.
	cat.SetProviderQueueForTest("v1", catalog.QueueStats{Waiting: 3, Running: 4, UpdatedAt: curNow})
	dec, err := rt.Route(context.Background(), Request{RequestedModel: "virtual/coder", Dialect: "openai"})
	if err != nil || len(dec.Candidates) == 0 || dec.Candidates[0].CanonicalID != "v1/m" {
		t.Fatalf("expected v1/m when waiting=3 < open(4), got dec=%+v err=%v", dec, err)
	}

	// Cross open threshold (waiting=4 >= 4): v1 saturates and spills over to cloud/m!
	curNow = curNow.Add(1 * time.Second)
	cat.SetProviderQueueForTest("v1", catalog.QueueStats{Waiting: 4, Running: 8, UpdatedAt: curNow})
	sat, reason := rt.Breaker().QueueSaturated("v1", cfg.Providers["v1"])
	if !sat || !strings.Contains(reason, "queue_saturated") {
		t.Fatalf("expected queue_saturated at waiting=4, got sat=%v reason=%q", sat, reason)
	}
	dec2, err := rt.Route(context.Background(), Request{RequestedModel: "virtual/coder", Dialect: "openai"})
	if err != nil || len(dec2.Candidates) != 2 || dec2.Candidates[0].CanonicalID != "cloud/m" || dec2.Candidates[1].CanonicalID != "v1/m" {
		t.Fatalf("expected spillover to cloud/m with v1/m demoted last when v1 queue saturated, got dec=%+v err=%v", dec2, err)
	}

	// Hysteresis band (waiting=3 > close(2)): stays saturated!
	curNow = curNow.Add(1 * time.Second)
	cat.SetProviderQueueForTest("v1", catalog.QueueStats{Waiting: 3, Running: 6, UpdatedAt: curNow})
	if sat, _ := rt.Breaker().QueueSaturated("v1", cfg.Providers["v1"]); !sat {
		t.Fatalf("expected v1 to remain saturated in hysteresis band (waiting=3 > close=2)")
	}

	// Drop to close threshold (waiting=2 <= 2): recovers!
	curNow = curNow.Add(1 * time.Second)
	cat.SetProviderQueueForTest("v1", catalog.QueueStats{Waiting: 2, Running: 4, UpdatedAt: curNow})
	if sat, reason := rt.Breaker().QueueSaturated("v1", cfg.Providers["v1"]); sat {
		t.Fatalf("expected v1 to recover at waiting=2 <= close(2), got reason=%q", reason)
	}

	// Stale poll safety: saturate, then let the poll age past the queue fresh window
	// (2 x 20s discover_interval + 3s health_check timeout = 43s) -> clears.
	curNow = curNow.Add(1 * time.Second)
	cat.SetProviderQueueForTest("v1", catalog.QueueStats{Waiting: 10, Running: 8, UpdatedAt: curNow})
	if sat, _ := rt.Breaker().QueueSaturated("v1", cfg.Providers["v1"]); !sat {
		t.Fatalf("expected saturation at waiting=10")
	}
	curNow = curNow.Add(43 * time.Second)
	if sat, reason := rt.Breaker().QueueSaturated("v1", cfg.Providers["v1"]); !sat {
		t.Fatalf("expected saturation to hold while the poll is within the fresh window")
	} else if !strings.Contains(reason, "queue_saturated") {
		t.Fatalf("unexpected reason %q", reason)
	}
	curNow = curNow.Add(1 * time.Second)
	if sat, reason := rt.Breaker().QueueSaturated("v1", cfg.Providers["v1"]); sat {
		t.Fatalf("expected stale queue poll to auto-clear saturation, got reason=%q", reason)
	}
}

// newQueueTestBreaker builds a catalog + breaker for a single local vLLM provider from a
// circuit_breakers YAML fragment, with a controllable clock. Config validation is applied.
func newQueueTestBreaker(t *testing.T, breakersYAML, providerExtra string) (*catalog.Catalog, *CircuitBreaker, *config.ProviderConfig, *time.Time) {
	t.Helper()
	rawYAML := `
version: 1
server:
  allow_anonymous: true
` + breakersYAML + `
providers:
  v1:
    endpoint:
      engine: vllm
      dialects: [openai]
      base_url: http://127.0.0.1:1
    local: true
    passthrough: ["m"]
` + providerExtra
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	cb := NewCircuitBreaker(cfg.CircuitBreakers, cat)
	now := time.Now()
	cb.now = func() time.Time { return now }
	return cat, cb, cfg.Providers["v1"], &now
}

// Regression: with the default discover_interval (30s) a single saturated poll must keep the
// provider saturated until the next poll, not expire halfway through the cycle; and a later
// poll inside the hysteresis band must keep the latch.
func TestQueueSaturationHoldsThroughFullDefaultPollInterval(t *testing.T) {
	cat, cb, pCfg, now := newQueueTestBreaker(t, "", "")
	if pCfg.DiscoverInterval.Duration != 30*time.Second {
		t.Fatalf("test assumes default discover_interval 30s, got %s", pCfg.DiscoverInterval.Duration)
	}
	start := *now
	cat.SetProviderQueueForTest("v1", catalog.QueueStats{Waiting: 50, UpdatedAt: start})
	for s := 0; s < 30; s += 5 {
		*now = start.Add(time.Duration(s) * time.Second)
		if sat, _ := cb.QueueSaturated("v1", pCfg); !sat {
			t.Fatalf("queue reading (waiting=50) treated as clear %ds into a 30s poll cycle", s)
		}
	}
	// Next poll lands in the default hysteresis band (close 4 < 6 < open 8): latch must hold.
	*now = start.Add(30 * time.Second)
	cat.SetProviderQueueForTest("v1", catalog.QueueStats{Waiting: 6, UpdatedAt: *now})
	for s := 30; s < 60; s += 5 {
		*now = start.Add(time.Duration(s) * time.Second)
		if sat, _ := cb.QueueSaturated("v1", pCfg); !sat {
			t.Fatalf("latch lost at %ds with waiting=6 inside the 4..8 hysteresis band", s)
		}
	}
	// Drop to close threshold -> clears.
	cat.SetProviderQueueForTest("v1", catalog.QueueStats{Waiting: 4, UpdatedAt: *now})
	if sat, reason := cb.QueueSaturated("v1", pCfg); sat {
		t.Fatalf("expected clear at waiting=4 <= close(4), got %q", reason)
	}
}

// Regression: queue_depth_open: 0 disables the queue signal, at default and pool level.
func TestQueueDepthOpenZeroDisables(t *testing.T) {
	cat, cb, pCfg, now := newQueueTestBreaker(t, `
circuit_breakers:
  default:
    queue_depth_open: 0
`, "")
	cat.SetProviderQueueForTest("v1", catalog.QueueStats{Waiting: 1000, UpdatedAt: *now})
	if sat, reason := cb.QueueSaturated("v1", pCfg); sat {
		t.Fatalf("queue_depth_open: 0 should disable queue saturation, got %q", reason)
	}
	if ok, reason := cb.Allow("v1/m", "v1", pCfg); !ok {
		t.Fatalf("queue_depth_open: 0 should not block, got %q", reason)
	}

	cat, cb, pCfg, now = newQueueTestBreaker(t, `
circuit_breakers:
  pools:
    gpu0:
      queue_depth_open: 0
`, "    gpu_pool: gpu0\n")
	cat.SetProviderQueueForTest("v1", catalog.QueueStats{Waiting: 1000, UpdatedAt: *now})
	if sat, reason := cb.QueueSaturated("v1", pCfg); sat {
		t.Fatalf("pool queue_depth_open: 0 should disable queue saturation, got %q", reason)
	}
}

// Regression: repeated reads of one poll must not move the latch, even under a policy that
// validation would reject (close >= open).
func TestQueueSaturationReadsAreIdempotent(t *testing.T) {
	open, closeAt := 8, 20
	cfg := config.CircuitBreakersConfig{Default: config.CircuitBreakerPolicy{QueueDepthOpen: &open, QueueDepthClose: &closeAt}}
	cat, _, pCfg, _ := newQueueTestBreaker(t, "", "")
	cb := NewCircuitBreaker(cfg, cat)
	now := time.Now()
	cb.now = func() time.Time { return now }
	cat.SetProviderQueueForTest("v1", catalog.QueueStats{Waiting: 10, UpdatedAt: now})
	for i := 0; i < 3; i++ {
		if sat, _ := cb.QueueSaturated("v1", pCfg); !sat {
			t.Fatalf("read %d of the same poll (waiting=10 >= open 8) was not saturated", i+1)
		}
	}
}

func TestConfigValidatesEffectiveQueueDepthThresholds(t *testing.T) {
	cases := []struct {
		name     string
		breakers string
		wantErr  bool
	}{
		{"explicit_close_above_open", "  default:\n    queue_depth_open: 4\n    queue_depth_close: 6\n", true},
		{"close_equal_open", "  default:\n    queue_depth_open: 4\n    queue_depth_close: 4\n", true},
		{"close_above_default_open", "  default:\n    queue_depth_close: 20\n", true},
		{"pool_close_above_inherited_open", "  pools:\n    gpu0:\n      queue_depth_close: 9\n", true},
		{"pool_open_below_default_close", "  default:\n    queue_depth_open: 16\n    queue_depth_close: 6\n  pools:\n    gpu0:\n      queue_depth_open: 4\n", false},
		{"negative_open", "  default:\n    queue_depth_open: -1\n", true},
		{"disabled_with_close", "  default:\n    queue_depth_open: 0\n    queue_depth_close: 3\n", false},
		{"defaults", "  default: {}\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := `
version: 1
server:
  allow_anonymous: true
circuit_breakers:
` + tc.breakers + `providers:
  p1:
    endpoint:
      engine: vllm
      dialects: [openai]
      base_url: http://127.0.0.1:8000
    local: true
`
			_, err := config.Load([]byte(raw), config.LoadOptions{})
			if (err != nil) != tc.wantErr {
				t.Fatalf("wantErr=%v, got err=%v", tc.wantErr, err)
			}
		})
	}
}

// Sticky until saturated: a pin on a queue-saturated provider escalates, and the plan spills
// to the fallback while keeping the saturated target as a last resort.
func TestQueueSaturatedStickyPinEscalates(t *testing.T) {
	rawYAML := `
version: 1
server:
  allow_anonymous: true
sessions:
  enabled: true
providers:
  v1:
    endpoint:
      engine: vllm
      dialects: [openai]
      base_url: http://127.0.0.1:1
    local: true
    passthrough: ["m"]
  cloud:
    endpoint:
      dialects: [openai]
      base_url: http://127.0.0.1:2
    local: false
    keys: ["k"]
    passthrough: ["m"]
virtual_providers:
  virtual:
    models:
      coder:
        type: simple
        route:
          target: v1/m
          fallbacks:
            - target: cloud/m
              weight: 100
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	cat.SetModelHealthForTest("v1/m", catalog.StatusHealthy, nil)
	cat.SetModelHealthForTest("cloud/m", catalog.StatusHealthy, nil)
	rt, err := New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("router: %v", err)
	}
	req := Request{RequestedModel: "virtual/coder", Dialect: "openai", SessionID: "s1"}
	dec1, err := rt.Route(context.Background(), req)
	if err != nil || dec1.Candidates[0].CanonicalID != "v1/m" {
		t.Fatalf("turn 1: expected v1/m, got %+v err=%v", dec1, err)
	}
	rt.CommitSessionPin(dec1, "v1/m")

	cat.SetProviderQueueForTest("v1", catalog.QueueStats{Waiting: 50, UpdatedAt: time.Now()})
	dec2, err := rt.Route(context.Background(), req)
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if !dec2.SessionEscalated || dec2.EscalationReason != "target_queue_saturated" {
		t.Fatalf("turn 2: expected escalation on queue saturation, got esc=%v reason=%q", dec2.SessionEscalated, dec2.EscalationReason)
	}
	if len(dec2.Candidates) != 2 || dec2.Candidates[0].CanonicalID != "cloud/m" || dec2.Candidates[1].CanonicalID != "v1/m" {
		t.Fatalf("turn 2: expected [cloud/m, v1/m], got %+v", dec2.Candidates)
	}
}
