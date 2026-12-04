package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mwpastore/marv/internal/config"
)

func TestParseOllayaMetrics(t *testing.T) {
	// Shape of Ollaya's /metrics: each family's HELP and TYPE, then one sample per model.
	sample := `
# HELP ollaya_requests_in_flight Decision requests waiting or running, by model.
# TYPE ollaya_requests_in_flight gauge
ollaya_requests_in_flight{model="winnow:e4b"} 3
ollaya_requests_in_flight{model="laya:en"} 1
ollaya_requests_in_flight{model="a}b\"c"} 4
# HELP ollaya_requests_queued Decision requests waiting: for a load, a slot, or the runner's current forward pass.
# TYPE ollaya_requests_queued gauge
ollaya_requests_queued{model="winnow:e4b"} 2
ollaya_requests_queued{model="laya:en"} 0
ollaya_requests_queued{model="a}b\"c"} 4
# TYPE ollaya_model_loaded gauge
ollaya_model_loaded{model="winnow:e4b",device="cuda"} 1
ollaya_decisions_total{model="winnow:e4b",code="OK"} 12
`
	waiting, running, ok := parseOllayaMetrics([]byte(sample))
	if !ok || waiting != 6 || running != 2 {
		t.Fatalf("got ok=%v waiting=%d running=%d, want ok=true waiting=6 running=2", ok, waiting, running)
	}

	// A server that has not answered a request yet lists the families without samples:
	// that is an empty queue, not a missing reading.
	idle := "# HELP ollaya_requests_in_flight x\n# TYPE ollaya_requests_in_flight gauge\n# HELP ollaya_requests_queued x\n# TYPE ollaya_requests_queued gauge\n"
	if w, r, ok := parseOllayaMetrics([]byte(idle)); !ok || w != 0 || r != 0 {
		t.Fatalf("idle server: got ok=%v w=%d r=%d, want ok=true w=0 r=0", ok, w, r)
	}

	// Running never goes negative if the two gauges are read mid-update.
	if w, r, ok := parseOllayaMetrics([]byte("ollaya_requests_queued{model=\"m\"} 3\nollaya_requests_in_flight{model=\"m\"} 2\n")); !ok || w != 3 || r != 0 {
		t.Fatalf("got ok=%v w=%d r=%d, want ok=true w=3 r=0", ok, w, r)
	}

	// Another server's /metrics (here vLLM's) is not a reading.
	for _, other := range []string{
		"# empty\nprocess_cpu_seconds_total 1.5\n",
		"# TYPE vllm:num_requests_waiting gauge\nvllm:num_requests_waiting 4\n",
		"# HELP ollaya_requests_queued mentioned in help only\nollaya_requests_in_flight{model=\"m\"} 2\n",
	} {
		if _, _, ok := parseOllayaMetrics([]byte(other)); ok {
			t.Fatalf("expected ok=false for %q", other)
		}
	}
}

// An Ollaya provider is discovered through its TypeSafe-shaped /v1/models and its queue
// depth comes from /metrics, with the provider's key on both.
func TestRefreshProviderProbesOllayaMetrics(t *testing.T) {
	metricsStatus := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer k" {
			t.Errorf("%s: expected the bearer key, got %q", r.URL.Path, got)
		}
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"models":[{"name":"winnow:e4b","description":"","release_date":"2026-09-20"},{"name":"laya:en","description":"","release_date":"2026-09-20"}]}`))
		case "/metrics":
			if metricsStatus != http.StatusOK {
				w.WriteHeader(metricsStatus)
				return
			}
			_, _ = w.Write([]byte("# TYPE ollaya_requests_in_flight gauge\nollaya_requests_in_flight{model=\"winnow:e4b\"} 6\n# TYPE ollaya_requests_queued gauge\nollaya_requests_queued{model=\"winnow:e4b\"} 5\n"))
		default:
			t.Errorf("unexpected probe of %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg, err := config.Load([]byte(`
version: 2
server:
  allow_anonymous: true
providers:
  "ollaya[yoshi]":
    endpoint:
      engine: ollaya
      base_url: `+srv.URL+`
    keys: ["k"]
    local: true
    discover: true
`), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	cat.RefreshAll(context.Background())

	q, ok := cat.ProviderQueue("ollaya[yoshi]")
	if !ok || q.Waiting != 5 || q.Running != 1 || q.UpdatedAt.IsZero() {
		t.Fatalf("unexpected queue stats: ok=%v %+v", ok, q)
	}
	for _, id := range []string{"ollaya[yoshi]/winnow:e4b", "ollaya[yoshi]/laya:en"} {
		if e, ok := cat.Get(id); !ok || e.Status != StatusHealthy {
			t.Fatalf("expected %s discovered and healthy, got ok=%v %+v", id, ok, e)
		}
	}

	// A /metrics that fails leaves the provider healthy and without a reading.
	metricsStatus = http.StatusInternalServerError
	cat2, _ := New(cfg, nil)
	cat2.RefreshAll(context.Background())
	if _, ok := cat2.ProviderQueue("ollaya[yoshi]"); ok {
		t.Fatal("expected no queue stats when /metrics fails")
	}
	if e, ok := cat2.Get("ollaya[yoshi]/winnow:e4b"); !ok || e.Status != StatusHealthy {
		t.Fatalf("expected the provider to stay healthy, got ok=%v %+v", ok, e)
	}
}
