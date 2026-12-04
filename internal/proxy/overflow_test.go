package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
		{"vllm_decoder_prompt", `{"object":"error","message":"The decoder prompt (length 40000) is longer than the maximum model length of 32768. Make sure that ` + "`max_model_len`" + ` is no smaller than the number of text tokens.","type":"BadRequestError","code":400}`, true},
		{"vllm_prompt_plus_completion", `{"object":"error","message":"This model's maximum context length is 32768 tokens. However, you requested 40000 tokens (30000 in the messages, 10000 in the completion). Please reduce the length of the messages or completion.","type":"BadRequestError","code":400}`, true},
		{"llamacpp_new_wording", `{"error":{"code":400,"message":"the request exceeds the available context size, try increasing it","type":"invalid_request_error"}}`, true},
		{"openrouter_endpoint", `{"error":{"message":"This endpoint's maximum context length is 131072 tokens. However, you requested about 140000 tokens.","code":400}}`, true},
		{"class_prefixed", `{"error":{"message":"litellm.BadRequestError: prompt is too long: 210000 tokens > 200000 maximum"}}`, true},
		{"error_as_string", `{"error":"context length exceeded"}`, true},
		// Anthropic prompt + max_tokens overflow (body as returned by the API, quoted in
		// slopus/happy#73 and Aider-AI/aider#3618).
		{"anthropic_prompt_plus_max_tokens", "{\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"input length and `max_tokens` exceed context limit: 188240 + 21333 > 200000, decrease input length or `max_tokens` and try again\"},\"request_id\":\"req_x\"}", true},
		{"vllm_input_length", `{"object":"error","message":"Input length (40000) exceeds model's maximum context length (32768).","type":"BadRequestError","code":400}`, true},
		{"anthropic_output_cap", `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens: 100000 > 64000, which is the maximum allowed number of output tokens for claude-opus-5-5"}}`, false},
		{"anthropic_phrase_echoed", "{\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"messages.0.content: unexpected value 'why: input length and `max_tokens` exceed context limit: 1 + 2 > 3'\"}}", false},
		// Review false positives: ordinary client errors must be relayed, not retried elsewhere.
		{"stop_sequence_tokens", `{"error":{"type":"invalid_request_error","message":"Invalid 'stop': too many tokens in stop sequence"}}`, false},
		{"max_tokens_cap", `{"error":{"type":"invalid_request_error","message":"max_tokens must be <= the maximum number of tokens"}}`, false},
		{"output_budget_only", `{"object":"error","message":"max_tokens is too large: 100000. This model's maximum context length is 32768 tokens and your request has 120 input tokens (100000 > 32768 - 120).","type":"BadRequestError","code":400}`, false},
		{"echoed_input", `{"error":{"type":"invalid_request_error","message":"1 validation error for ChatCompletionRequest: unexpected field, 'input': {'messages':[{'content':'why do I get prompt is too long?'}]}"}}`, false},
		{"detail_array_echo", `{"detail":[{"type":"value_error","loc":["body"],"msg":"bad value","input":"too many tokens context length exceeded"}]}`, false},
		{"detail_array_echo_prompt", `{"detail":[{"msg":"bad","input":"prompt is too long: please help"}]}`, false},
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
version: 2
server:
  allow_anonymous: true
providers:
  p1:
    endpoint:
      dialects: [openai]
      base_url: ` + primarySrv.URL + `
    local: true
    keys: ["k1", "k2"]
    passthrough: ["small-ctx"]
  p2:
    endpoint:
      dialects: [openai]
      base_url: ` + fallbackSrv.URL + `
    local: true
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

