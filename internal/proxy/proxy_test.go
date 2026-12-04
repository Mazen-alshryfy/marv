package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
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
version: 2
server:
  admin_key: secret-admin
providers:
  "llamacpp[yoshi]":
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: ` + localSrv.URL + `
    local: true
    discover: true
    aliases:
      - match: "qwen3.8-flash-next*"
        as: "qwen3.8-flash-next"
  openrouter:
    endpoint:
      dialects: [openai]
      base_url: ` + cloudSrv.URL + `
    local: false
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
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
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
	var chatResp struct {
		Model string `json:"model"`
	}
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
version: 2
server:
  allow_anonymous: true
  timeouts:
    ttft: 150ms
    non_stream: 5s
    stream_idle: 150ms
providers:
  local:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: ` + slowSrv.URL + `
    local: true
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
version: 2
server:
  allow_anonymous: true
providers:
  trunc:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: ` + truncSrv.URL + `
    local: true
    discover: true
  rl:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: ` + rlSrv.URL + `
    local: true
    discover: true
  dead:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: http://127.0.0.1:1
    local: true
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

func TestRewriteJSONModelHostileInputs(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		newMod  string
		wantErr bool
		wantOut string
	}{
		{
			name:    "duplicate top-level model smuggling rejected",
			in:      `{"model":"decoy","messages":[],"model":"openai/gpt-5-pro"}`,
			newMod:  "cheap",
			wantErr: true,
		},
		{
			name:    "unicode-escaped duplicate model key rejected",
			in:      `{"model":"decoy","\u006dodel":"openai/gpt-5-pro"}`,
			newMod:  "cheap",
			wantErr: true,
		},
		{
			name:    "unicode-escaped single model key spliced safely",
			in:      `{"\u006dodel":"old","messages":[{"model":"nested"}]}`,
			newMod:  "new-m",
			wantOut: `{"\u006dodel":"new-m","messages":[{"model":"nested"}]}`,
		},
		{
			name:    "nested model keys untouched",
			in:      `{"messages":[{"content":"{\"model\":\"inner\"}","model":"nested"}],"model":"orig","meta":{"model":"deep"}}`,
			newMod:  "target",
			wantOut: `{"messages":[{"content":"{\"model\":\"inner\"}","model":"nested"}],"model":"target","meta":{"model":"deep"}}`,
		},
		{
			name:    "non-string model number rejected",
			in:      `{"model":123,"messages":[]}`,
			newMod:  "target",
			wantErr: true,
		},
		{
			name:    "non-string model null rejected",
			in:      `{"model":null,"messages":[]}`,
			newMod:  "target",
			wantErr: true,
		},
		{
			name:    "non-string model object rejected",
			in:      `{"model":{"id":"a"}}`,
			newMod:  "target",
			wantErr: true,
		},
		{
			name:    "missing model key rejected",
			in:      `{"messages":[{"model":"nested"}]}`,
			newMod:  "target",
			wantErr: true,
		},
		{
			name:    "trailing garbage after object rejected",
			in:      `{"model":"a"}{"model":"b"}`,
			newMod:  "target",
			wantErr: true,
		},
		{
			name:    "case-variant duplicate Model key rejected",
			in:      `{"model":"a","Model":"b"}`,
			newMod:  "target",
			wantErr: true,
		},
		{
			name:    "case-variant unicode-escaped Model key rejected",
			in:      `{"model":"a","\u004dodel":"b"}`,
			newMod:  "target",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rewriteJSONModel([]byte(tc.in), tc.newMod)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %q", tc.in, string(got))
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.in, err)
			}
			if string(got) != tc.wantOut {
				t.Fatalf("got %s, want %s", string(got), tc.wantOut)
			}
			// Cross-check decoded semantics against encoding/json.
			var decIn, decOut map[string]any
			if err := json.Unmarshal([]byte(tc.in), &decIn); err != nil {
				t.Fatalf("unmarshal input: %v", err)
			}
			if err := json.Unmarshal(got, &decOut); err != nil {
				t.Fatalf("unmarshal output: %v", err)
			}
			if decOut["model"] != tc.newMod {
				t.Fatalf("decoded model=%v, want %q", decOut["model"], tc.newMod)
			}
			decIn["model"] = tc.newMod
			if !reflect.DeepEqual(decIn, decOut) {
				t.Fatalf("decoded JSON mismatch:\nin:  %#v\nout: %#v", decIn, decOut)
			}
		})
	}
}

