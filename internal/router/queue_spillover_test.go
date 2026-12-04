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
    type: vllm
    dialect: openai
    local: true
    base_url: http://127.0.0.1:1
    discover_interval: 20s
    passthrough: ["m"]
  cloud:
    type: openai
    dialect: openai
    local: false
    base_url: http://127.0.0.1:2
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
	ok, reason := rt.Breaker().Allow("v1/m", "v1", cfg.Providers["v1"])
	if ok || !strings.Contains(reason, "queue_saturated") {
		t.Fatalf("expected queue_saturated at waiting=4, got ok=%v reason=%q", ok, reason)
	}
	dec2, err := rt.Route(context.Background(), Request{RequestedModel: "virtual/coder", Dialect: "openai"})
	if err != nil || len(dec2.Candidates) == 0 || dec2.Candidates[0].CanonicalID != "cloud/m" {
		t.Fatalf("expected spillover to cloud/m when v1 queue saturated, got dec=%+v err=%v", dec2, err)
	}

	// Hysteresis band (waiting=3 > close(2)): stays saturated!
	curNow = curNow.Add(1 * time.Second)
	cat.SetProviderQueueForTest("v1", catalog.QueueStats{Waiting: 3, Running: 6, UpdatedAt: curNow})
	if ok, _ := rt.Breaker().Allow("v1/m", "v1", cfg.Providers["v1"]); ok {
		t.Fatalf("expected v1 to remain saturated in hysteresis band (waiting=3 > close=2)")
	}

	// Drop to close threshold (waiting=2 <= 2): recovers!
	curNow = curNow.Add(1 * time.Second)
	cat.SetProviderQueueForTest("v1", catalog.QueueStats{Waiting: 2, Running: 4, UpdatedAt: curNow})
	if ok, reason := rt.Breaker().Allow("v1/m", "v1", cfg.Providers["v1"]); !ok {
		t.Fatalf("expected v1 to recover at waiting=2 <= close(2), got reason=%q", reason)
	}

	// Stale poll safety: saturate, then let poll age past freshWindow (10s for 20s discover_interval) -> clears!
	curNow = curNow.Add(1 * time.Second)
	cat.SetProviderQueueForTest("v1", catalog.QueueStats{Waiting: 10, Running: 8, UpdatedAt: curNow})
	if ok, _ := rt.Breaker().Allow("v1/m", "v1", cfg.Providers["v1"]); ok {
		t.Fatalf("expected saturation at waiting=10")
	}
	curNow = curNow.Add(15 * time.Second)
	if ok, reason := rt.Breaker().Allow("v1/m", "v1", cfg.Providers["v1"]); !ok {
		t.Fatalf("expected stale queue poll to auto-clear saturation, got reason=%q", reason)
	}
}

func TestConfigRejectsInvalidQueueDepthThresholds(t *testing.T) {
	badYAML := `
version: 1
server:
  allow_anonymous: true
circuit_breakers:
  default:
    queue_depth_open: 4
    queue_depth_close: 6
providers:
  p1:
    type: vllm
    dialect: openai
    local: true
    base_url: http://127.0.0.1:8000
`
	if _, err := config.Load([]byte(badYAML), config.LoadOptions{}); err == nil {
		t.Fatalf("expected validation error when queue_depth_close > queue_depth_open")
	}
}
