package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

// sseUpstream serves /v1/models with model and answers inference with the given raw SSE
// chunks, flushing each (an empty chunk means "sleep 30ms"), then closes the stream.
func sseUpstream(t *testing.T, model string, chunks ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"` + model + `"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for _, c := range chunks {
			if c == "" {
				time.Sleep(30 * time.Millisecond)
				continue
			}
			_, _ = w.Write([]byte(c))
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// jsonUpstream serves /v1/models with model and answers inference with a fixed 200 body.
func jsonUpstream(t *testing.T, model, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"` + model + `"}]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newReviewTestServer(t *testing.T, rawYAML string) (*httptest.Server, *telemetry.Collector) {
	t.Helper()
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("config load: %v", err)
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
	t.Cleanup(srv.Close)
	return srv, tel
}

func postJSON(t *testing.T, url, body string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

const (
	oaiRole = `data: {"id":"c","model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}` + "\n\n"
	oaiText = `data: {"id":"c","model":"m","choices":[{"index":0,"delta":{"content":"half"},"finish_reason":null}]}` + "\n\n"
	oaiStop = `data: {"id":"c","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" + "data: [DONE]\n\n"

	anthStart = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"model\":\"c\",\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n"
	anthText  = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"half\"}}\n\n"
	anthError = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n"
)

func TestCrossDialectTruncatedStreamIsAFailure(t *testing.T) {
	oai := sseUpstream(t, "m", oaiRole, oaiText) // no finish_reason, no [DONE]
	anth := sseUpstream(t, "c", anthStart, anthText)
	srv, tel := newReviewTestServer(t, `
version: 2
server:
  allow_anonymous: true
providers:
  oai:
    endpoint:
      base_url: `+oai.URL+`
    passthrough: ["m"]
  anth:
    endpoint:
      dialects: [anthropic]
      base_url: `+anth.URL+`
    keys: ["k"]
    passthrough: ["c"]
`)

	resp, body := postJSON(t, srv.URL+"/v1/messages", `{"model":"oai/m","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected the committed 200, got %d", resp.StatusCode)
	}
	if strings.Contains(body, "message_stop") || !strings.Contains(body, "event: error") {
		t.Fatalf("truncated stream presented as a completion:\n%s", body)
	}
	if rec := tel.RingBuffer().Recent(1)[0]; rec.StatusCode != http.StatusBadGateway || !strings.Contains(rec.Error, "terminal event") {
		t.Fatalf("expected the attempt recorded as a 502 truncation, got status=%d error=%q", rec.StatusCode, rec.Error)
	}

	_, body = postJSON(t, srv.URL+"/v1/chat/completions", `{"model":"anth/c","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if strings.Contains(body, `"finish_reason":"stop"`) || !strings.Contains(body, `"error"`) {
		t.Fatalf("truncated stream presented as a completion:\n%s", body)
	}
	if rec := tel.RingBuffer().Recent(1)[0]; rec.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected the attempt recorded as a 502, got %d (%q)", rec.StatusCode, rec.Error)
	}
}

func TestCrossDialectInBandStreamErrors(t *testing.T) {
	failing := sseUpstream(t, "c", anthError)                       // error before any content
	lateFail := sseUpstream(t, "c", anthStart, anthText, anthError) // error after commit
	good := sseUpstream(t, "m", oaiRole, oaiText, oaiStop)
	srv, tel := newReviewTestServer(t, `
version: 2
server:
  allow_anonymous: true
providers:
  failing:
    endpoint:
      dialects: [anthropic]
      base_url: `+failing.URL+`
    keys: ["k"]
    passthrough: ["c"]
  late:
    endpoint:
      dialects: [anthropic]
      base_url: `+lateFail.URL+`
    keys: ["k"]
    passthrough: ["c"]
  good:
    endpoint:
      base_url: `+good.URL+`
    passthrough: ["m"]
virtual_providers:
  virtual:
    models:
      fb:
        type: simple
        route:
          target: failing/c
          fallbacks:
            - target: good/m
              weight: 100
`)

	resp, body := postJSON(t, srv.URL+"/v1/chat/completions", `{"model":"virtual/fb","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Marv-Model") != "good/m" || !strings.Contains(body, "half") {
		t.Fatalf("expected pre-commit fallback to good/m, got %d model=%q body=%s", resp.StatusCode, resp.Header.Get("X-Marv-Model"), body)
	}

	_, body = postJSON(t, srv.URL+"/v1/chat/completions", `{"model":"late/c","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if !strings.Contains(body, `"busy"`) {
		t.Fatalf("expected the client to receive the error chunk, got %s", body)
	}
	if rec := tel.RingBuffer().Recent(1)[0]; rec.StatusCode != http.StatusBadGateway || !strings.Contains(rec.Error, "busy") {
		t.Fatalf("post-commit in-band error recorded as status=%d error=%q", rec.StatusCode, rec.Error)
	}
}

func TestCrossDialectUntranslatableRequestFallsBack(t *testing.T) {
	oai := jsonUpstream(t, "m", `{"choices":[{"index":0,"message":{"role":"assistant","content":"from oai"},"finish_reason":"stop"}]}`)
	anth := jsonUpstream(t, "c", `{"id":"x","type":"message","role":"assistant","model":"c","content":[{"type":"text","text":"from anth"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	srv, tel := newReviewTestServer(t, `
version: 2
server:
  allow_anonymous: true
providers:
  oai:
    endpoint:
      base_url: `+oai.URL+`
    passthrough: ["m"]
  anth:
    endpoint:
      dialects: [anthropic]
      base_url: `+anth.URL+`
    keys: ["k"]
    passthrough: ["c"]
virtual_providers:
  virtual:
    models:
      fb:
        type: simple
        route:
          target: oai/m
          fallbacks:
            - target: anth/c
              weight: 100
`)
	// A PDF document block cannot be expressed for the OpenAI target but passes natively.
	doc := `"max_tokens":8,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBER"}},{"type":"text","text":"summarise"}]}]}`

	resp, body := postJSON(t, srv.URL+"/v1/messages", `{"model":"virtual/fb",`+doc)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "from anth") {
		t.Fatalf("expected fallback to the native Anthropic target, got %d %s", resp.StatusCode, body)
	}

	resp, body = postJSON(t, srv.URL+"/v1/messages", `{"model":"oai/m",`+doc)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "cannot be translated") {
		t.Fatalf("expected 400 when no candidate can take the request, got %d %s", resp.StatusCode, body)
	}
	if rec := tel.RingBuffer().Recent(1)[0]; rec.UpstreamDialect != "openai" || !rec.Translated {
		t.Fatalf("decision record lacks the attempted dialect: upstream_dialect=%q translated=%v", rec.UpstreamDialect, rec.Translated)
	}
}

func TestCrossDialectMalformedSuccessFallsBack(t *testing.T) {
	bad := jsonUpstream(t, "m", `{"error":{"message":"boom"}}`)
	good := jsonUpstream(t, "m", `{"choices":[{"index":0,"message":{"role":"assistant","content":"fine"},"finish_reason":"stop"}]}`)
	srv, _ := newReviewTestServer(t, `
version: 2
server:
  allow_anonymous: true
providers:
  bad:
    endpoint:
      base_url: `+bad.URL+`
    passthrough: ["m"]
  good:
    endpoint:
      base_url: `+good.URL+`
    passthrough: ["m"]
virtual_providers:
  virtual:
    models:
      fb:
        type: simple
        route:
          target: bad/m
          fallbacks:
            - target: good/m
              weight: 100
`)
	resp, body := postJSON(t, srv.URL+"/v1/messages", `{"model":"virtual/fb","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Marv-Model") != "good/m" || !strings.Contains(body, "fine") {
		t.Fatalf("expected a 200-with-error-body to fall back to good/m, got %d model=%q %s", resp.StatusCode, resp.Header.Get("X-Marv-Model"), body)
	}
}

func TestCrossDialectKeepalivesHoldStreamIdle(t *testing.T) {
	// Six keepalive comments 30ms apart (180ms of no data events) under a 100ms stream_idle.
	chunks := []string{oaiRole}
	for i := 0; i < 6; i++ {
		chunks = append(chunks, "", ": OPENROUTER PROCESSING\n\n")
	}
	chunks = append(chunks, oaiText, oaiStop)
	oai := sseUpstream(t, "m", chunks...)
	srv, tel := newReviewTestServer(t, `
version: 2
server:
  allow_anonymous: true
  timeouts:
    ttft: 5s
    stream_idle: 100ms
providers:
  oai:
    endpoint:
      base_url: `+oai.URL+`
    passthrough: ["m"]
`)
	_, body := postJSON(t, srv.URL+"/v1/messages", `{"model":"oai/m","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if !strings.Contains(body, "message_stop") {
		t.Fatalf("stream killed by stream_idle despite upstream keepalives:\n%s", body)
	}
	if !strings.Contains(body, "event: ping") {
		t.Fatalf("upstream keepalives not forwarded to the client:\n%s", body)
	}
	if rec := tel.RingBuffer().Recent(1)[0]; rec.StatusCode != http.StatusOK {
		t.Fatalf("expected a clean 200, got %d (%q)", rec.StatusCode, rec.Error)
	}
}

// modelsOnlyUpstream serves /v1/models and hands inference requests to infer.
func modelsOnlyUpstream(t *testing.T, model string, infer http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"` + model + `"}]}`))
			return
		}
		infer(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestCrossDialectUntranslatableDoesNotMaskRetryableFailure(t *testing.T) {
	// A native Anthropic candidate that would accept the request fails for a retryable
	// reason; the only other candidate cannot be sent the request. The client must see the
	// retryable failure (504 / 502), not a 400 blaming its request.
	stall := modelsOnlyUpstream(t, "c", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		// Drain the body so the server notices the client hanging up.
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	hangup := modelsOnlyUpstream(t, "c", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	})
	oai := jsonUpstream(t, "m", `{"choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}]}`)
	srv, tel := newReviewTestServer(t, `
version: 2
server:
  allow_anonymous: true
  timeouts:
    ttft: 60ms
    ttft_per_1k_tokens: 0ms
providers:
  stall:
    endpoint:
      dialects: [anthropic]
      base_url: `+stall.URL+`
    keys: ["k"]
    passthrough: ["c"]
  hangup:
    endpoint:
      dialects: [anthropic]
      base_url: `+hangup.URL+`
    keys: ["k"]
    passthrough: ["c"]
  oai:
    endpoint:
      base_url: `+oai.URL+`
    passthrough: ["m"]
virtual_providers:
  virtual:
    models:
      slow_then_untranslatable:
        type: simple
        route:
          target: stall/c
          fallbacks:
            - target: oai/m
              weight: 100
      down_then_untranslatable:
        type: simple
        route:
          target: hangup/c
          fallbacks:
            - target: oai/m
              weight: 100
`)
	doc := `"max_tokens":8,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBER"}}]}]}`

	resp, body := postJSON(t, srv.URL+"/v1/messages", `{"model":"virtual/slow_then_untranslatable","stream":true,`+doc)
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("TTFT timeout then untranslatable: expected 504, got %d %s", resp.StatusCode, body)
	}
	resp, body = postJSON(t, srv.URL+"/v1/messages", `{"model":"virtual/down_then_untranslatable",`+doc)
	if resp.StatusCode != http.StatusBadGateway || strings.Contains(body, "translate") {
		t.Fatalf("transport error then untranslatable: expected the transport 502, got %d %s", resp.StatusCode, body)
	}
	if rec := tel.RingBuffer().Recent(1)[0]; rec.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected the record to carry the transport 502, got %d (%q)", rec.StatusCode, rec.Error)
	}
}

func TestCrossDialectUntranslatableClientMessageHidesInternals(t *testing.T) {
	oai := jsonUpstream(t, "m", `{"choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}]}`)
	srv, tel := newReviewTestServer(t, `
version: 2
server:
  allow_anonymous: true
providers:
  oai:
    endpoint:
      base_url: `+oai.URL+`
    passthrough: ["m"]
`)
	// tool_choice names a tool that only exists as a dropped server tool.
	resp, body := postJSON(t, srv.URL+"/v1/messages", `{"model":"oai/m","max_tokens":8,
		"tools":[{"type":"web_search_20250305","name":"secret_tool_name"}],
		"tool_choice":{"type":"tool","name":"secret_tool_name"},
		"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d %s", resp.StatusCode, body)
	}
	if strings.Contains(body, "oai/m") || strings.Contains(body, "secret_tool_name") {
		t.Fatalf("client message echoes internal IDs or request content: %s", body)
	}
	if !strings.Contains(body, "anthropic request to openai") || !strings.Contains(body, "tool_choice") {
		t.Fatalf("client message should name the dialect pair and the reason: %s", body)
	}
	if rec := tel.RingBuffer().Recent(1)[0]; !strings.Contains(rec.Error, "oai/m") {
		t.Fatalf("decision record should keep the canonical ID, got %q", rec.Error)
	}

	// An unsupported type is named, but bounded.
	long := strings.Repeat("x", 500)
	_, body = postJSON(t, srv.URL+"/v1/messages", `{"model":"oai/m","max_tokens":8,"messages":[{"role":"user","content":[{"type":"`+long+`"}]}]}`)
	if strings.Contains(body, long) || !strings.Contains(body, "content block type") {
		t.Fatalf("unsupported type should be named but bounded: %s", body)
	}
}