func FuzzRewriteJSONModel(f *testing.F) {
	f.Add([]byte(`{"model":"a","x":1}`), "b")
	f.Add([]byte(`{"model":"a","model":"b"}`), "c")
	f.Add([]byte(`{"z":[1,{"model":"nested"}],"model":"a<b&c>"}`), "x/y:1")
	f.Add([]byte(`{"\u006dodel":"a"}`), "b")
	f.Fuzz(func(t *testing.T, body []byte, newModel string) {
		out, err := rewriteJSONModel(body, newModel)
		if err != nil {
			return
		}
		var decIn, decOut map[string]any
		if json.Unmarshal(body, &decIn) != nil {
			// If input itself wasn't valid JSON for encoding/json, skip semantic compare.
			return
		}
		if err := json.Unmarshal(out, &decOut); err != nil {
			t.Fatalf("rewriteJSONModel produced invalid JSON %q from %q: %v", string(out), string(body), err)
		}
		// Compute JSON-normalized expected string (encoding/json replaces invalid UTF-8 with U+FFFD).
		wantBytes, _ := json.Marshal(newModel)
		var wantModel string
		_ = json.Unmarshal(wantBytes, &wantModel)
		if decOut["model"] != wantModel {
			t.Fatalf("rewritten model=%v, want %q (out=%q)", decOut["model"], wantModel, string(out))
		}
		// Verify top-level "model" key appears exactly once in rewritten output (no smuggling).
		if countTopLevelJSONKey(out, "model") != 1 {
			t.Fatalf("expected exactly 1 top-level model key in rewritten output %q", string(out))
		}
		decIn["model"] = wantModel
		if !reflect.DeepEqual(decIn, decOut) {
			t.Fatalf("semantic mismatch after rewrite:\nin:  %#v\nout: %#v", decIn, decOut)
		}
	})
}

func countTopLevelJSONKey(data []byte, target string) int {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return -1
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return -1
	}
	count := 0
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return -1
		}
		key, ok := kTok.(string)
		if !ok {
			return -1
		}
		if key == target {
			count++
		}
		var discard json.RawMessage
		if err := dec.Decode(&discard); err != nil {
			return -1
		}
	}
	return count
}

