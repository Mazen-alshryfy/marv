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

func TestParseVLLMMetrics(t *testing.T) {
	sample := `
# HELP vllm:num_requests_running Number of requests currently running on GPU.
# TYPE vllm:num_requests_running gauge
vllm:num_requests_running{engine="0",model_name="qwen/qwen3.8-27b"} 3.0
vllm:num_requests_running{engine="1",model_name="qwen/qwen3.8-27b"} 2.0 1733260000000
# HELP vllm:num_requests_waiting Number of requests waiting to be processed.
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{engine="0",model_name="a}b\"c"} 5.0
vllm:num_requests_waiting{engine="1",model_name="qwen/qwen3.8-27b"} 4.0
vllm:gpu_cache_usage_perc{engine="0"} 0.72
`
	waiting, running, ok := parseVLLMMetrics([]byte(sample))
	if !ok {
		t.Fatalf("expected parseVLLMMetrics to find waiting metric")
	}
	if waiting != 9 || running != 5 {
		t.Fatalf("got waiting=%d running=%d, want waiting=9 running=5", waiting, running)
	}

	// Underscore-normalized name without labels + scientific notation.
	w2, r2, ok2 := parseVLLMMetrics([]byte("vllm_num_requests_waiting 1.2e+01\nvllm_num_requests_running 4\n"))
	if !ok2 || w2 != 12 || r2 != 4 {
		t.Fatalf("got ok=%v w=%d r=%d, want ok=true w=12 r=4", ok2, w2, r2)
	}

	// Missing waiting gauge returns ok=false.
	if _, _, ok3 := parseVLLMMetrics([]byte("# empty\nprocess_cpu_seconds_total 1.5\n")); ok3 {
		t.Fatalf("expected ok=false when vllm waiting gauge is absent")
	}
}

