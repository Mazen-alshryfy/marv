package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/config"
)

func TestDashboardAccessorsListAllDiscoveredAndProviderHealth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Write([]byte(`{"data":[{"id":"qwen3.8-flash-next-unsloth-ud-iq4_xs-v31"},{"id":"extra-model"}]}`))
		case "/props":
			w.Write([]byte(`{"total_slots":2,"modalities":{"vision":true},"default_generation_settings":{"n_ctx":8192}}`))
		case "/slots":
			w.Write([]byte(`[{"is_processing":true},{"is_processing":false}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &config.Config{
		Version: 1,
		Server: config.ServerConfig{
			Listen:            ":8080",
			MaxNestingDepth:   3,
			ResponseModelMode: "requested",
			Timeouts: config.TimeoutConfig{
				HealthCheck: config.Duration{Duration: 5 * time.Second},
			},
		},
		Providers: map[string]*config.ProviderConfig{
			"llama": {
				Endpoint: config.ProviderEndpoint{
					Engine:   config.EngineLlamaCpp,
					Dialects: []string{"openai"},
					BaseURL:  srv.URL,
				},
				Local:            true,
				Discover:         true,
				DiscoverInterval: config.Duration{Duration: 30 * time.Second},
			},
		},
		VirtualKeys: map[string]*config.VirtualKey{
			"k": {Name: "K", Key: "secret"},
		},
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatalf("validate: %v", err)
	}

	cat, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	cat.RefreshAll(context.Background())

	// ListAll: both discovered models are exposed (local + discover) -> visible.
	all := cat.ListAll()
	if len(all) != 2 {
		t.Fatalf("expected 2 entries in ListAll, got %d: %+v", len(all), all)
	}
	for _, e := range all {
		if !e.Exposed || e.Status != StatusHealthy {
			t.Fatalf("expected exposed healthy entry, got %+v", e)
		}
	}

	// DiscoveredModelIDs: sorted raw upstream IDs.
	ids, ok := cat.DiscoveredModelIDs("llama")
	if !ok {
		t.Fatalf("expected provider known")
	}
	if len(ids) != 2 || ids[0] != "extra-model" || ids[1] != "qwen3.8-flash-next-unsloth-ud-iq4_xs-v31" {
		t.Fatalf("expected sorted discovered IDs, got %v", ids)
	}
	if _, ok := cat.DiscoveredModelIDs("nope"); ok {
		t.Fatalf("expected unknown provider to return ok=false")
	}

	// ProviderHealth: healthy after successful sweep.
	status, reason, checked, ok := cat.ProviderHealth("llama")
	if !ok || status != StatusHealthy || reason != "" || checked.IsZero() {
		t.Fatalf("expected healthy provider, got status=%s reason=%q checked=%v ok=%v", status, reason, checked, ok)
	}
}

func TestDashboardAccessorsUnhealthyProvider(t *testing.T) {
	cfg := &config.Config{
		Version: 1,
		Server: config.ServerConfig{
			Listen:            ":8080",
			MaxNestingDepth:   3,
			ResponseModelMode: "requested",
			Timeouts: config.TimeoutConfig{
				HealthCheck: config.Duration{Duration: 500 * time.Millisecond},
			},
		},
		Providers: map[string]*config.ProviderConfig{
			"dead": {
				Endpoint: config.ProviderEndpoint{
					Dialects: []string{"openai"},
					BaseURL:  "http://127.0.0.1:1",
				},
				Keys:     []string{"k"},
				Discover: false,
			},
		},
		VirtualKeys: map[string]*config.VirtualKey{
			"k": {Name: "K", Key: "secret"},
		},
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatalf("validate: %v", err)
	}
	cat, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	cat.RefreshAll(context.Background())

	status, reason, _, ok := cat.ProviderHealth("dead")
	if !ok || status != StatusUnhealthy || reason == "" {
		t.Fatalf("expected unhealthy provider with reason, got status=%s reason=%q ok=%v", status, reason, ok)
	}
	// ListAll with an unhealthy provider must not panic and returns no models
	// (nothing discovered, nothing referenced).
	if got := cat.ListAll(); len(got) != 0 {
		t.Fatalf("expected no model entries, got %d", len(got))
	}
}
