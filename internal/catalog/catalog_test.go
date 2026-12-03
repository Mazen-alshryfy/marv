package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/mwpastore/marv/internal/config"
)

func TestCatalogDiscoveryAliasingCapabilitiesAnd429(t *testing.T) {
	// Mock llama.cpp server exposing /v1/models, /props, and /slots.
	llamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Keyless provider must NOT receive Authorization header.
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

	// Mock vLLM server exposing max_model_len.
	vllmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer vllm-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"data":[{"id":"qwen3.8-27b","max_model_len":65536}]}`))
	}))
	defer vllmSrv.Close()

	// Mock rate-limited cloud server returning 429 on second probe.
	var cloudCalls atomic.Int32
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := cloudCalls.Add(1)
		if n >= 2 {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		w.Write([]byte(`{"data":[{"id":"claude-opus-5-5"},{"id":"claude-sonnet-5-5"}]}`))
	}))
	defer cloudSrv.Close()

	rawYAML := `
version: 1
providers:
  "llamacpp[yoshi]":
    type: llamacpp
    dialect: openai
    local: true
    base_url: ` + llamaSrv.URL + `
    discover: true
    aliases:
      - match: "qwen3.8-flash-next*"
        as: "qwen3.8-flash-next"
  "vllm[yoshi]":
    type: vllm
    dialect: openai
    local: true
    base_url: ` + vllmSrv.URL + `
    keys: ["vllm-secret"]
    discover: true
  anthropic:
    type: anthropic
    dialect: anthropic
    local: false
    base_url: ` + cloudSrv.URL + `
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

	// 1. Aliased llama.cpp model discovered with /props capabilities + /slots utilization.
	aliased, ok := cat.Get("llamacpp[yoshi]/qwen3.8-flash-next")
	if !ok {
		t.Fatalf("expected aliased model llamacpp[yoshi]/qwen3.8-flash-next")
	}
	if aliased.Status != StatusHealthy {
		t.Fatalf("expected healthy aliased model, got %s (%s)", aliased.Status, aliased.StatusReason)
	}
	if aliased.UpstreamID != "qwen3.8-flash-next-unsloth-ud-iq4_xs-v31" {
		t.Fatalf("expected upstream ID preserved, got %q", aliased.UpstreamID)
	}
	if aliased.Capabilities == nil || aliased.Capabilities.Vision == nil || *aliased.Capabilities.Vision {
		t.Fatalf("expected vision=false discovered from /props, got %+v", aliased.Capabilities)
	}
	if aliased.Capabilities.ContextWindow == nil || *aliased.Capabilities.ContextWindow != 32768 {
		t.Fatalf("expected context_window=32768 from /props, got %+v", aliased.Capabilities)
	}
	slots, ok := cat.ProviderSlots("llamacpp[yoshi]")
	if !ok || slots.Total != 4 || slots.Busy != 2 {
		t.Fatalf("expected 2/4 busy slots, got %+v (ok=%v)", slots, ok)
	}

	// 2. vLLM model discovered with max_model_len=65536.
	vllmModel, ok := cat.Get("vllm[yoshi]/qwen3.8-27b")
	if !ok || vllmModel.Status != StatusHealthy || *vllmModel.Capabilities.ContextWindow != 65536 {
		t.Fatalf("unexpected vLLM entry: %+v", vllmModel)
	}

	// 3. Anthropic wildcard passthrough + missing routing-referenced model tracked as unhealthy.
	opus, ok := cat.Get("anthropic/claude-opus-5-5")
	if !ok || !opus.Exposed || opus.Status != StatusHealthy {
		t.Fatalf("expected healthy exposed anthropic/claude-opus-5-5, got %+v", opus)
	}
	missing, ok := cat.Get("anthropic/claude-missing-model")
	if !ok || missing.Status != StatusUnhealthy {
		t.Fatalf("expected unhealthy tracked anthropic/claude-missing-model, got %+v", missing)
	}

	// 4. Second refresh hits 429 on anthropic -> respects Retry-After without flapping opus down!
	cat.RefreshAll(context.Background())
	opusAfter429, _ := cat.Get("anthropic/claude-opus-5-5")
	if opusAfter429.Status != StatusHealthy {
		t.Fatalf("429 should preserve cached healthy status during backoff, got %s", opusAfter429.Status)
	}
	// Third immediate refresh must be skipped due to backoff (cloudCalls stays at 2).
	cat.RefreshAll(context.Background())
	if got := cloudCalls.Load(); got != 2 {
		t.Fatalf("expected backoff to suppress 3rd probe, got %d calls", got)
	}
}

func TestFailOpenCapabilityChecks(t *testing.T) {
	f := false
	tr := true
	ctx16k := 16384

	// Completely unknown capabilities -> fail OPEN.
	if err := CheckCapabilities(nil, RequestCapabilities{HasImages: true, EstimatedInputTokens: 50000}); err != nil {
		t.Fatalf("expected unknown capabilities to fail open, got %v", err)
	}
	if err := CheckCapabilities(&config.Capabilities{}, RequestCapabilities{HasImages: true, EstimatedInputTokens: 50000}); err != nil {
		t.Fatalf("expected empty capabilities to fail open, got %v", err)
	}

	// Known vision=false -> reject image request.
	if err := CheckCapabilities(&config.Capabilities{Vision: &f}, RequestCapabilities{HasImages: true}); err == nil {
		t.Fatalf("expected vision=false to reject image request")
	}
	// Known vision=true -> accept image request.
	if err := CheckCapabilities(&config.Capabilities{Vision: &tr}, RequestCapabilities{HasImages: true}); err != nil {
		t.Fatalf("expected vision=true to allow image request, got %v", err)
	}
	// Known context_window=16384 -> reject 20k prompt.
	if err := CheckCapabilities(&config.Capabilities{ContextWindow: &ctx16k}, RequestCapabilities{EstimatedInputTokens: 12000, RequestedMaxOutput: 8000}); err == nil {
		t.Fatalf("expected total tokens > context_window to fail")
	}
}
