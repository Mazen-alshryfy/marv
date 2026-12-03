package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

func TestProxyEndToEndStreamingFallbackAndLocalOnly(t *testing.T) {
	var localHits atomic.Int32
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("keyless local server should not receive Authorization header")
		}
		switch r.URL.Path {
		case "/v1/models":
			w.Write([]byte(`{"data":[{"id":"qwen3.8-flash-next-iq4_xs"}]}`))
		case "/props":
			w.Write([]byte(`{"total_slots":2,"modalities":{"vision":false},"default_generation_settings":{"n_ctx":32768}}`))
		case "/v1/chat/completions":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "strict request routing classifier") {
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"choices":[{"message":{"content":"{\"class\":\"fast\"}"}}]}`))
				return
			}
			localHits.Add(1)
			var req struct {
				Model  string `json:"model"`
				Stream bool   `json:"stream"`
			}
			_ = json.Unmarshal(body, &req)
			if req.Model != "qwen3.8-flash-next-iq4_xs" {
				t.Errorf("expected aliased upstream model id, got %q", req.Model)
			}
			if req.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("X-Request-Id", "up-stream-123")
				w.WriteHeader(http.StatusOK)
				fmt.Fprintf(w, "data: {\"id\":\"cmpl-1\",\"model\":%q,\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n", req.Model)
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Request-Id", "up-req-456")
			fmt.Fprintf(w, `{"id":"chatcmpl-1","model":%q,"choices":[{"message":{"role":"assistant","content":"local-ok"}}]}`, req.Model)
		default:
			http.NotFound(w, r)
		}
	}))
	defer localSrv.Close()

	var cloudFail503 atomic.Bool
	var cloudHits atomic.Int32
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Write([]byte(`{"data":[{"id":"qwen/qwen4-max"}]}`))
		case "/v1/chat/completions":
			cloudHits.Add(1)
			if cloudFail503.Load() {
				http.Error(w, "overloaded", http.StatusServiceUnavailable)
				return
			}
			var req struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"chatcmpl-cloud","model":%q,"choices":[{"message":{"role":"assistant","content":"cloud-ok"}}]}`, req.Model)
		}
	}))
	defer cloudSrv.Close()

	rawYAML := `
version: 1
server:
  admin_key: secret-admin
providers:
  "llamacpp[yoshi]":
    type: llamacpp
    dialect: openai
    local: true
    base_url: ` + localSrv.URL + `
    discover: true
    aliases:
      - match: "qwen3.8-flash-next*"
        as: "qwen3.8-flash-next"
  openrouter:
    type: openrouter
    dialect: openai
    local: false
    base_url: ` + cloudSrv.URL + `
    keys: ["or-secret"]
    passthrough:
      - "qwen/qwen4-max"
      - "qwen/not-listed-model"
virtual_keys:
  mike:
    name: Mike
    key: vk-mike
    debug_logging: true
  restricted:
    name: Restricted
    key: vk-restricted
    allowed_models: ["virtual/*"]
routing:
  catch_all: virtual/coder
virtual_providers:
  virtual:
    models:
      cloud-first:
        type: simple
        route:
          target: openrouter/qwen/qwen4-max
          fallbacks:
            - target: llamacpp[yoshi]/qwen3.8-flash-next
              weight: 100
      coder:
        type: complex
        classifier:
          target: openrouter/qwen/qwen4-max
          local_fallback: llamacpp[yoshi]/qwen3.8-flash-next
        catch_all:
          target: llamacpp[yoshi]/qwen3.8-flash-next
        classes:
          - name: fast
            signals: ["Quick Q&A"]
            examples: ["Hello"]
            route:
              target: llamacpp[yoshi]/qwen3.8-flash-next
          - name: heavy
            signals: ["Deep design"]
            examples: ["Design a kernel"]
            route:
              target: openrouter/qwen/qwen4-max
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
	srv := New(rt, cat, tel)
	dataSrv := httptest.NewServer(srv.DataHandler())
	defer dataSrv.Close()
	adminSrv := httptest.NewServer(srv.AdminHandler())
	defer adminSrv.Close()

	// 1. GET /v1/models lists unhealthy models AND respects allowed_models per key.
	req, _ := http.NewRequest(http.MethodGet, dataSrv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer vk-mike")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/models failed: resp=%v err=%v", resp, err)
	}
	var modelsResp struct {
		Data []struct {
			ID         string `json:"id"`
			MarvStatus string `json:"marv_status"`
		} `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&modelsResp)
	resp.Body.Close()
	foundUnhealthy := false
	for _, m := range modelsResp.Data {
		if m.ID == "openrouter/qwen/not-listed-model" && m.MarvStatus == "unhealthy" {
			foundUnhealthy = true
		}
	}
	if !foundUnhealthy {
		t.Fatalf("expected unhealthy model still listed with status, got %+v", modelsResp.Data)
	}

	reqRestr, _ := http.NewRequest(http.MethodGet, dataSrv.URL+"/v1/models", nil)
	reqRestr.Header.Set("Authorization", "Bearer vk-restricted")
	respRestr, _ := http.DefaultClient.Do(reqRestr)
	var restrModels struct {
		Data []struct{ ID string `json:"id"` } `json:"data"`
	}
	_ = json.NewDecoder(respRestr.Body).Decode(&restrModels)
	respRestr.Body.Close()
	for _, m := range restrModels.Data {
		if !strings.HasPrefix(m.ID, "virtual/") {
			t.Fatalf("expected restricted key to only see virtual/* models, leaked %q", m.ID)
		}
	}

	// 2. Runtime pre-first-byte fallback + X-Request-Id header forwarding.
	cloudFail503.Store(true)
	reqBody := []byte(`{"model":"virtual/cloud-first","messages":[{"role":"user","content":"ping"}]}`)
	req, _ = http.NewRequest(http.MethodPost, dataSrv.URL+"/v1/chat/completions", bytes.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer vk-mike")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("expected fallback 200 OK, got status=%d err=%v", resp.StatusCode, err)
	}
	if got := resp.Header.Get("X-Marv-Model"); got != "llamacpp[yoshi]/qwen3.8-flash-next" {
		t.Fatalf("expected X-Marv-Model=llamacpp[yoshi]/qwen3.8-flash-next, got %q", got)
	}
	if got := resp.Header.Get("X-Request-Id"); got != "up-req-456" {
		t.Fatalf("expected upstream X-Request-Id preserved, got %q", got)
	}
	var chatResp struct{ Model string `json:"model"` }
	_ = json.NewDecoder(resp.Body).Decode(&chatResp)
	resp.Body.Close()
	if chatResp.Model != "virtual/cloud-first" {
		t.Fatalf("expected requested model echoed in JSON, got %q", chatResp.Model)
	}

	// 3. `:local-only` streaming SSE rewrites `model` in SSE chunks AND redacts debug body!
	cloudFail503.Store(false)
	cloudBefore := cloudHits.Load()
	reqBody = []byte(`{"model":"virtual/coder:local-only","stream":true,"messages":[{"role":"user","content":"super secret payload"}]}`)
	req, _ = http.NewRequest(http.MethodPost, dataSrv.URL+"/v1/chat/completions", bytes.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer vk-mike")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("expected SSE 200 OK, got status=%d err=%v", resp.StatusCode, err)
	}
	sseBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(sseBytes), `"model":"virtual/coder:local-only"`) {
		t.Fatalf("expected SSE model rewritten to requested model, got %q", string(sseBytes))
	}
	if cloudHits.Load() != cloudBefore {
		t.Fatalf("PRIVACY VIOLATION: cloud server contacted during :local-only request")
	}
	recent := tel.RingBuffer().Recent(1)
	if len(recent) != 1 || strings.Contains(recent[0].RequestBodyDebug, "super secret payload") {
		t.Fatalf("PRIVACY VIOLATION: :local-only debug body not redacted: %+v", recent)
	}

	// 4. Typo'd `:local-onyl` returns 400 AND redacts debug body in ring buffer!
	reqBody = []byte(`{"model":"virtual/coder:local-onyl","messages":[{"role":"user","content":"top secret typo"}]}`)
	req, _ = http.NewRequest(http.MethodPost, dataSrv.URL+"/v1/chat/completions", bytes.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer vk-mike")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for typo'd :local-onyl, got %d", resp.StatusCode)
	}
	recent = tel.RingBuffer().Recent(1)
	if len(recent) != 1 || strings.Contains(recent[0].RequestBodyDebug, "top secret typo") {
		t.Fatalf("PRIVACY VIOLATION: failed typo'd :local-onyl body was not redacted: %+v", recent)
	}

	// 5. /healthz and /readyz work on data plane; /admin/v1/logs requires admin_key.
	for _, path := range []string{"/healthz", "/readyz"} {
		dResp, err := http.Get(dataSrv.URL + path)
		if err != nil || dResp.StatusCode != http.StatusOK {
			t.Fatalf("data plane %s failed: resp=%v err=%v", path, dResp, err)
		}
		dResp.Body.Close()
	}
	unauthAdmin, _ := http.Get(adminSrv.URL + "/admin/v1/logs")
	unauthAdmin.Body.Close()
	if unauthAdmin.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without admin key, got %d", unauthAdmin.StatusCode)
	}
	authAdminReq, _ := http.NewRequest(http.MethodGet, adminSrv.URL+"/admin/v1/logs", nil)
	authAdminReq.Header.Set("Authorization", "Bearer secret-admin")
	authAdminResp, _ := http.DefaultClient.Do(authAdminReq)
	authAdminResp.Body.Close()
	if authAdminResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with admin key, got %d", authAdminResp.StatusCode)
	}
}