func TestDuplicateModelSmugglingAndUpstream401MappingAndDeferredLocalFallback(t *testing.T) {
	var upstreamHits atomic.Int32
	auth401Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"m1"}]}`))
			return
		}
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"invalid x-api-key: sk-upstream-secret"}`))
	}))
	defer auth401Srv.Close()

	localOKSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"ok-local"}]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"ok","model":"ok-local","choices":[{"message":{"content":"survived"}}]}`))
	}))
	defer localOKSrv.Close()

	localClfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"clf"}]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"clf","model":"clf","choices":[{"message":{"content":"a"}}]}`))
	}))
	defer localClfSrv.Close()

	rawYAML := `
version: 2
server:
  allow_anonymous: true
providers:
  authfail:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: ` + auth401Srv.URL + `
    local: true
    keys: ["bad-up-key"]
    discover: true
  cloud:
    endpoint:
      dialects: [openai]
      base_url: ` + auth401Srv.URL + `
    local: false
    keys: ["cloud-key"]
    passthrough: ["cloud-clf"]
  localok:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: ` + localOKSrv.URL + `
    local: true
    discover: true
  localclf:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: ` + localClfSrv.URL + `
    local: true
    discover: true
virtual_providers:
  virtual:
    models:
      # Complex VM with NO local classifier -> fails local-only resolution when deferred!
      broken-local-vm:
        type: complex
        classifier: { target: cloud/cloud-clf }
        catch_all: { target: localok/ok-local }
        classes:
          - name: a
            signals: ["a"]
            examples: ["a"]
            route: { target: localok/ok-local }
          - name: b
            signals: ["b"]
            examples: ["b"]
            route: { target: localok/ok-local }
      # Inner complex VM: local classifier picks class "a" -> primary fails (401),
      # deferred complex VM fails local-only.
      mid-local:
        type: complex
        classifier: { target: localclf/clf }
        catch_all: { target: localok/ok-local }
        classes:
          - name: a
            signals: ["a"]
            examples: ["a"]
            route:
              target: authfail/m1
              fallbacks:
                - target: virtual/broken-local-vm
                  weight: 100
          - name: b
            signals: ["b"]
            examples: ["b"]
            route: { target: localok/ok-local }
      # Outer simple VM: expands mid-local first (authfail/m1 -> deferred broken-local-vm),
      # then appends localok/ok-local. Queue must survive the deferred local-only failure!
      resilient-local:
        type: simple
        route:
          target: virtual/mid-local
          fallbacks:
            - target: localok/ok-local
              weight: 100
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

	// 1. Duplicate top-level "model" key MUST be rejected with 400 before contacting any upstream!
	before := upstreamHits.Load()
	resp, err := http.Post(dataSrv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"model":"authfail/m1","messages":[],"model":"openai/gpt-5-pro"}`)))
	if err != nil {
		t.Fatalf("smuggle POST: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on duplicate model key, got %d", resp.StatusCode)
	}
	if upstreamHits.Load() != before {
		t.Fatalf("duplicate model request should never contact upstream")
	}

	// 2. Exhausted upstream 401 MUST NOT replay 401 or upstream auth body to client;
	// must return 502 with X-Marv-Request-ID header!
	resp2, err := http.Post(dataSrv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"model":"authfail/m1","messages":[{"role":"user","content":"hi"}]}`)))
	if err != nil {
		t.Fatalf("401 POST: %v", err)
	}
	b2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected upstream 401 mapped to 502, got %d (%s)", resp2.StatusCode, string(b2))
	}
	if strings.Contains(string(b2), "sk-upstream-secret") {
		t.Fatalf("upstream auth error body leaked to client: %s", string(b2))
	}
	if resp2.Header.Get("X-Marv-Request-ID") == "" {
		t.Fatalf("expected X-Marv-Request-ID on exhausted error response")
	}

	// 3. Deferred fallback failing local-only MUST continue to next valid local candidate in queue!
	// Lift authfail/m1 quarantine from test 2 so primary attempts first and falls through to queue.
	cat.RecordSuccess("authfail", "m1", 0)
	resp3, err := http.Post(dataSrv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"model":"virtual/resilient-local:local-only","messages":[{"role":"user","content":"hi"}]}`)))
	if err != nil {
		t.Fatalf("deferred local POST: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK || resp3.Header.Get("X-Marv-Model") != "localok/ok-local" {
		t.Fatalf("expected deferred local-only failure to continue to localok/ok-local, got status=%d model=%q", resp3.StatusCode, resp3.Header.Get("X-Marv-Model"))
	}

	// 4. When local primary fails (401) and deferred local-only fallback is the only remaining
	// candidate, queue exhausts cleanly to 502 (not cloud leak) with X-Marv-* headers.
	cat.RecordSuccess("authfail", "m1", 0)
	resp4, err := http.Post(dataSrv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"model":"virtual/mid-local:local-only","messages":[{"role":"user","content":"hi"}]}`)))
	if err != nil {
		t.Fatalf("deferred local exhausted POST: %v", err)
	}
	resp4.Body.Close()
	if resp4.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 when local primary returned 401 and deferred fallback failed local-only, got %d", resp4.StatusCode)
	}
	if resp4.Header.Get("X-Marv-Request-ID") == "" || resp4.Header.Get("X-Marv-Local-Only") != "true" {
		t.Fatalf("expected X-Marv-Request-ID and X-Marv-Local-Only headers on exhausted response")
	}

	// 5. Direct request to broken-local-vm:local-only with no local candidates must fail closed with 403.
	resp5, err := http.Post(dataSrv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"model":"virtual/broken-local-vm:local-only","messages":[{"role":"user","content":"hi"}]}`)))
	if err != nil {
		t.Fatalf("broken local-only POST: %v", err)
	}
	resp5.Body.Close()
	if resp5.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for broken-local-vm:local-only, got %d", resp5.StatusCode)
	}
	if resp5.Header.Get("X-Marv-Request-ID") == "" {
		t.Fatalf("expected X-Marv-Request-ID on 403 routing error response")
	}

	// 6. Case-insensitive duplicate "Model" key MUST also be rejected with 400 before upstream!
	beforeCase := upstreamHits.Load()
	resp6, err := http.Post(dataSrv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"model":"authfail/m1","Model":"openai/gpt-5-pro","messages":[]}`)))
	if err != nil {
		t.Fatalf("case-variant smuggle POST: %v", err)
	}
	resp6.Body.Close()
	if resp6.StatusCode != http.StatusBadRequest || upstreamHits.Load() != beforeCase {
		t.Fatalf("expected 400 and 0 upstream hits on case-variant Model key, got status=%d hits=%d", resp6.StatusCode, upstreamHits.Load()-beforeCase)
	}
}

func TestProxyPhase2StickyFallbackRealTTFTAndBreaker503RetryAfter(t *testing.T) {
	var failPrimary atomic.Bool
	var primaryHits atomic.Int32
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"a"}]}`))
			return
		}
		primaryHits.Add(1)
		if failPrimary.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"error":"overloaded"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"1","model":"a","choices":[{"message":{"content":"from-a"}}]}`))
	}))
	defer primarySrv.Close()

	var secondaryHits atomic.Int32
	secondarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"b"}]}`))
			return
		}
		secondaryHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"2","model":"b","choices":[{"message":{"content":"from-b"}}]}`))
	}))
	defer secondarySrv.Close()

	// Streaming server: sends HTTP 200 headers immediately, then pauses 120ms before first SSE data: event.
	slowStreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"stream-m"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		time.Sleep(120 * time.Millisecond)
		w.Write([]byte("data: {\"id\":\"s1\",\"model\":\"stream-m\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer slowStreamSrv.Close()

	rawYAML := `
version: 2
server:
  allow_anonymous: true
sessions:
  enabled: true
circuit_breakers:
  default:
    ttft_threshold: 50ms
    consecutive_errors: 2
    cooldown: 30s
providers:
  p1:
    endpoint:
      dialects: [openai]
      base_url: ` + primarySrv.URL + `
    local: false
    keys: ["k1"]
    passthrough: ["a"]
  p2:
    endpoint:
      dialects: [openai]
      base_url: ` + secondarySrv.URL + `
    local: false
    keys: ["k2"]
    passthrough: ["b"]
  p3:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: ` + slowStreamSrv.URL + `
    local: true
    discover: true
