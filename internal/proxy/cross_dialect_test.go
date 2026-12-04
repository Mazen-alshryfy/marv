package proxy

import (
	"bufio"
	"context"
	"encoding/json"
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

func TestCrossDialectNonStreamingBidirectional(t *testing.T) {
	var mu sync.Mutex
	var lastAnthReq, lastOAIReq struct {
		path    string
		xAPIKey string
		authz   string
		version string
		body    string
	}

	anthUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"claude-opus-5-5"}]}`))
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastAnthReq.path = r.URL.Path
		lastAnthReq.xAPIKey = r.Header.Get("x-api-key")
		lastAnthReq.authz = r.Header.Get("Authorization")
		lastAnthReq.version = r.Header.Get("anthropic-version")
		lastAnthReq.body = string(b)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{
			"id": "msg_from_anth",
			"type": "message",
			"role": "assistant",
			"model": "claude-opus-5-5",
			"content": [
				{"type": "thinking", "thinking": "brief thought", "signature": "sig"},
				{"type": "text", "text": "Hello from Anthropic!"}
			],
			"stop_reason": "end_turn",
			"stop_sequence": null,
			"usage": {"input_tokens": 12, "output_tokens": 7}
		}`))
	}))
	defer anthUpstream.Close()

	oaiUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"qwen3.8-27b"}]}`))
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastOAIReq.path = r.URL.Path
		lastOAIReq.xAPIKey = r.Header.Get("x-api-key")
		lastOAIReq.authz = r.Header.Get("Authorization")
		lastOAIReq.version = r.Header.Get("anthropic-version")
		lastOAIReq.body = string(b)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{
			"id": "chatcmpl-from-oai",
			"object": "chat.completion",
			"created": 1700000000,
			"model": "qwen3.8-27b",
			"choices": [{
				"index": 0,
				"message": {"role": "assistant", "content": "Hello from OpenAI!"},
				"finish_reason": "stop"
			}],
			"usage": {"prompt_tokens": 15, "completion_tokens": 5, "total_tokens": 20}
		}`))
	}))
	defer oaiUpstream.Close()

	rawYAML := `
version: 1
server:
  allow_anonymous: true
  response_model_mode: requested
providers:
  anth:
    type: anthropic-compatible
    dialect: anthropic
    local: false
    base_url: ` + anthUpstream.URL + `
    keys: ["anth-secret"]
    passthrough: ["claude-opus-5-5"]
  oai:
    type: openai
    dialect: openai
    local: true
    base_url: ` + oaiUpstream.URL + `
    keys: ["oai-secret"]
    passthrough: ["qwen3.8-27b"]
virtual_providers:
  virtual:
    models:
      to_anth:
        type: simple
        route:
          target: anth/claude-opus-5-5
      to_oai:
        type: simple
        route:
          target: oai/qwen3.8-27b
`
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
	defer srv.Close()

	// 1. OpenAI client -> Anthropic-only provider via virtual/to_anth
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{
		"model": "virtual/to_anth",
		"messages": [
			{"role": "system", "content": "You are helpful."},
			{"role": "user", "content": "Hi"}
		]
	}`))
	if err != nil {
		t.Fatalf("post openai->anth: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Marv-Model") != "anth/claude-opus-5-5" {
		t.Fatalf("unexpected X-Marv-Model: %q", resp.Header.Get("X-Marv-Model"))
	}
	mu.Lock()
	gotAnth := lastAnthReq
	mu.Unlock()
	if gotAnth.path != "/v1/messages" || gotAnth.xAPIKey != "anth-secret" || gotAnth.authz != "" || gotAnth.version != "2023-06-01" {
		t.Fatalf("unexpected upstream anthropic request headers/path: %+v", gotAnth)
	}
	var oaiOut struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Role             string `json:"role"`
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &oaiOut); err != nil {
		t.Fatalf("decode openai response: %v (%s)", err, body)
	}
	if oaiOut.Object != "chat.completion" || oaiOut.Model != "virtual/to_anth" || len(oaiOut.Choices) != 1 ||
		oaiOut.Choices[0].Message.Content != "Hello from Anthropic!" || oaiOut.Choices[0].Message.ReasoningContent != "brief thought" {
		t.Fatalf("unexpected translated openai response: %+v", oaiOut)
	}
	recs := tel.RingBuffer().Recent(1)
	if len(recs) != 1 || !recs[0].Translated || recs[0].ClientDialect != "openai" || recs[0].UpstreamDialect != "anthropic" {
		t.Fatalf("expected decision record with translated=true openai->anthropic, got %+v", recs)
	}

	// 2. Anthropic client -> OpenAI-only provider via virtual/to_oai
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(`{
		"model": "virtual/to_oai",
		"max_tokens": 64,
		"system": "Be brief.",
		"messages": [{"role": "user", "content": "Hi"}]
	}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post anth->oai: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp2.StatusCode, body2)
	}
	mu.Lock()
	gotOAI := lastOAIReq
	mu.Unlock()
	if gotOAI.path != "/v1/chat/completions" || gotOAI.authz != "Bearer oai-secret" || gotOAI.xAPIKey != "" || gotOAI.version != "" {
		t.Fatalf("unexpected upstream openai request headers/path: %+v", gotOAI)
	}
	var anthOut struct {
		ID         string `json:"id"`
		Type       string `json:"type"`
		Role       string `json:"role"`
		Model      string `json:"model"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(body2, &anthOut); err != nil {
		t.Fatalf("decode anthropic response: %v (%s)", err, body2)
	}
	if anthOut.Type != "message" || anthOut.Model != "virtual/to_oai" || anthOut.StopReason != "end_turn" ||
		len(anthOut.Content) != 1 || anthOut.Content[0].Text != "Hello from OpenAI!" {
		t.Fatalf("unexpected translated anthropic response: %+v", anthOut)
	}
	recs2 := tel.RingBuffer().Recent(1)
	if len(recs2) != 1 || !recs2[0].Translated || recs2[0].ClientDialect != "anthropic" || recs2[0].UpstreamDialect != "openai" {
		t.Fatalf("expected decision record with translated=true anthropic->openai, got %+v", recs2)
	}

	// 3. :local-only still refuses cross-dialect route to non-local anth provider!
	resp3, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{
		"model": "virtual/to_anth:local-only",
		"messages": [{"role": "user", "content": "secret"}]
	}`))
	if err != nil {
		t.Fatalf("post local-only: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for :local-only against non-local cross-dialect target, got %d", resp3.StatusCode)
	}
}