func TestNonStreamIgnoresTTFTTimeoutAndStreamEnforcesIdleTimeout(t *testing.T) {
	// Upstream takes 350ms before sending headers on non-stream (longer than 150ms ttft!),
	// and stalls for 500ms mid-stream on SSE (longer than 150ms stream_idle!).
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"slow-model"}]}`))
			return
		}
		var req struct {
			Stream bool `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if !req.Stream {
			time.Sleep(350 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"id":"ok","model":"slow-model","choices":[{"message":{"content":"done"}}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"chunk1\"}}]}\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(600 * time.Millisecond):
		}
	}))
	defer slowSrv.Close()

	rawYAML := `
version: 1
server:
  allow_anonymous: true
  timeouts:
    ttft: 150ms
    non_stream: 5s
    stream_idle: 150ms
providers:
  local:
    type: llamacpp
    dialect: openai
    local: true
    base_url: ` + slowSrv.URL + `
    discover: true
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, _ := catalog.New(cfg, nil)
	cat.RefreshAll(context.Background())
	rt, _ := router.New(cfg, cat, nil)
	tel := telemetry.New(cfg.Telemetry, nil)
	srv := New(rt, cat, tel)
	dataSrv := httptest.NewServer(srv.DataHandler())
	defer dataSrv.Close()

	// 1. Non-streaming 350ms completion MUST succeed despite 150ms ttft!
	resp, err := http.Post(dataSrv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"model":"local/slow-model","stream":false,"messages":[{"role":"user","content":"slow"}]}`)))
	if err != nil {
		t.Fatalf("non-stream POST: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected slow non-stream request to succeed (200), got %d", resp.StatusCode)
	}

	// 2. Stalled SSE stream MUST abort after stream_idle (150ms) and record non-200 error in telemetry!
	start := time.Now()
	resp2, err := http.Post(dataSrv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"model":"local/slow-model","stream":true,"messages":[{"role":"user","content":"stall"}]}`)))
	if err != nil {
		t.Fatalf("stream POST: %v", err)
	}
	_, _ = io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if elapsed := time.Since(start); elapsed > 450*time.Millisecond {
		t.Fatalf("expected stream_idle to abort stalled stream quickly, took %s", elapsed)
	}
	recent := tel.RingBuffer().Recent(1)
	if len(recent) != 1 || recent[0].StatusCode == http.StatusOK || !strings.Contains(recent[0].Error, "idle timeout") {
		t.Fatalf("expected stalled stream recorded as error/non-200, got %+v", recent)
	}
}

func TestProxyErrorSanitizationTruncationAndRetryAfter(t *testing.T) {
	// 1. Truncated upstream body (hijacked connection reset) must return 502, NOT truncated 200.
	truncSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"trunc-model"}]}`))
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", 500)
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		// Claim Content-Length: 5000 but close after 12 bytes -> forces io.ErrUnexpectedEOF!
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 5000\r\n\r\n{\"partial\":1")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer truncSrv.Close()

	// 2. Exhausted 429 upstream preserves Retry-After header.
	rlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"rl-model"}]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "42")
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"error":"rate limited"}`))
	}))
	defer rlSrv.Close()

	rawYAML := `
