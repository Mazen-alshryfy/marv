package proxy

import (
	"context"
	"encoding/json"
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

type exportedSpan struct {
	TraceID      string `json:"traceId"`
	SpanID       string `json:"spanId"`
	ParentSpanID string `json:"parentSpanId"`
	Name         string `json:"name"`
	Kind         int    `json:"kind"`
	Attributes   []struct {
		Key   string `json:"key"`
		Value struct {
			StringValue *string `json:"stringValue"`
			IntValue    *string `json:"intValue"`
		} `json:"value"`
	} `json:"attributes"`
	Status struct {
		Code int `json:"code"`
	} `json:"status"`
}

func (s exportedSpan) attr(key string) string {
	for _, a := range s.Attributes {
		if a.Key == key {
			if a.Value.StringValue != nil {
				return *a.Value.StringValue
			}
			if a.Value.IntValue != nil {
				return *a.Value.IntValue
			}
		}
	}
	return ""
}

// End to end through the dispatch loop: a classifier that fails then one that answers, a
// two-key provider rate-limited on both keys, a fallback that overflows and one that
// answers. Each classifier call and each upstream attempt is its own span with its outcome.
func TestOTLPSpanPerUpstreamAndClassifierAttempt(t *testing.T) {
	const canary = "CANARY_PROMPT_attempts_5d1e"

	var colMu sync.Mutex
	var payloads [][]byte
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		colMu.Lock()
		payloads = append(payloads, b)
		colMu.Unlock()
	}))
	defer collector.Close()

	models := func(id string, w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"` + id + `"}]}`))
			return true
		}
		return false
	}
	clfBad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if models("c", w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusInternalServerError)
		w.Write(body) // echoes the prompt excerpt
	}))
	defer clfBad.Close()
	clfGood := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if models("c", w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[{"message":{"content":"{\"class\":\"fast\"}"}}]}`))
	}))
	defer clfGood.Close()

	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if models("m", w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write(body)
	}))
	defer limited.Close()
	// p2 and p3 are weighted fallbacks in random order: the first one hit overflows, the
	// second answers.
	var fbHits atomic.Int32
	fallback := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if models("m", w, r) {
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if fbHits.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"error":{"code":"context_length_exceeded","message":"too long"}}`))
				return
			}
			w.Write([]byte(`{"id":"x","model":"m","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
		}))
	}
	fbA, fbB := fallback(), fallback()
	defer fbA.Close()
	defer fbB.Close()

	rawYAML := `
version: 1
server:
  allow_anonymous: true
telemetry:
  otlp:
    enabled: true
    endpoint: ` + collector.URL + `
providers:
  clfbad: { endpoint: { engine: llamacpp, dialects: [openai], base_url: ` + clfBad.URL + ` }, local: true, discover: true }
  clfgood: { endpoint: { engine: llamacpp, dialects: [openai], base_url: ` + clfGood.URL + ` }, local: true, discover: true }
  p1:
    endpoint:
      dialects: [openai]
      base_url: ` + limited.URL + `
    local: true
    keys: ["k1", "k2"]
    passthrough: ["m"]
  p2: { endpoint: { dialects: [openai], base_url: ` + fbA.URL + ` }, local: true, passthrough: ["m"] }
  p3: { endpoint: { dialects: [openai], base_url: ` + fbB.URL + ` }, local: true, passthrough: ["m"] }
virtual_providers:
  virtual:
    models:
      a:
        type: complex
        classifier: { target: clfbad/c, fallbacks: [ { target: clfgood/c, weight: 100 } ] }
        catch_all: { target: p3/m }
        classes:
          - name: fast
            signals: ["quick"]
            examples: ["hi"]
            route: { target: p1/m, fallbacks: [ { target: p2/m, weight: 50 }, { target: p3/m, weight: 50 } ] }
          - { name: slow, signals: ["deep"], examples: ["design"], route: { target: p3/m } }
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

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"virtual/a","messages":[{"role":"user","content":"quick `+canary+`"}]}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from the last fallback, got %d", resp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tel.Shutdown(ctx); err != nil {
		t.Fatalf("telemetry shutdown: %v", err)
	}
	colMu.Lock()
	spans := decodeExportedSpans(t, payloads, canary)
	colMu.Unlock()

	var root exportedSpan
	var clf, ups []exportedSpan
	for _, sp := range spans {
		switch sp.Name {
		case "marv.inference":
			root = sp
		case "marv.classifier":
			clf = append(clf, sp)
		case "marv.upstream":
			ups = append(ups, sp)
		}
	}
	if root.SpanID == "" || root.attr("marv.attempts") != "4" {
		t.Fatalf("expected a root span with marv.attempts=4, got %+v", root)
	}

	if len(clf) != 2 {
		t.Fatalf("expected one classifier span per classifier call (2), got %d", len(clf))
	}
	if clf[0].attr("marv.classifier_model") != "clfbad/c" || clf[0].attr("error.type") != "classifier_http_500" || clf[0].Status.Code != 2 {
		t.Errorf("first classifier call: model=%q error.type=%q status=%d", clf[0].attr("marv.classifier_model"), clf[0].attr("error.type"), clf[0].Status.Code)
	}
	if clf[1].attr("marv.classifier_model") != "clfgood/c" || clf[1].attr("marv.classifier_choice") != "fast" || clf[1].attr("error.type") != "" {
		t.Errorf("second classifier call: model=%q choice=%q error.type=%q", clf[1].attr("marv.classifier_model"), clf[1].attr("marv.classifier_choice"), clf[1].attr("error.type"))
	}

	if len(ups) != 4 {
		t.Fatalf("expected 4 marv.upstream spans (2 keys + 2 fallbacks), got %d", len(ups))
	}
	seen := map[string]bool{}
	for i, sp := range ups {
		if sp.Kind != 3 || sp.ParentSpanID != root.SpanID || sp.TraceID != root.TraceID || seen[sp.SpanID] {
			t.Fatalf("attempt %d must be a distinct CLIENT child of the root: %+v", i+1, sp)
		}
		seen[sp.SpanID] = true
	}
	type want struct{ provider, status, errType, reason string }
	wants := []want{
		{"p1", "429", "upstream_http_429", ""},
		{"p1", "429", "upstream_http_429", "429"},
		{"", "400", "context_overflow", "429"},
		{"", "200", "", "context_overflow"},
	}
	for i, w := range wants {
		sp := ups[i]
		if (w.provider != "" && sp.attr("marv.upstream_provider") != w.provider) || sp.attr("http.response.status_code") != w.status ||
			sp.attr("error.type") != w.errType || sp.attr("marv.fallback_reason") != w.reason {
			t.Errorf("attempt %d: provider=%q status=%q error.type=%q fallback_reason=%q, want %+v", i+1,
				sp.attr("marv.upstream_provider"), sp.attr("http.response.status_code"), sp.attr("error.type"), sp.attr("marv.fallback_reason"), w)
		}
		if wantErr := w.errType != ""; wantErr != (sp.Status.Code == 2) {
			t.Errorf("attempt %d: status code %d, want ERROR=%v", i+1, sp.Status.Code, wantErr)
		}
	}
	if k1, k2 := ups[0].attr("marv.key_index"), ups[1].attr("marv.key_index"); k1 == "" || k2 == "" || k1 == k2 {
		t.Errorf("the two key tries must name different keys, got %q and %q", k1, k2)
	}
	if ups[2].attr("marv.upstream_provider") == ups[3].attr("marv.upstream_provider") {
		t.Errorf("fallback attempts must name both fallbacks: %q then %q", ups[2].attr("marv.upstream_provider"), ups[3].attr("marv.upstream_provider"))
	}
}

func decodeExportedSpans(t *testing.T, payloads [][]byte, canary string) []exportedSpan {
	t.Helper()
	var spans []exportedSpan
	for _, p := range payloads {
		if strings.Contains(string(p), canary) {
			t.Fatalf("PRIVACY: prompt text reached the collector: %s", p)
		}
		var req struct {
			ResourceSpans []struct {
				ScopeSpans []struct {
					Spans []exportedSpan `json:"spans"`
				} `json:"scopeSpans"`
			} `json:"resourceSpans"`
		}
		if err := json.Unmarshal(p, &req); err != nil {
			t.Fatalf("decode export: %v", err)
		}
		for _, rs := range req.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				spans = append(spans, ss.Spans...)
			}
		}
	}
	return spans
}

// Attempts that end the request inside the dispatch loop (here a truncated body, after a
// first-token timeout on the primary) take the request's outcome; the timed-out one is
// closed when marv moves on.
func TestOTLPAttemptSpansForTimeoutAndTruncatedBody(t *testing.T) {
	const canary = "CANARY_PROMPT_attempts_77b0"
	var colMu sync.Mutex
	var payloads [][]byte
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		colMu.Lock()
		payloads = append(payloads, b)
		colMu.Unlock()
	}))
	defer collector.Close()

	release := make(chan struct{})
	stall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"m"}]}`))
			return
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer stall.Close()
	defer close(release)
	trunc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"m"}]}`))
			return
		}
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 5000\r\n\r\n{\"partial\":1")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer trunc.Close()

	rawYAML := `
