package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

// TestStateMetricsScrapedConcurrentlyWithTraffic drives inference requests, admin
// /metrics scrapes, catalog slot polls and config swaps at the same time. Under
// -race it proves the scrape-time collector shares no unsynchronized state with
// the request path; afterwards the gauges must have settled back to idle.
func TestStateMetricsScrapedConcurrentlyWithTraffic(t *testing.T) {
	llama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
		case "/props":
			_, _ = w.Write([]byte(`{"total_slots":4}`))
		case "/slots":
			_, _ = w.Write([]byte(`[{"is_processing":true},{"is_processing":false},{"is_processing":false},{"is_processing":false}]`))
		case "/v1/chat/completions":
			_, _ = io.Copy(io.Discard, r.Body)
			time.Sleep(2 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"c","model":"m1","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer llama.Close()

	// cfgA spills over to a cloud provider; cfgB drops that provider entirely, so
	// the swaps race the collector's filtering of removed providers too.
	const base = `
version: 1
server:
  allow_anonymous: true
circuit_breakers:
  default:
    slot_utilization_open: 1.0
    slot_utilization_close: 0.9
providers:
  la:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: %s
    local: true
    discover: true
%s
virtual_providers:
  v:
    models:
      m:
        type: simple
        route:
          target: la/m1
%s
`
	cfgA, err := config.Load([]byte(fmt.Sprintf(base, llama.URL, `  cloud:
    endpoint:
      dialects: [openai]
      base_url: http://127.0.0.1:1`, `          fallbacks:
            - target: cloud/x
              weight: 100`)), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config A: %v", err)
	}
	cfgB, err := config.Load([]byte(fmt.Sprintf(base, llama.URL, "", "")), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config B: %v", err)
	}
	cat, err := catalog.New(cfgA, nil)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	cat.RefreshAll(context.Background())
	rt, err := router.New(cfgA, cat, nil)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	tel := telemetry.New(cfgA.Telemetry, nil)
	tel.Registry().MustRegister(router.NewStateCollector(rt))
	srv := New(rt, cat, tel)
	dataSrv := httptest.NewServer(srv.DataHandler())
	defer dataSrv.Close()
	adminSrv := httptest.NewServer(srv.AdminHandler())
	defer adminSrv.Close()

	scrape := func() (string, error) {
		resp, err := http.Get(adminSrv.URL + "/metrics")
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("scrape status %d", resp.StatusCode)
		}
		return string(body), err
	}

	stop := make(chan struct{})
	var bg sync.WaitGroup
	bgErrs := make(chan error, 16)
	for i := 0; i < 3; i++ {
		bg.Add(1)
		go func() {
			defer bg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := scrape(); err != nil {
					bgErrs <- err
					return
				}
			}
		}()
	}
	bg.Add(1)
	go func() {
		defer bg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			cat.RefreshAll(context.Background())
			next := cfgA
			if i%2 == 1 {
				next = cfgB
			}
			if err := rt.SwapConfig(next); err != nil {
				bgErrs <- err
				return
			}
		}
	}()

	var reqs sync.WaitGroup
	var served atomic.Int32
	for w := 0; w < 8; w++ {
		reqs.Add(1)
		go func() {
			defer reqs.Done()
			for i := 0; i < 15; i++ {
				resp, err := http.Post(dataSrv.URL+"/v1/chat/completions", "application/json",
					strings.NewReader(`{"model":"v/m","messages":[{"role":"user","content":"hi"}]}`))
				if err != nil {
					t.Errorf("request: %v", err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				switch resp.StatusCode {
				case http.StatusOK:
					served.Add(1)
				case http.StatusServiceUnavailable:
					// la saturated (8 workers, 4 slots) and the cloud fallback is
					// unreachable: a legitimate refusal, and one more code path raced.
				default:
					t.Errorf("request status %d", resp.StatusCode)
					return
				}
			}
		}()
	}
	reqs.Wait()
	close(stop)
	bg.Wait()
	close(bgErrs)
	for err := range bgErrs {
		t.Fatalf("background: %v", err)
	}

	if served.Load() == 0 {
		t.Fatalf("no request was served")
	}
	body, err := scrape()
	if err != nil {
		t.Fatalf("final scrape: %v", err)
	}
	for _, line := range []string{
		`marv_provider_in_flight_requests{provider="la"} 0`,
		`marv_provider_slots{provider="la"} 4`,
		`marv_provider_slots_busy{provider="la"} 1`,
		`marv_provider_slots_saturated{provider="la"} 0`,
		`marv_circuit_breaker_state{model="m1",pool="",provider="la",scope="model",state="closed"} 1`,
		`marv_circuit_breaker_state{model="",pool="",provider="la",scope="provider",state="closed"} 1`,
	} {
		if !strings.Contains(body, line+"\n") {
			t.Errorf("final scrape lacks %q\n%s", line, body)
		}
	}
}
