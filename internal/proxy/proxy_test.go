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

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

func TestProxyEndToEndStreamingFallbackAndLocalOnly(t *testing.T) {
	// 1. Mock local keyless llama.cpp server (also acts as local_fallback classifier).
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
			// If called as classifier, pick "fast".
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
				w.WriteHeader(http.StatusOK)
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"chatcmpl-1","model":%q,"choices":[{"message":{"role":"assistant","content":"local-ok"}}]}`, req.Model)
		default:
			http.NotFound(w, r)
		}
	}))
	defer localSrv.Close()

	// 2. Mock cloud OpenAI-compatible server that can return 503 on demand or answer.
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

	// Test 1: GET /v1/models lists both healthy models AND unhealthy `openrouter/qwen/not-listed-model` with status!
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

	// Test 2: Runtime pre-first-byte fallback! Cloud returns 503 -> seamlessly falls back to local aliased model,
	// echoing requested model `virtual/cloud-first` in JSON and exposing real target in X-Marv-Model!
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
	var chatResp struct {
		Model string `json:"model"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&chatResp)
	resp.Body.Close()
	if chatResp.Model != "virtual/cloud-first" {
		t.Fatalf("expected requested model echoed in JSON, got %q", chatResp.Model)
	}

	// Test 3: `:local-only` streaming SSE through complex `virtual/coder:local-only` ->
	// never touches cloudSrv, promotes local classifier, streams SSE, and redacts debug body in ring buffer!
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
	if !strings.Contains(string(sseBytes), "[DONE]") {
		t.Fatalf("expected SSE stream body, got %q", string(sseBytes))
	}
	if cloudHits.Load() != cloudBefore {
		t.Fatalf("PRIVACY VIOLATION: cloud server was contacted during :local-only request!")
	}
	recent := tel.RingBuffer().Recent(1)
	if len(recent) != 1 || strings.Contains(recent[0].RequestBodyDebug, "super secret payload") {
		t.Fatalf("PRIVACY VIOLATION: :local-only debug body was not redacted: %+v", recent)
	}

	// Test 4: Admin /readyz & /metrics endpoints respond 200 OK.
	for _, path := range []string{"/healthz", "/readyz", "/metrics", "/admin/v1/logs"} {
		aResp, err := http.Get(adminSrv.URL + path)
		if err != nil || aResp.StatusCode != http.StatusOK {
			t.Fatalf("admin %s failed: resp=%v err=%v", path, aResp, err)
		}
		aResp.Body.Close()
	}
}
