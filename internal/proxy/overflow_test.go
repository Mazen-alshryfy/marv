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

func TestIsContextOverflowError(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"openai_code", `{"error":{"code":"context_length_exceeded","type":"invalid_request_error","message":"too long"}}`, true},
		{"vllm_message", `{"object":"error","message":"This model's maximum context length is 32768 tokens. However, you requested 40000 tokens.","type":"BadRequestError","code":400}`, true},
		{"llamacpp_type", `{"error":{"type":"exceed_context_size_error","message":"request (9000 tokens) exceeds the available context size (8192 tokens)"}}`, true},
		{"anthropic_message", `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`, true},
		{"plain_text", `context window exceeded for model`, true},
		{"bad_param_400", `{"error":{"type":"invalid_request_error","message":"unknown parameter 'foo'"}}`, false},
		{"missing_field_400", `{"type":"error","error":{"type":"invalid_request_error","message":"messages: Field required"}}`, false},
		{"malformed_json_400", `{"error":{"message":"invalid JSON payload"}}`, false},
		{"empty", ``, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isContextOverflowError([]byte(tc.body)); got != tc.want {
				t.Fatalf("isContextOverflowError(%s) = %v, want %v", tc.body, got, tc.want)
			}
		})
	}
}

func TestContextOverflow400FallsBackWithoutPoisoningHealthOrBreaker(t *testing.T) {
	var primaryHits atomic.Int32
	var fallbackHits atomic.Int32
	var primaryMode atomic.Int32 // 0 = overflow 400, 1 = normal 200, 2 = non-overflow 400

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"small-ctx"}]}`))
			return
		}
		primaryHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch primaryMode.Load() {
		case 0:
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"code":"context_length_exceeded","type":"invalid_request_error","message":"This model's maximum context length is 8192 tokens."}}`))
		case 1:
			w.Write([]byte(`{"id":"ok-primary","model":"small-ctx","choices":[{"message":{"role":"assistant","content":"primary ok"}}]}`))
		case 2:
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"unknown parameter 'bogus'"}}`))
		}
	}))
	defer primarySrv.Close()

	var fallbackOverflow atomic.Bool
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"big-ctx"}]}`))
			return
		}
		fallbackHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if fallbackOverflow.Load() {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"code":"context_length_exceeded","message":"fallback context window exceeded"}}`))
			return
		}
		w.Write([]byte(`{"id":"ok-fb","model":"big-ctx","choices":[{"message":{"role":"assistant","content":"fallback ok"}}]}`))
	}))
	defer fallbackSrv.Close()

	rawYAML := `
version: 1
server:
  allow_anonymous: true
providers:
  p1:
    type: openai
    dialect: openai
    local: true
    base_url: ` + primarySrv.URL + `
    keys: ["k1", "k2"]
    passthrough: ["small-ctx"]
  p2:
    type: openai
    dialect: openai
    local: true
    base_url: ` + fallbackSrv.URL + `
    passthrough: ["big-ctx"]
virtual_providers:
  virtual:
    models:
      router:
        type: simple
        route:
          target: p1/small-ctx
          fallbacks:
            - target: p2/big-ctx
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
	rt, err := router.New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("router: %v", err)
	}
	tel := telemetry.New(cfg.Telemetry, nil)
	srv := httptest.NewServer(New(rt, cat, tel).DataHandler())
	defer srv.Close()

	post := func() (*http.Response, string) {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"virtual/router","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(b)
	}

	// 1. Primary returns context-overflow 400 -> falls back to p2/big-ctx without rotating keys.
	resp, body := post()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Marv-Model") != "p2/big-ctx" {
		t.Fatalf("expected 200 from fallback p2/big-ctx, got %d model=%q body=%s", resp.StatusCode, resp.Header.Get("X-Marv-Model"), body)
	}
	if primaryHits.Load() != 1 || fallbackHits.Load() != 1 {
		t.Fatalf("expected 1 hit on primary (no key rotation) and 1 on fallback, got p1=%d p2=%d", primaryHits.Load(), fallbackHits.Load())
	}

	// Verify fallback metric recorded reason="context_overflow".
	fams, err := tel.Registry().Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	foundReason := false
	for _, f := range fams {
		if f.GetName() != "marv_fallbacks_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "reason" && l.GetValue() == "context_overflow" && m.GetCounter().GetValue() == 1 {
					foundReason = true
				}
			}
		}
	}
	if !foundReason {
		t.Fatalf("expected marv_fallbacks_total with reason=context_overflow")
	}

	// 2. Primary health & circuit breaker must NOT be poisoned: next request succeeds on primary.
	if e, ok := cat.Get("p1/small-ctx"); !ok || e.Status != catalog.StatusHealthy {
		t.Fatalf("expected primary to remain healthy after context-overflow 400, got %+v", e)
	}
	primaryMode.Store(1)
	resp2, _ := post()
	if resp2.StatusCode != http.StatusOK || resp2.Header.Get("X-Marv-Model") != "p1/small-ctx" {
		t.Fatalf("expected primary to serve subsequent small prompt, got %d model=%q", resp2.StatusCode, resp2.Header.Get("X-Marv-Model"))
	}

	// 3. Ordinary non-overflow 400 must NOT fall back.
	primaryMode.Store(2)
	fbBefore := fallbackHits.Load()
	resp3, body3 := post()
	if resp3.StatusCode != http.StatusBadRequest || !strings.Contains(body3, "unknown parameter") {
		t.Fatalf("expected ordinary 400 relayed verbatim, got %d %s", resp3.StatusCode, body3)
	}
	if fallbackHits.Load() != fbBefore {
		t.Fatalf("non-overflow 400 must not trigger fallback")
	}

	// 4. When both primary and fallback overflow, relay final 400 verbatim.
	primaryMode.Store(0)
	fallbackOverflow.Store(true)
	resp4, body4 := post()
	if resp4.StatusCode != http.StatusBadRequest || !strings.Contains(body4, "fallback context window exceeded") {
		t.Fatalf("expected final overflow 400 relayed when all candidates fail, got %d %s", resp4.StatusCode, body4)
	}
}