// overflowMaskFixture wires three local upstreams: pA always answers with a context-overflow
// 400, pB behaves per bMode, and pC answers 200. Each call gets fresh servers and state.
func overflowMaskFixture(t *testing.T, bMode string) (*httptest.Server, *telemetry.Collector) {
	t.Helper()
	modelsOr := func(id string, h func(w http.ResponseWriter)) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				w.Write([]byte(`{"data":[{"id":"` + id + `"}]}`))
				return
			}
			h(w)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	a := modelsOr("small", func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":{"code":"context_length_exceeded","message":"This model's maximum context length is 8192 tokens."}}`))
	})
	b := modelsOr("big", func(w http.ResponseWriter) {
		switch bMode {
		case "die":
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
		case "503":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"error":{"message":"big is overloaded"}}`))
		}
	})
	c := modelsOr("ok", func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"c","model":"ok","choices":[{"message":{"role":"assistant","content":"c ok"}}]}`))
	})
	prov := func(name, url, model string) string {
		return "  " + name + ":\n    endpoint:\n      dialects: [openai]\n      base_url: " + url + "\n    local: true\n    passthrough: [\"" + model + "\"]\n"
	}
	rawYAML := `
version: 2
server:
  allow_anonymous: true
providers:
` + prov("pA", a.URL, "small") + prov("pB", b.URL, "big") + prov("pC", c.URL, "ok") + `
virtual_providers:
  virtual:
    models:
      a-then-b:
        type: simple
        route:
          target: pA/small
          fallbacks:
            - target: pB/big
              weight: 100
      b-then-a:
        type: simple
        route:
          target: pB/big
          fallbacks:
            - target: pA/small
              weight: 100
      chain:
        type: simple
        route:
          target: pA/small
          local_fallback: pB/big
          fallbacks:
            - target: pC/ok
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
	t.Cleanup(srv.Close)
	return srv, tel
}

func postModel(t *testing.T, srv *httptest.Server, model string) (int, string) {
	t.Helper()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, string(b)
}

// Regression: an overflow 400 is relayed only when every attempted candidate overflowed;
// a retryable failure on any candidate wins, whatever the candidate order.
func TestContextOverflowDoesNotMaskRetryableFailure(t *testing.T) {
	t.Run("overflow_then_transport_error", func(t *testing.T) {
		srv, _ := overflowMaskFixture(t, "die")
		status, body := postModel(t, srv, "virtual/a-then-b")
		if status != http.StatusBadGateway || strings.Contains(body, "context") {
			t.Fatalf("expected 502 for the dead fallback, got %d %s", status, body)
		}
	})
	t.Run("503_then_overflow", func(t *testing.T) {
		srv, _ := overflowMaskFixture(t, "503")
		status, body := postModel(t, srv, "virtual/b-then-a")
		if status != http.StatusServiceUnavailable || !strings.Contains(body, "big is overloaded") {
			t.Fatalf("expected the primary's 503 relayed, got %d %s", status, body)
		}
	})
}

// Regression: marv_fallbacks_total labels each hop with the failure of the candidate just
// abandoned, not a status left over from an earlier candidate.
func TestFallbackReasonIsPerCandidate(t *testing.T) {
	srv, tel := overflowMaskFixture(t, "die")
	// :local-only puts local_fallback strictly first, so the order is pA, pB, pC.
	if status, body := postModel(t, srv, "virtual/chain:local-only"); status != http.StatusOK {
		t.Fatalf("expected 200 from pC/ok, got %d %s", status, body)
	}
	fams, err := tel.Registry().Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	got := map[string]float64{}
	for _, f := range fams {
		if f.GetName() != "marv_fallbacks_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "reason" {
					got[l.GetValue()] += m.GetCounter().GetValue()
				}
			}
		}
	}
	if got["context_overflow"] != 1 || got["transport_error"] != 1 || len(got) != 2 {
		t.Fatalf("expected one context_overflow and one transport_error fallback, got %v", got)
	}
}

// Regression: a streaming request whose upstream answers with an SSE-framed overflow 400
// and then holds the connection open must still fall back within the stream deadlines
// (TTFT, or stream_idle when no TTFT is configured) instead of hanging on the body read.
func TestStreamingOverflow400HeldOpenFallsBack(t *testing.T) {
	for _, tc := range []struct{ name, timeouts string }{
		{"ttft", "    ttft: 300ms\n"},
		{"stream_idle_only", "    stream_idle: 300ms\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			defer close(release)
			a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/models" {
					w.Write([]byte(`{"data":[{"id":"small"}]}`))
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte("event: error\ndata: {\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"too long\"}}\n\n"))
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}))
			defer a.Close()
			b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/models" {
					w.Write([]byte(`{"data":[{"id":"big"}]}`))
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.Write([]byte("data: {\"id\":\"b\",\"model\":\"big\",\"choices\":[{\"delta\":{\"content\":\"big ok\"}}]}\n\ndata: [DONE]\n\n"))
			}))
			defer b.Close()
			rawYAML := `
version: 2
server:
  allow_anonymous: true
  timeouts:
` + tc.timeouts + `providers:
  pA:
    endpoint:
      dialects: [openai]
      base_url: ` + a.URL + `
    local: true
    passthrough: ["small"]
  pB:
    endpoint:
      dialects: [openai]
      base_url: ` + b.URL + `
    local: true
    passthrough: ["big"]
virtual_providers:
  virtual:
    models:
      r:
        type: simple
        route:
          target: pA/small
          fallbacks:
            - target: pB/big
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
			srv := httptest.NewServer(New(rt, cat, telemetry.New(cfg.Telemetry, nil)).DataHandler())
			defer srv.Close()

			client := &http.Client{Timeout: 5 * time.Second}
			started := time.Now()
			resp, err := client.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"virtual/r","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				t.Fatalf("request hung or failed after %s: %v", time.Since(started), err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Marv-Model") != "pB/big" || !strings.Contains(string(body), "big ok") {
				t.Fatalf("expected fallback stream from pB/big, got %d model=%q body=%s", resp.StatusCode, resp.Header.Get("X-Marv-Model"), body)
			}
			if el := time.Since(started); el > 3*time.Second {
				t.Fatalf("fallback took %s; the 400 body read was not bounded", el)
			}
		})
	}
}

func TestErrorPayloadExtractsFirstSSEEvent(t *testing.T) {
	body := []byte("event: error\r\ndata: {\"type\":\"error\",\r\ndata: \"error\":{\"type\":\"invalid_request_error\"}}\r\n\r\ndata: later\n\n")
	got := string(errorPayload(body, "text/event-stream; charset=utf-8"))
	if got != "{\"type\":\"error\",\n\"error\":{\"type\":\"invalid_request_error\"}}" {
		t.Fatalf("unexpected payload %q", got)
	}
	if string(errorPayload([]byte(`{"a":1}`), "application/json")) != `{"a":1}` {
		t.Fatalf("non-SSE body must pass through")
	}
}