version: 1
server:
  allow_anonymous: true
providers:
  trunc:
    type: llamacpp
    dialect: openai
    local: true
    base_url: ` + truncSrv.URL + `
    discover: true
  rl:
    type: llamacpp
    dialect: openai
    local: true
    base_url: ` + rlSrv.URL + `
    discover: true
  dead:
    type: llamacpp
    dialect: openai
    local: true
    base_url: http://127.0.0.1:1
    passthrough: ["dead-model"]
`
	cfg, _ := config.Load([]byte(rawYAML), config.LoadOptions{})
	cat, _ := catalog.New(cfg, nil)
	cat.RefreshAll(context.Background())
	cat.SetModelHealthForTest("dead/dead-model", catalog.StatusHealthy, nil)

	rt, _ := router.New(cfg, cat, nil)
	tel := telemetry.New(cfg.Telemetry, nil)
	srv := New(rt, cat, tel)
	dataSrv := httptest.NewServer(srv.DataHandler())
	defer dataSrv.Close()

	// Truncated response -> 502 (NOT 200!).
	resp, err := http.Post(dataSrv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"model":"trunc/trunc-model","messages":[{"role":"user","content":"hi"}]}`)))
	if err != nil {
		t.Fatalf("trunc POST: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 on truncated upstream response, got %d", resp.StatusCode)
	}

	// Exhausted 429 -> preserves Retry-After: 42!
	resp2, err := http.Post(dataSrv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"model":"rl/rl-model","messages":[{"role":"user","content":"hi"}]}`)))
	if err != nil {
		t.Fatalf("rl POST: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusTooManyRequests || resp2.Header.Get("Retry-After") != "42" {
		t.Fatalf("expected 429 with Retry-After=42, got status=%d Retry-After=%q", resp2.StatusCode, resp2.Header.Get("Retry-After"))
	}

	// Transport failure -> 502 with sanitized error (NO internal URL 127.0.0.1:1 leaked!).
	resp3, err := http.Post(dataSrv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"model":"dead/dead-model","messages":[{"role":"user","content":"hi"}]}`)))
	if err != nil {
		t.Fatalf("dead POST: %v", err)
	}
	body3, _ := io.ReadAll(resp3.Body)
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 on dead upstream, got %d", resp3.StatusCode)
	}
	if strings.Contains(string(body3), "127.0.0.1") {
		t.Fatalf("INFO LEAK: transport error exposed upstream host to client: %s", string(body3))
	}
}

func TestRewriteJSONModelBytePreserving(t *testing.T) {
	in := []byte(`{"z":1,"model":"a","messages":[{"content":"if a<b && c>d"}],"a":1.0}`)
	want := `{"z":1,"model":"x/y","messages":[{"content":"if a<b && c>d"}],"a":1.0}`
	got, err := rewriteJSONModel(in, "x/y")
	if err != nil {
		t.Fatalf("rewriteJSONModel: %v", err)
	}
	if string(got) != want {
		t.Fatalf("rewriteJSONModel not byte-preserving:\ngot:  %s\nwant: %s", string(got), want)
	}

	// Anthropic message_start SSE line rewrite.
	sseIn := []byte("data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude-opus-5-5\",\"role\":\"assistant\"}}\n")
	sseGot := rewriteSSEDataLineModel(sseIn, "virtual/reviewer", "anthropic")
	if !strings.Contains(string(sseGot), `"model":"virtual/reviewer"`) {
		t.Fatalf("expected Anthropic SSE message_start model rewritten, got %q", string(sseGot))
	}
}