virtual_providers:
  virtual:
    models:
      resilient:
        type: simple
        route:
          target: p1/a
          fallbacks:
            - target: p2/b
              weight: 100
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

	postWithSession := func(model, sessHeaderName, sessHeaderVal string, stream bool) *http.Response {
		body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]`
		if stream {
			body += `,"stream":true`
		}
		body += `}`
		req, _ := http.NewRequest(http.MethodPost, dataSrv.URL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if sessHeaderName != "" {
			req.Header.Set(sessHeaderName, sessHeaderVal)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", model, err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp
	}

	// 1. Sticky hit MUST preserve runtime fallback when pinned primary fails with 503!
	r1 := postWithSession("virtual/resilient", "X-Marv-Session-ID", "sess-fb", false)
	if r1.StatusCode != http.StatusOK || r1.Header.Get("X-Marv-Model") != "p1/a" {
		t.Fatalf("turn 1 expected p1/a, got status=%d model=%q", r1.StatusCode, r1.Header.Get("X-Marv-Model"))
	}
	failPrimary.Store(true)
	r2 := postWithSession("virtual/resilient", "X-Marv-Session-ID", "sess-fb", false)
	if r2.StatusCode != http.StatusOK || r2.Header.Get("X-Marv-Model") != "p2/b" {
		t.Fatalf("REGRESSION: sticky hit failed to fall back to p2/b when p1/a returned 503, got status=%d model=%q", r2.StatusCode, r2.Header.Get("X-Marv-Model"))
	}
	// Turn 3 (after p1 recovers): pin should now be on p2/b (the model that ACTUALLY served turn 2)!
	failPrimary.Store(false)
	cat.RecordSuccess("p1", "a", 0)
	r3 := postWithSession("virtual/resilient", "X-Marv-Session-ID", "sess-fb", false)
	if r3.StatusCode != http.StatusOK || r3.Header.Get("X-Marv-Model") != "p2/b" {
		t.Fatalf("expected session pinned to fallback p2/b that actually served turn 2, got status=%d model=%q", r3.StatusCode, r3.Header.Get("X-Marv-Model"))
	}

	// 2. Real SSE TTFT measured to first `data:` event (~120ms > 50ms threshold):
	// Two slow streams MUST trip breaker open, and a 3rd direct request MUST return 503 + Retry-After!
	s1 := postWithSession("p3/stream-m", "", "", true)
	if s1.StatusCode != http.StatusOK {
		t.Fatalf("stream 1 expected 200, got %d", s1.StatusCode)
	}
	recent := tel.RingBuffer().Recent(1)
	if len(recent) == 0 || recent[0].TTFTMs < 90 {
		t.Fatalf("expected real SSE first-token TTFT >= 90ms (not header RTT), got %+v", recent)
	}
	s2 := postWithSession("p3/stream-m", "", "", true)
	if s2.StatusCode != http.StatusOK {
		t.Fatalf("stream 2 expected 200, got %d", s2.StatusCode)
	}
	// Breaker should now be OPEN on p3/stream-m -> direct request returns 503 with Retry-After!
	s3 := postWithSession("p3/stream-m", "", "", true)
	if s3.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 Service Unavailable when direct target breaker is open, got %d", s3.StatusCode)
	}
	if s3.Header.Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header on breaker-blocked 503 response")
	}

	// 3. Generic X-Session-ID header is ignored (no new session created), while oversized X-Marv-Session-ID is hashed.
	beforeLen := rt.Sessions().Len()
	postWithSession("virtual/resilient", "X-Session-ID", "generic-other-proxy-id", false)
	if rt.Sessions().Len() != beforeLen {
		t.Fatalf("generic X-Session-ID header must be ignored; session count changed from %d to %d", beforeLen, rt.Sessions().Len())
	}
	hugeID := strings.Repeat("A", 8192)
	postWithSession("virtual/resilient", "X-Marv-Session-ID", hugeID, false)
	if rt.Sessions().Len() != beforeLen+1 {
		t.Fatalf("expected hashed X-Marv-Session-ID to create 1 session")
	}
}

// An Anthropic conversation carrying Claude Code's metadata.user_id is pinned from its first
// turn, and the pin survives a changed system prompt on later turns.
func TestAnthropicUserIDPinsSessionFromFirstTurn(t *testing.T) {
	var failPrimary atomic.Bool
	upstream := func(id string, fail *atomic.Bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				w.Write([]byte(`{"data":[{"id":"` + id + `"}]}`))
				return
			}
			if fail != nil && fail.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				w.Write([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"` + id + `","content":[{"type":"text","text":"ok"}]}`))
		}))
	}
	primary := upstream("a", &failPrimary)
	defer primary.Close()
	secondary := upstream("b", nil)
	defer secondary.Close()

	rawYAML := `
version: 2
server:
  allow_anonymous: true
sessions:
  enabled: true
providers:
  p1:
    endpoint:
      dialects: [openai, anthropic]
      base_url: ` + primary.URL + `
    keys: ["k1"]
    passthrough: ["a"]
  p2:
    endpoint:
      dialects: [openai, anthropic]
      base_url: ` + secondary.URL + `
    keys: ["k2"]
    passthrough: ["b"]
virtual_providers:
  virtual:
    models:
      resilient:
        type: simple
        route:
          target: p1/a
          fallbacks:
            - target: p2/b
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

	userID := func(session string) string {
		b, _ := json.Marshal(map[string]string{"device_id": strings.Repeat("d", 64), "account_uuid": "", "session_id": session})
		return string(b)
	}
	post := func(system, uid string, turns ...string) string {
		t.Helper()
		var msgs []map[string]any
		for i, u := range turns {
			if i > 0 {
				msgs = append(msgs, map[string]any{"role": "assistant", "content": "ok"})
			}
			msgs = append(msgs, map[string]any{"role": "user", "content": u})
		}
		body, _ := json.Marshal(map[string]any{
			"model": "virtual/resilient", "max_tokens": 8, "system": system,
			"metadata": map[string]any{"user_id": uid}, "messages": msgs,
		})
		resp, err := http.Post(srv.URL+"/v1/messages", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}
		return resp.Header.Get("X-Marv-Model")
	}

	// Turn 1 of session A: the primary fails, so the fallback serves it and must be pinned.
	failPrimary.Store(true)
	if got := post("sys at 12:00", userID("session-a"), "hello"); got != "p2/b" {
		t.Fatalf("turn 1 expected fallback p2/b, got %q", got)
	}
	failPrimary.Store(false)
	cat.RecordSuccess("p1", "a", 0)

	// Turn 2 of session A, with a changed system prompt: still pinned to p2/b.
	if got := post("sys at 12:05", userID("session-a"), "hello", "next"); got != "p2/b" {
		t.Fatalf("turn 2 expected the turn-1 pin p2/b, got %q", got)
	}
	// A different session of the same device does not inherit session A's pin.
	if got := post("sys at 12:00", userID("session-b"), "hello"); got != "p1/a" {
		t.Fatalf("unrelated session expected primary p1/a, got %q", got)
	}
}

func TestSSEPreCommitTTFTTimeoutFallsBackAndMeasuresContentDelta(t *testing.T) {
	// Primary SSE server: sends HTTP 200 headers immediately, then stalls 300ms before any SSE data: line.
	stalledSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"stalled"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(300 * time.Millisecond):
			w.Write([]byte("data: {\"id\":\"late\",\"choices\":[{\"delta\":{\"content\":\"too-late\"}}]}\n\n"))
			w.Write([]byte("data: [DONE]\n\n"))
		}
	}))
	defer stalledSrv.Close()

	// Fast fallback SSE server: sends role-only delta at 5ms and first content delta at 110ms.
	contentDelaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"ok"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		time.Sleep(5 * time.Millisecond)
		w.Write([]byte("data: {\"id\":\"c1\",\"model\":\"ok\",\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n"))
		if fl != nil {
			fl.Flush()
		}
		time.Sleep(105 * time.Millisecond)
		w.Write([]byte("data: {\"id\":\"c1\",\"model\":\"ok\",\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"))
		w.Write([]byte("data: [DONE]\n\n"))
		if fl != nil {
			fl.Flush()
		}
	}))
	defer contentDelaySrv.Close()

	rawYAML := `