version: 1
server:
  allow_anonymous: true
  timeouts:
    ttft: 60ms
telemetry:
  otlp:
    enabled: true
    endpoint: ` + collector.URL + `
providers:
  p1: { endpoint: { dialects: [openai], base_url: ` + stall.URL + ` }, local: true, passthrough: ["m"] }
  p2: { endpoint: { dialects: [openai], base_url: ` + trunc.URL + ` }, local: true, passthrough: ["m"] }
virtual_providers:
  virtual:
    models:
      a:
        type: simple
        route: { target: p1/m, fallbacks: [ { target: p2/m, weight: 100 } ] }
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

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"virtual/a","stream":true,"messages":[{"role":"user","content":"`+canary+`"}]}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 for the truncated fallback body, got %d", resp.StatusCode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tel.Shutdown(ctx); err != nil {
		t.Fatalf("telemetry shutdown: %v", err)
	}
	colMu.Lock()
	spans := decodeExportedSpans(t, payloads, canary)
	colMu.Unlock()

	var ups []exportedSpan
	for _, sp := range spans {
		if sp.Name == "marv.upstream" {
			ups = append(ups, sp)
		}
	}
	if len(ups) != 2 {
		t.Fatalf("expected 2 attempt spans, got %d", len(ups))
	}
	if ups[0].attr("error.type") != "ttft_timeout" || ups[0].attr("http.response.status_code") != "" || ups[0].Status.Code != 2 {
		t.Errorf("timed-out attempt: error.type=%q status_code=%q status=%d", ups[0].attr("error.type"), ups[0].attr("http.response.status_code"), ups[0].Status.Code)
	}
	if ups[1].attr("error.type") != "upstream_read_error" || ups[1].attr("http.response.status_code") != "200" || ups[1].Status.Code != 2 {
		t.Errorf("truncated attempt: error.type=%q status_code=%q status=%d", ups[1].attr("error.type"), ups[1].attr("http.response.status_code"), ups[1].Status.Code)
	}
	if ups[1].attr("marv.fallback_reason") == "" {
		t.Errorf("fallback attempt must say why marv moved on")
	}
}