func TestCrossDialectStreamingBidirectionalAndPreCommitFallback(t *testing.T) {
	// Slow OpenAI upstream that only sends SSE comment keepalives past the TTFT deadline.
	slowOAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"slow"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		w.WriteHeader(http.StatusOK)
		for i := 0; i < 20; i++ {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(15 * time.Millisecond):
				_, _ = w.Write([]byte(": keepalive\n\n"))
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	}))
	defer slowOAI.Close()

	// Fast OpenAI upstream returning a streaming response (for Anthropic client).
	fastOAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"fast"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`data: {"id":"c-fast","model":"fast","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}` + "\n\n",
			`data: {"id":"c-fast","model":"fast","choices":[{"index":0,"delta":{"content":"Fallback "},"finish_reason":null}]}` + "\n\n",
			`data: {"id":"c-fast","model":"fast","choices":[{"index":0,"delta":{"content":"works!"},"finish_reason":null}]}` + "\n\n",
			`data: {"id":"c-fast","model":"fast","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n",
			`data: [DONE]` + "\n\n",
		}
		for _, c := range chunks {
			_, _ = w.Write([]byte(c))
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer fastOAI.Close()

	// Anthropic upstream returning a streaming response (for OpenAI client).
	fastAnth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"claude-fast"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		events := []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m-fast\",\"model\":\"claude-fast\",\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n",
			"event: ping\ndata: {\"type\":\"ping\"}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Streamed \"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"OK\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}
		for _, ev := range events {
			_, _ = w.Write([]byte(ev))
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer fastAnth.Close()

	rawYAML := `
version: 1
server:
  allow_anonymous: true
  response_model_mode: requested
  timeouts:
    ttft: 60ms
    ttft_per_1k_tokens: 0ms
providers:
  slow_oai:
    type: openai
    dialect: openai
    local: true
    base_url: ` + slowOAI.URL + `
    passthrough: ["slow"]
  fast_oai:
    type: openai
    dialect: openai
    local: true
    base_url: ` + fastOAI.URL + `
    passthrough: ["fast"]
  fast_anth:
    type: anthropic-compatible
    dialect: anthropic
    local: false
    base_url: ` + fastAnth.URL + `
    keys: ["k"]
    passthrough: ["claude-fast"]
virtual_providers:
  virtual:
    models:
      fb_stream:
        type: simple
        route:
          target: slow_oai/slow
          fallbacks:
            - target: fast_oai/fast
              weight: 100
      anth_stream:
        type: simple
        route:
          target: fast_anth/claude-fast