version: 2
server:
  allow_anonymous: true
  timeouts:
    ttft: 100ms
    stream_idle: 1s
providers:
  p1:
    endpoint:
      dialects: [openai]
      base_url: ` + stalledSrv.URL + `
    local: false
    keys: ["k1"]
    passthrough: ["stalled"]
  p2:
    endpoint:
      dialects: [openai]
      base_url: ` + contentDelaySrv.URL + `
    local: false
    keys: ["k2"]
    passthrough: ["ok"]
virtual_providers:
  virtual:
    models:
      stream-fb:
        type: simple
        route:
          target: p1/stalled
          fallbacks:
            - target: p2/ok
              weight: 100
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

	postStream := func(model string) (*http.Response, string) {
		body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":true}`
		resp, err := http.Post(dataSrv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST %s: %v", model, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(raw)
	}

	// 1. Primary stalls before first SSE data: event -> pre-commit TTFT timeout MUST fall back
	// to p2/ok (not commit 200 with empty body)!
	resp, body := postStream("virtual/stream-fb")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Marv-Model") != "p2/ok" {
		t.Fatalf("REGRESSION: expected pre-commit TTFT fallback to p2/ok, got status=%d model=%q body=%q", resp.StatusCode, resp.Header.Get("X-Marv-Model"), body)
	}
	if !strings.Contains(body, `"content":"hello"`) {
		t.Fatalf("expected fallback SSE body to contain hello delta, got %q", body)
	}
	// Content-bearing TTFT MUST measure the content delta (~110ms), not the 5ms role-only delta!
	recent := tel.RingBuffer().Recent(1)
	if len(recent) == 0 || recent[0].TTFTMs < 90 {
		t.Fatalf("expected content-bearing SSE TTFT >= 90ms (skipping 5ms role-only delta), got %+v", recent)
	}

	// 2. Single-candidate stalled SSE stream MUST return 504 (NEVER 200 with empty body)!
	resp2, body2 := postStream("p1/stalled")
	if resp2.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("REGRESSION: expected 504 on stalled single-candidate SSE stream, got status=%d body=%q", resp2.StatusCode, body2)
	}
}

