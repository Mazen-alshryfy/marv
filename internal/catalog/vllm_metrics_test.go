package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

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
    type: vllm
    dialect: openai
    local: true
    discover: true
    base_url: ` + vllmSrv.URL + `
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