func TestRefreshProviderProbesVLLMMetrics(t *testing.T) {
	metricsStatus := http.StatusOK
	vllmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Write([]byte(`{"data":[{"id":"qwen3.8-27b","max_model_len":65536}]}`))
		case "/metrics":
			if metricsStatus != http.StatusOK {
				w.WriteHeader(metricsStatus)
				return
			}
			w.Write([]byte("vllm:num_requests_waiting{model_name=\"qwen3.8-27b\"} 7.0\nvllm:num_requests_running{model_name=\"qwen3.8-27b\"} 3.0\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer vllmSrv.Close()

	rawYAML := `
version: 1
server:
  allow_anonymous: true
providers:
  "vllm[yoshi]":
    endpoint:
      engine: vllm
      dialects: [openai]
      base_url: ` + vllmSrv.URL + `
    local: true
    discover: true
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	cat.RefreshAll(context.Background())

	q, ok := cat.ProviderQueue("vllm[yoshi]")
	if !ok {
		t.Fatalf("expected ProviderQueue to be populated from vLLM /metrics")
	}
	if q.Waiting != 7 || q.Running != 3 || q.UpdatedAt.IsZero() {
		t.Fatalf("unexpected queue stats: %+v", q)
	}
	e, ok := cat.Get("vllm[yoshi]/qwen3.8-27b")
	if !ok || e.Status != StatusHealthy || e.Capabilities == nil || e.Capabilities.ContextWindow == nil || *e.Capabilities.ContextWindow != 65536 {
		t.Fatalf("expected discovered vLLM model with context_window 65536, got %+v", e)
	}

	// If /metrics returns 404 on a vLLM deployment that disables metrics, provider stays healthy.
	metricsStatus = http.StatusNotFound
	cat2, _ := New(cfg, nil)
	cat2.RefreshAll(context.Background())
	if _, ok := cat2.ProviderQueue("vllm[yoshi]"); ok {
		t.Fatalf("expected no queue stats when /metrics returns 404")
	}
	if e2, ok := cat2.Get("vllm[yoshi]/qwen3.8-27b"); !ok || e2.Status != StatusHealthy {
		t.Fatalf("expected provider to remain healthy when /metrics is absent, got %+v", e2)
	}
}

// Regression: a hanging /metrics must not delay publishing the /v1/models result, and the
// /metrics probe must not advance the inference key-rotation cursor.
func TestVLLMMetricsProbeRunsAfterPublishWithoutRotatingKeys(t *testing.T) {
	release := make(chan struct{})
	var metricsKey atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Write([]byte(`{"data":[{"id":"m","max_model_len":8192}]}`))
		case "/metrics":
			metricsKey.Store(r.Header.Get("Authorization"))
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.Write([]byte("vllm:num_requests_waiting 3\nvllm:num_requests_running 2\n"))
		}
	}))
	defer srv.Close()

	cfg, err := config.Load([]byte(`
version: 1
server:
  allow_anonymous: true
  timeouts:
    health_check: 10s
providers:
  v1:
    endpoint:
      engine: vllm
      dialects: [openai]
      base_url: `+srv.URL+`
    local: true
    keys: ["k1", "k2"]
    passthrough: ["m"]
`), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	done := make(chan struct{})
	go func() {
		cat.RefreshAll(context.Background())
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		if e, ok := cat.Get("v1/m"); ok && e.Status == StatusHealthy && cat.Ready() {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatalf("/v1/models result not published while /metrics hung")
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	<-done

	if q, ok := cat.ProviderQueue("v1"); !ok || q.Waiting != 3 || q.Running != 2 {
		t.Fatalf("expected queue 3 waiting / 2 running, got %+v ok=%v", q, ok)
	}
	// /v1/models took k1 (cursor 0 -> 1). The /metrics probe peeks without advancing,
	// so it used k2 and inference gets k2 next.
	if got := metricsKey.Load(); got != "Bearer k2" {
		t.Fatalf("expected /metrics probe to use the next inference key k2, got %v", got)
	}
	if _, idx := cat.SelectKeyWithIndex("v1"); idx != 1 {
		t.Fatalf("expected next inference key index 1 (cursor advanced once per refresh), got %d", idx)
	}
}

func TestEngineProbesRunForNonLocalProviders(t *testing.T) {
	vllmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Write([]byte(`{"data":[{"id":"remote-vllm","max_model_len":32768}]}`))
		case "/metrics":
			w.Write([]byte("vllm:num_requests_waiting 4\nvllm:num_requests_running 1\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer vllmSrv.Close()

	llamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Write([]byte(`{"data":[{"id":"remote-llama"}]}`))
		case "/props":
			w.Write([]byte(`{"total_slots":4,"default_generation_settings":{"n_ctx":16384},"modalities":{"vision":true}}`))
		case "/slots":
			w.Write([]byte(`[{"id":0,"is_processing":true},{"id":1,"is_processing":false},{"id":2,"is_processing":false},{"id":3,"is_processing":false}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer llamaSrv.Close()

	cfg, err := config.Load([]byte(`
version: 1
server:
  allow_anonymous: true
providers:
  friend-vllm:
    endpoint:
      engine: vllm
      base_url: `+vllmSrv.URL+`
    local: false
    passthrough: ["remote-vllm"]
  friend-llama:
    endpoint:
      engine: llamacpp
      base_url: `+llamaSrv.URL+`
    local: false
    passthrough: ["remote-llama"]
`), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	cat.RefreshAll(context.Background())

	if q, ok := cat.ProviderQueue("friend-vllm"); !ok || q.Waiting != 4 || q.Running != 1 {
		t.Fatalf("expected non-local vllm queue stats (4 waiting, 1 running), got %+v ok=%v", q, ok)
	}
	if s, ok := cat.ProviderSlots("friend-llama"); !ok || s.Total != 4 || s.Busy != 1 {
		t.Fatalf("expected non-local llamacpp slot stats (1/4), got %+v ok=%v", s, ok)
	}
	if e, ok := cat.Get("friend-llama/remote-llama"); !ok || e.Capabilities == nil || e.Capabilities.Vision == nil || !*e.Capabilities.Vision || e.Capabilities.ContextWindow == nil || *e.Capabilities.ContextWindow != 16384 {
		t.Fatalf("expected non-local llamacpp /props capabilities (vision=true, ctx=16384), got %+v", e)
	}
}