// newTTFTTestServer builds a proxy in front of one streaming upstream whose first SSE
// event is delayed by firstEventDelay, with the given server.timeouts YAML fragment.
func newTTFTTestServer(t *testing.T, firstEventDelay time.Duration, timeoutsYAML string) *httptest.Server {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"slow"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(firstEventDelay):
			w.Write([]byte("data: {\"id\":\"c\",\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"))
			w.Write([]byte("data: [DONE]\n\n"))
		}
	}))
	t.Cleanup(upstream.Close)

	rawYAML := `
version: 2
server:
  allow_anonymous: true
  timeouts:
` + timeoutsYAML + `
providers:
  p1:
    endpoint:
      dialects: [openai]
      base_url: ` + upstream.URL + `
    local: false
    keys: ["k1"]
    passthrough: ["slow"]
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
	t.Cleanup(srv.Close)
	return srv
}

func postStream(t *testing.T, url, prompt string) (*http.Response, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"model":    "p1/slow",
		"stream":   true,
		"messages": []map[string]string{{"role": "user", "content": prompt}},
	})
	resp, err := http.Post(url+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestTTFTTimeoutWithNoFallbackReturns504(t *testing.T) {
	srv := newTTFTTestServer(t, 400*time.Millisecond, "    ttft: 100ms\n    stream_idle: 1s")
	resp, body := postStream(t, srv.URL, "hi")
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("expected 504 when the only candidate misses the first-token deadline, got %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "time-to-first-token") {
		t.Fatalf("expected the error to name the first-token deadline, got %s", body)
	}
}

func TestTTFTPer1kTokensAllowanceIsConfigurable(t *testing.T) {
	// First event arrives at 400ms; the flat ttft is 100ms. A long prompt only survives if the
	// configured per-1k allowance is applied (the previous hard-coded 500ms would also pass, so
	// the zero-allowance case below is what proves the knob is read from config).
	longPrompt := strings.Repeat("lorem ipsum dolor sit amet ", 2000)

	generous := newTTFTTestServer(t, 400*time.Millisecond, "    ttft: 100ms\n    ttft_per_1k_tokens: 500ms\n    stream_idle: 2s")
	resp, body := postStream(t, generous.URL, longPrompt)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "hello") {
		t.Fatalf("expected long prompt to succeed with a 500ms/1k allowance, got %d: %s", resp.StatusCode, body)
	}

	tight := newTTFTTestServer(t, 400*time.Millisecond, "    ttft: 100ms\n    ttft_per_1k_tokens: 1ns\n    stream_idle: 2s")
	resp, body = postStream(t, tight.URL, longPrompt)
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("expected long prompt to time out with a ~zero per-1k allowance, got %d: %s", resp.StatusCode, body)
	}
}

func TestTTFTDeadlineStopReportsWhetherItFired(t *testing.T) {
	var nilDeadline *ttftDeadline
	if nilDeadline.Stop() {
		t.Fatalf("nil deadline must report not fired")
	}

	cancelled := make(chan struct{})
	fired := newTTFTDeadline(time.Millisecond, func() { close(cancelled) })
	<-cancelled
	if !fired.Stop() {
		t.Fatalf("Stop must report true once the deadline has fired, so the caller does not commit a cancelled attempt")
	}
	if !fired.Stop() {
		t.Fatalf("Stop must keep reporting true on repeat calls")
	}

	calls := 0
	armed := newTTFTDeadline(time.Hour, func() { calls++ })
	if armed.Stop() || armed.Stop() {
		t.Fatalf("Stop must report false when disarmed before firing")
	}
	if calls != 0 {
		t.Fatalf("cancel must not run when the deadline is stopped in time")
	}
}

func TestNativeMultiDialectProviderPassesThroughWithoutTranslation(t *testing.T) {
	type seen struct {
		path, xAPIKey, authz, version, body string
	}
	var mu sync.Mutex
	var got []seen
	record := func(prefix string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				w.Write([]byte(`{"data":[{"id":"m"}]}`))
				return
			}
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			got = append(got, seen{prefix + r.URL.Path, r.Header.Get("x-api-key"), r.Header.Get("Authorization"), r.Header.Get("anthropic-version"), string(b)})
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1/chat/completions" {
				// A real completion: translated responses are validated, not just relayed.
				w.Write([]byte(`{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
				return
			}
			w.Write([]byte(`{"model":"m","ok":true}`))
		}
	}
	main := httptest.NewServer(record("main"))
	defer main.Close()
	alt := httptest.NewServer(record("alt"))
	defer alt.Close()

	rawYAML := `
version: 2
server:
  allow_anonymous: true
providers:
  both:
    endpoint:
      engine: llamacpp
      dialects: [openai, anthropic]
      base_url: ` + main.URL + `
    keys: ["k"]
    passthrough: ["m"]
  split:
    endpoint:
      dialects: [openai, anthropic]
      dialect_base_urls:
        anthropic: ` + alt.URL + `
      base_url: ` + main.URL + `
    keys: ["k"]
    passthrough: ["m"]
  single:
    endpoint:
      base_url: ` + main.URL + `
    keys: ["k"]
    passthrough: ["m"]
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

	post := func(path, body string) int {
		resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	last := func() seen {
		mu.Lock()
		defer mu.Unlock()
		return got[len(got)-1]
	}

	// Anthropic request to an openai-primary provider that also serves anthropic natively:
	// forwarded to /v1/messages byte-for-byte (vendor fields intact) with anthropic-style auth.
	anthropicBody := `{"model":"both/m","max_tokens":8,"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"}]}`
	if code := post("/v1/messages", anthropicBody); code != http.StatusOK {
		t.Fatalf("expected 200 for native anthropic passthrough, got %d", code)
	}
	s := last()
	// Both auth styles are sent: openai-primary servers do not all accept x-api-key.
	if s.path != "main/v1/messages" || s.xAPIKey != "k" || s.authz != "Bearer k" || s.version == "" {
		t.Fatalf("expected anthropic wire format with both auth headers to main upstream, got %+v", s)
	}
	if want := strings.Replace(anthropicBody, `"both/m"`, `"m"`, 1); s.body != want {
		t.Fatalf("body was not passed through losslessly:\n got %s\nwant %s", s.body, want)
	}

	// The same provider still serves its primary dialect with bearer auth.
	if code := post("/v1/chat/completions", `{"model":"both/m","messages":[{"role":"user","content":"hi"}]}`); code != http.StatusOK {
		t.Fatalf("expected 200 for openai passthrough, got %d", code)
	}
	if s = last(); s.path != "main/v1/chat/completions" || s.authz != "Bearer k" || s.xAPIKey != "" {
		t.Fatalf("expected openai wire format, got %+v", s)
	}

	// A per-dialect base URL sends only that dialect to the alternate URL.
	if code := post("/v1/messages", `{"model":"split/m","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`); code != http.StatusOK {
		t.Fatalf("expected 200 via dialect_base_urls, got %d", code)
	}
	if s = last(); s.path != "alt/v1/messages" || s.xAPIKey != "k" {
		t.Fatalf("expected anthropic dialect to use the alternate base URL, got %+v", s)
	}
	if code := post("/v1/chat/completions", `{"model":"split/m","messages":[{"role":"user","content":"hi"}]}`); code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if s = last(); s.path != "main/v1/chat/completions" {
		t.Fatalf("expected openai dialect to keep base_url, got %+v", s)
	}

	// A provider that does not list the client's dialect is served via cross-dialect translation
	// to its primary dialect endpoint (never sent raw to an undeclared /v1/messages endpoint).
	if code := post("/v1/messages", `{"model":"single/m","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`); code != http.StatusOK {
		t.Fatalf("expected 200 via cross-dialect translation on single-dialect provider, got %d", code)
	}
	if s = last(); s.path != "main/v1/chat/completions" || s.authz != "Bearer k" || s.xAPIKey != "" {
		t.Fatalf("expected Anthropic request to single-dialect OpenAI provider to translate to /v1/chat/completions with bearer auth, got %+v", s)
	}
}

