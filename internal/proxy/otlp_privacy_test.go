package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/dialect"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

// End to end: :local-only requests whose upstream and classifier echo the prompt back in
// error bodies and in classifier output. That text lands in the record's Error and
// ClassifierError (log-only fields); none of it may reach the OTLP collector.
func TestOTLPExportCarriesNoPromptTextForLocalOnly(t *testing.T) {
	const canary = "CANARY_PROMPT_e2e_91c4"

	var colMu sync.Mutex
	var exported bytes.Buffer
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		colMu.Lock()
		exported.Write(b)
		colMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()

	// Classifier: echoes the prompt back as an unrecognized class (mode "class") or in a 400
	// body (mode "http").
	clf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"clf"}]}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "MODE_HTTP") {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, "bad request: %s", body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"content":"{\"class\":\"%s\"}"}}]}`, canary)
	}))
	defer clf.Close()

	// Inference: answers 402 with a body that echoes the request (prompt included).
	echo402 := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				w.Write([]byte(`{"data":[{"id":"m"}]}`))
				return
			}
			body, _ := io.ReadAll(r.Body)
			w.WriteHeader(http.StatusPaymentRequired)
			fmt.Fprintf(w, "bad input: %s", body)
		}))
	}
	infA, infB := echo402(), echo402()
	defer infA.Close()
	defer infB.Close()

	rawYAML := `
version: 2
server:
  allow_anonymous: true
telemetry:
  otlp:
    enabled: true
    endpoint: ` + collector.URL + `
providers:
  clf:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: ` + clf.URL + `
    local: true
    discover: true
  infa:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: ` + infA.URL + `
    local: true
    discover: true
  infb:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: ` + infB.URL + `
    local: true
    discover: true
virtual_providers:
  virtual:
    models:
      a:
        type: complex
        classifier: { target: clf/clf }
        catch_all: { target: infa/m }
        classes:
          - { name: fast, signals: ["quick"], examples: ["hi"], route: { target: infa/m } }
          - { name: slow, signals: ["deep"], examples: ["design"], route: { target: infa/m } }
      b:
        type: complex
        classifier: { target: clf/clf }
        catch_all: { target: infb/m }
        classes:
          - { name: fast, signals: ["quick"], examples: ["hi"], route: { target: infb/m } }
          - { name: slow, signals: ["deep"], examples: ["design"], route: { target: infb/m } }
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	cat.RefreshAll(context.Background())
	rt, err := router.New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	tel := telemetry.New(cfg.Telemetry, nil)
	dataSrv := httptest.NewServer(New(rt, cat, tel).DataHandler())
	defer dataSrv.Close()

	for _, tc := range []struct{ model, mode string }{{"virtual/a:local-only", "MODE_CLASS"}, {"virtual/b:local-only", "MODE_HTTP"}} {
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"%s %s"}]}`, tc.model, tc.mode, canary)
		req, _ := http.NewRequest(http.MethodPost, dataSrv.URL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", tc.model, err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	// The canary did reach the log-only fields on both paths; otherwise this test proves nothing.
	recent := tel.RingBuffer().Recent(2)
	if len(recent) != 2 {
		t.Fatalf("expected 2 decision records, got %d", len(recent))
	}
	for _, rec := range recent {
		if !rec.LocalOnly || !strings.Contains(rec.Error, canary) || !strings.Contains(rec.ClassifierError, canary) {
			t.Fatalf("test setup: expected canary in Error and ClassifierError of a local-only record, got local_only=%v error=%q classifier_error=%q",
				rec.LocalOnly, rec.Error, rec.ClassifierError)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tel.Shutdown(ctx); err != nil {
		t.Fatalf("telemetry shutdown: %v", err)
	}
	colMu.Lock()
	got := exported.String()
	colMu.Unlock()
	if !strings.Contains(got, `"marv.classifier"`) || !strings.Contains(got, "upstream_http_402") {
		t.Fatalf("expected inference and classifier spans with error.type codes, got: %s", got)
	}
	if strings.Contains(got, canary) {
		t.Fatalf("PRIVACY: prompt text reached the OTLP collector for a :local-only request: %s", got)
	}
}

// ErrorType maps by message prefix; pin the proxy and router sentinels so a reworded
// error surfaces here instead of silently becoming "other".
func TestOTLPErrorTypeKnowsProxyAndRouterSentinels(t *testing.T) {
	for err, want := range map[error]string{
		errTTFTTimeout:                                   "ttft_timeout",
		errStreamIdleTimeout:                             "stream_idle_timeout",
		errContextOverflow:                               "context_overflow",
		errUpstreamResponseFailed:                        "response_failed",
		dialect.ErrMalformedResponse:                     "upstream_malformed_response",
		dialect.ErrStreamTruncated:                       "stream_error",
		dialect.ErrSSEEventTooLarge:                      "stream_error",
		&dialect.UpstreamError{Type: "overloaded_error"}: "upstream_stream_error",
		router.ErrUnauthorized:                           "unauthorized",
		router.ErrModelNotAllowed:                        "model_not_allowed",
		router.ErrModelNotFound:                          "model_not_found",
		router.ErrLocalOnlyViolation:                     "local_only_violation",
		router.ErrNoEligibleTarget:                       "no_eligible_target",
		router.ErrRoutingLoop:                            "routing_loop",
		router.ErrCapabilityMismatch:                     "capability_mismatch",
		router.ErrDialectMismatch:                        "dialect_mismatch",
		config.ErrUnknownModifier:                        "unknown_modifier",
		fmt.Errorf("%w: \"x\"", router.ErrModelNotFound): "model_not_found",
	} {
		if got := telemetry.ErrorType(err.Error()); got != want {
			t.Errorf("ErrorType(%q) = %q, want %q", err.Error(), got, want)
		}
	}
}