`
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
	srv := httptest.NewServer(New(rt, cat, telemetry.New(cfg.Telemetry, nil)).DataHandler())
	defer srv.Close()

	// 1. Anthropic client -> virtual/fb_stream: slow_oai times out pre-commit despite keepalives,
	// falls back cleanly to fast_oai, and streams valid Anthropic SSE!
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(`{
		"model": "virtual/fb_stream",
		"max_tokens": 32,
		"stream": true,
		"messages": [{"role": "user", "content": "hi"}]
	}`))
	if err != nil {
		t.Fatalf("post anth stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200 after TTFT fallback, got %d: %s", resp.StatusCode, b)
	}
	if resp.Header.Get("X-Marv-Model") != "fast_oai/fast" {
		t.Fatalf("expected fallback to fast_oai/fast, got %q", resp.Header.Get("X-Marv-Model"))
	}
	sr := dialect.NewSSEReader(bufio.NewReader(resp.Body), 1024*1024)
	var text strings.Builder
	sawStop := false
	for {
		evName, data, rErr := sr.Next()
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			t.Fatalf("read anth SSE: %v", rErr)
		}
		if evName == "content_block_delta" {
			var p struct {
				Delta struct {
					Text string `json:"text"`
				} `json:"delta"`
			}
			_ = json.Unmarshal(data, &p)
			text.WriteString(p.Delta.Text)
		}
		if evName == "message_stop" {
			sawStop = true
		}
	}
	if !sawStop || text.String() != "Fallback works!" {
		t.Fatalf("unexpected translated Anthropic stream: sawStop=%v text=%q", sawStop, text.String())
	}

	// 2. OpenAI client -> virtual/anth_stream: Anthropic upstream streamed & translated to OpenAI SSE!
	resp2, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{
		"model": "virtual/anth_stream",
		"stream": true,
		"messages": [{"role": "user", "content": "hi"}]
	}`))
	if err != nil {
		t.Fatalf("post oai stream: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp2.Body)
		t.Fatalf("expected 200, got %d: %s", resp2.StatusCode, b)
	}
	sr2 := dialect.NewSSEReader(bufio.NewReader(resp2.Body), 1024*1024)
	var oaiText strings.Builder
	sawDone := false
	for {
		_, data, rErr := sr2.Next()
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			t.Fatalf("read oai SSE: %v", rErr)
		}
		if string(data) == "[DONE]" {
			sawDone = true
			continue
		}
		var chunk struct {
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(data, &chunk); err != nil {
			t.Fatalf("unmarshal chunk: %v", err)
		}
		if chunk.Model != "virtual/anth_stream" {
			t.Fatalf("expected requested model in translated SSE chunk, got %q", chunk.Model)
		}
		if len(chunk.Choices) > 0 {
			oaiText.WriteString(chunk.Choices[0].Delta.Content)
		}
	}
	if !sawDone || oaiText.String() != "Streamed OK" {
		t.Fatalf("unexpected translated OpenAI stream: sawDone=%v text=%q", sawDone, oaiText.String())
	}
}

func TestCrossDialectErrorTranslationAndCorruptUpstreamResponse(t *testing.T) {
	oaiErrServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"bad"},{"id":"rl"},{"id":"corrupt"}]}`))
			return
		}
		b, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(string(b), `"bad"`):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"message":"invalid parameter","type":"invalid_request_error"}}`))
		case strings.Contains(string(b), `"rl"`):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":{"message":"rate limited","type":"rate_limit_error"}}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`not-valid-json`))
		}
	}))
	defer oaiErrServer.Close()

	rawYAML := `
version: 1
server:
  allow_anonymous: true
providers:
  oai:
    type: openai
    dialect: openai
    local: true
    base_url: ` + oaiErrServer.URL + `
    passthrough: ["bad", "rl", "corrupt"]
`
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
	srv := httptest.NewServer(New(rt, cat, telemetry.New(cfg.Telemetry, nil)).DataHandler())
	defer srv.Close()

	// 1. Non-retryable 400 from OpenAI -> Anthropic error envelope.
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(`{"model":"oai/bad","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", resp.StatusCode)
	}
	var anthErr struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &anthErr); err != nil || anthErr.Type != "error" || anthErr.Error.Type != "invalid_request_error" || anthErr.Error.Message != "invalid parameter" {
		t.Fatalf("expected Anthropic error envelope, got %s", body)
	}

	// 2. Exhausted retryable 429 from OpenAI -> Anthropic rate_limit_error envelope.
	resp2, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(`{"model":"oai/rl","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", resp2.StatusCode)
	}
	if err := json.Unmarshal(body2, &anthErr); err != nil || anthErr.Type != "error" || anthErr.Error.Type != "rate_limit_error" {
		t.Fatalf("expected Anthropic rate_limit_error envelope, got %s", body2)
	}

	// 3. Corrupt 200 body from upstream on translated route -> 502 Bad Gateway.
	resp3, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(`{"model":"oai/corrupt","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 for corrupt upstream JSON, got %d", resp3.StatusCode)
	}
}