func TestNativeMultiDialectURLAuthLocalOnlyAndDiagnostics(t *testing.T) {
	type seen struct {
		path, xAPIKey, authz string
	}
	var mu sync.Mutex
	var got []seen
	record := func(prefix string, status int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				if r.URL.Path == "/v1/models" {
					w.Write([]byte(`{"data":[{"id":"m"}]}`))
				} else {
					http.NotFound(w, r)
				}
				return
			}
			io.Copy(io.Discard, r.Body)
			mu.Lock()
			got = append(got, seen{prefix + r.URL.Path, r.Header.Get("x-api-key"), r.Header.Get("Authorization")})
			mu.Unlock()
			if status != http.StatusOK {
				http.Error(w, "404 page not found", status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"model":"m","ok":true}`))
		}
	}
	main := httptest.NewServer(record("main", http.StatusOK))
	defer main.Close()
	alt := httptest.NewServer(record("alt", http.StatusOK))
	defer alt.Close()
	missing := httptest.NewServer(record("missing", http.StatusNotFound))
	defer missing.Close()

	rawYAML := `
version: 2
server:
  allow_anonymous: true
providers:
  sloppy:
    endpoint:
      dialects: [openai, anthropic]
      dialect_base_urls:
        anthropic: ` + alt.URL + `/anth/v1/
      base_url: ` + main.URL + `
    keys: ["k"]
    passthrough: ["m"]
  anth:
    endpoint:
      dialects: [anthropic, openai]
      base_url: ` + main.URL + `
    keys: ["k"]
    passthrough: ["m"]
  beareronly:
    endpoint:
      dialects: [openai, anthropic]
      dialect_auth:
        anthropic: bearer
      base_url: ` + main.URL + `
    keys: ["k"]
    passthrough: ["m"]
  loc:
    endpoint:
      engine: vllm
      dialects: [openai, anthropic]
      dialect_base_urls:
        anthropic: ` + alt.URL + `
      base_url: ` + main.URL + `
    local: true
    passthrough: ["m"]
  overdeclared:
    endpoint:
      dialects: [openai, anthropic]
      base_url: ` + missing.URL + `
    keys: ["k"]
    passthrough: ["m"]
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

	post := func(path, body string) int {
		resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	last := func() seen {
		mu.Lock()
		defer mu.Unlock()
		return got[len(got)-1]
	}
	anthropicReq := func(model string) string {
		return `{"model":"` + model + `","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
	}
	openaiReq := func(model string) string {
		return `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`
	}

	// A per-dialect URL written with a path, a "/v1" suffix and a trailing slash is
	// normalised like base_url, so the endpoint path is appended exactly once.
	if code := post("/v1/messages", anthropicReq("sloppy/m")); code != http.StatusOK {
		t.Fatalf("expected 200 through a normalised dialect URL, got %d", code)
	}
	if s := last(); s.path != "alt/anth/v1/messages" {
		t.Fatalf("expected the dialect URL to be normalised, upstream saw %q", s.path)
	}

	// An Anthropic-primary provider gets x-api-key only on the Anthropic wire, and a bearer
	// token only on its OpenAI route.
	if code := post("/v1/messages", anthropicReq("anth/m")); code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if s := last(); s.xAPIKey != "k" || s.authz != "" {
		t.Fatalf("expected x-api-key only for an anthropic-primary provider, got %+v", s)
	}
	if code := post("/v1/chat/completions", openaiReq("anth/m")); code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if s := last(); s.xAPIKey != "" || s.authz != "Bearer k" {
		t.Fatalf("expected bearer only on the openai route, got %+v", s)
	}

	// dialect_auth overrides the inferred style.
	if code := post("/v1/messages", anthropicReq("beareronly/m")); code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if s := last(); s.xAPIKey != "" || s.authz != "Bearer k" {
		t.Fatalf("expected dialect_auth: bearer to send only a bearer token, got %+v", s)
	}

	// A :local-only request in the second dialect is served from the per-dialect URL (same
	// host, other port), and the decision record says which dialect and host were used.
	if code := post("/v1/messages", anthropicReq("loc/m:local-only")); code != http.StatusOK {
		t.Fatalf("expected 200 for local-only on a local multi-dialect provider, got %d", code)
	}
	if s := last(); s.path != "alt/v1/messages" {
		t.Fatalf("expected the local-only request at the dialect URL, upstream saw %q", s.path)
	}
	recs := tel.RingBuffer().Recent(1)
	if len(recs) != 1 {
		t.Fatalf("expected a decision record")
	}
	if rec := recs[0]; !rec.LocalOnly || rec.ClientDialect != "anthropic" || rec.UpstreamHost != strings.TrimPrefix(alt.URL, "http://") {
		t.Fatalf("decision record should name the dialect and upstream host, got local_only=%v client_dialect=%q upstream_host=%q (want host %q)",
			rec.LocalOnly, rec.ClientDialect, rec.UpstreamHost, strings.TrimPrefix(alt.URL, "http://"))
	}

	// A declared second dialect the upstream does not serve is counted (and warned about
	// once); a 404 on the primary dialect is not, since that is ordinarily an unknown model.
	unsupported := func() float64 {
		fams, err := tel.Registry().Gather()
		if err != nil {
			t.Fatalf("gather: %v", err)
		}
		var total float64
		for _, f := range fams {
			if f.GetName() != "marv_declared_dialect_unsupported_total" {
				continue
			}
			for _, m := range f.GetMetric() {
				labels := map[string]string{}
				for _, l := range m.GetLabel() {
					labels[l.GetName()] = l.GetValue()
				}
				if labels["provider"] != "overdeclared" || labels["dialect"] != "anthropic" || labels["status"] != "404" {
					t.Fatalf("unexpected labels %v", labels)
				}
				total += m.GetCounter().GetValue()
			}
		}
		return total
	}
	if code := post("/v1/chat/completions", openaiReq("overdeclared/m")); code != http.StatusNotFound {
		t.Fatalf("expected the upstream 404 on the primary dialect, got %d", code)
	}
	if n := unsupported(); n != 0 {
		t.Fatalf("a primary-dialect 404 must not be counted, got %v", n)
	}
	for i := 0; i < 2; i++ {
		if code := post("/v1/messages", anthropicReq("overdeclared/m")); code != http.StatusNotFound {
			t.Fatalf("expected the upstream 404 to be relayed, got %d", code)
		}
	}
	if n := unsupported(); n != 2 {
		t.Fatalf("expected 2 declared-dialect-unsupported counts, got %v", n)
	}
}
