package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

// Regression: a saturated vLLM queue spills traffic over to other candidates but never
// refuses a request that has no other candidate. Previously the queue latch gated
// Acquire, so a direct request got 503 (no Retry-After), a virtual model with no fallback
// got 503 and a :local-only request got 403, with zero upstream attempts.
func TestQueueSaturationDemotesButNeverSheds(t *testing.T) {
	var vllmHits, cloudHits atomic.Int32
	var cloudDown atomic.Bool
	vllmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Write([]byte(`{"data":[{"id":"m","max_model_len":32768}]}`))
		case "/metrics":
			w.Write([]byte("vllm:num_requests_waiting{model_name=\"m\"} 50\nvllm:num_requests_running{model_name=\"m\"} 16\n"))
		default:
			vllmHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"id":"v","model":"m","choices":[{"message":{"role":"assistant","content":"vllm ok"}}]}`))
		}
	}))
	defer vllmSrv.Close()
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"m"}]}`))
			return
		}
		cloudHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if cloudDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"error":{"message":"overloaded"}}`))
			return
		}
		w.Write([]byte(`{"id":"c","model":"m","choices":[{"message":{"role":"assistant","content":"cloud ok"}}]}`))
	}))
	defer cloudSrv.Close()

	rawYAML := `
version: 2
server:
  allow_anonymous: true
providers:
  v1:
    endpoint:
      engine: vllm
      dialects: [openai]
      base_url: ` + vllmSrv.URL + `
    local: true
    passthrough: ["m"]
  cloud:
    endpoint:
      dialects: [openai]
      base_url: ` + cloudSrv.URL + `
    local: false
    keys: ["k"]
    passthrough: ["m"]
virtual_providers:
  virtual:
    models:
      solo:
        type: simple
        route:
          target: v1/m
      spill:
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
	cat.RefreshAll(context.Background())
	if q, ok := cat.ProviderQueue("v1"); !ok || q.Waiting != 50 {
		t.Fatalf("expected polled queue waiting=50, got %+v ok=%v", q, ok)
	}
	rt, err := router.New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("router: %v", err)
	}
	if sat, _ := rt.Breaker().QueueSaturated("v1", cfg.Providers["v1"]); !sat {
		t.Fatalf("expected v1 queue saturated at waiting=50 (default open 8)")
	}
	// Allow (used by count_tokens and planning availability) is not gated by the queue.
	if ok, reason := rt.Breaker().Allow("v1/m", "v1", cfg.Providers["v1"]); !ok {
		t.Fatalf("queue saturation must not block Allow, got %q", reason)
	}
	tel := telemetry.New(cfg.Telemetry, nil)
	srv := httptest.NewServer(New(rt, cat, tel).DataHandler())
	defer srv.Close()

	post := func(model string) (*http.Response, string) {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(b)
	}

	// With an alternative: spill over to it.
	resp, body := post("virtual/spill")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Marv-Model") != "cloud/m" {
		t.Fatalf("virtual/spill: expected spillover to cloud/m, got %d model=%q body=%s", resp.StatusCode, resp.Header.Get("X-Marv-Model"), body)
	}
	if vllmHits.Load() != 0 {
		t.Fatalf("virtual/spill: saturated vLLM should not be tried before the fallback, got %d hits", vllmHits.Load())
	}

	// Without one: still served by the saturated vLLM, never refused.
	for i, model := range []string{"v1/m", "virtual/solo", "virtual/solo:local-only", "virtual/spill:local-only"} {
		resp, body := post(model)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Marv-Model") != "v1/m" {
			t.Fatalf("%s: expected 200 from saturated v1/m, got %d model=%q body=%s", model, resp.StatusCode, resp.Header.Get("X-Marv-Model"), body)
		}
		if got := vllmHits.Load(); got != int32(i+1) {
			t.Fatalf("%s: expected %d vLLM hits, got %d", model, i+1, got)
		}
	}
	if cloudHits.Load() != 1 {
		t.Fatalf("expected exactly one cloud hit (the spillover), got %d", cloudHits.Load())
	}

	// Demoted, not dropped: when the spillover target fails pre-first-byte, the saturated
	// vLLM is still tried last.
	cloudDown.Store(true)
	resp, body = post("virtual/spill")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Marv-Model") != "v1/m" {
		t.Fatalf("virtual/spill with cloud down: expected 200 from demoted v1/m, got %d model=%q body=%s", resp.StatusCode, resp.Header.Get("X-Marv-Model"), body)
	}
	if cloudHits.Load() != 2 || vllmHits.Load() != 5 {
		t.Fatalf("expected cloud tried first then v1/m, got cloud=%d vllm=%d", cloudHits.Load(), vllmHits.Load())
	}
}
