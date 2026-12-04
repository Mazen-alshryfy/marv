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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

func TestResponsesEndToEndNonStreamStreamingFallbackAndPruning(t *testing.T) {
	var localLastBody []byte
	var localMu sync.Mutex
	var stallLocal atomic.Bool
	var localHits atomic.Int32

	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen3-local"}]}`))
		case "/props":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"total_slots":4,"modalities":{"vision":false},"default_generation_settings":{"n_ctx":32768}}`))
		case "/v1/responses":
			body, _ := io.ReadAll(r.Body)
			localMu.Lock()
			localLastBody = append([]byte(nil), body...)
			localMu.Unlock()
			localHits.Add(1)

			if stallLocal.Load() {
				// Stall past the pre-commit TTFT budget until cancelled.
				<-r.Context().Done()
				return
			}

			var req struct {
				Model  string `json:"model"`
				Stream bool   `json:"stream"`
			}
			_ = json.Unmarshal(body, &req)
			if req.Model != "qwen3-local" {
				t.Errorf("local upstream expected rewritten model qwen3-local, got %q", req.Model)
			}
			if req.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				flusher, _ := w.(http.Flusher)
				fmt.Fprintf(w, "event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":%q}}\n\n", req.Model)
				if flusher != nil {
					flusher.Flush()
				}
				// Pause briefly between lifecycle framing and first generated token delta
				// so content-bearing TTFT is clearly distinguishable from framing TTFT.
				time.Sleep(35 * time.Millisecond)
				fmt.Fprintf(w, "event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"sequence_number\":1,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":%q}}\n\n", req.Model)
				fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":2,\"delta\":\"Hello \"}\n\n")
				fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":3,\"delta\":\"world\"}\n\n")
				fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":4,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"model\":%q}}\n\n", req.Model)
				if flusher != nil {
					flusher.Flush()
				}
				return
			}

			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"resp_local_1","object":"response","status":"completed","model":%q,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"local-ok"}]}]}`, req.Model)
		default:
			http.NotFound(w, r)
		}
	}))
	defer localSrv.Close()

	var cloudHits atomic.Int32
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4.1"}]}`))
		case "/v1/responses":
			body, _ := io.ReadAll(r.Body)
			cloudHits.Add(1)
			var req struct {
				Model  string `json:"model"`
				Stream bool   `json:"stream"`
			}
			_ = json.Unmarshal(body, &req)
			if req.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				fmt.Fprintf(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_cloud_s\",\"model\":%q}}\n\n", req.Model)
				fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"from-cloud\"}\n\n")
				fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_cloud_s\",\"model\":%q}}\n\n", req.Model)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"resp_cloud_1","object":"response","status":"completed","model":%q,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"cloud-ok"}]}]}`, req.Model)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cloudSrv.Close()

	rawYAML := `
version: 2
server:
  timeouts:
    ttft: 120ms
    ttft_per_1k_tokens: 0s
providers:
  localbox:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: ` + localSrv.URL + `
    local: true
    discover: true
    models:
      qwen3-local:
        capabilities:
          vision: false
          structured_outputs: false
  openai:
    endpoint:
      dialects: [openai]
      base_url: ` + cloudSrv.URL + `
    local: false
    keys: ["sk-upstream"]
    passthrough: ["gpt-4.1"]
    models:
      gpt-4.1:
        capabilities:
          vision: true
          structured_outputs: true
virtual_keys:
  dev:
    name: Dev
    key: vk-dev
virtual_providers:
  virtual:
    models:
      smart:
        type: simple
        route:
          target: localbox/qwen3-local
          fallbacks:
            - target: openai/gpt-4.1
              weight: 100
      routed:
        type: complex
        classifier:
          target: openai/gpt-4.1
          local_fallback: localbox/qwen3-local
        catch_all:
          target: openai/gpt-4.1
        classes:
          - name: local-text
            signals: ["text"]
            examples: ["hi"]
            route:
              target: localbox/qwen3-local
          - name: local-code
            signals: ["code"]
            examples: ["write go"]
            route:
              target: localbox/qwen3-local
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
	tel := telemetry.New(cfg.Telemetry, nil)
	rt, err := router.New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	srv := New(rt, cat, tel)
	dataSrv := httptest.NewServer(srv.DataHandler())
	defer dataSrv.Close()

	postResponses := func(body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, dataSrv.URL+"/v1/responses", strings.NewReader(body))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer vk-dev")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do request: %v", err)
		}
		return resp
	}

	// 1. Non-streaming passthrough: extra Responses fields preserved verbatim, model rewritten in both directions.
	resp := postResponses(`{"model":"virtual/smart","instructions":"Be concise","input":"Say hi","max_output_tokens":128,"include":["reasoning.encrypted_content"],"reasoning":{"effort":"low"}}`)
	respBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("non-stream status=%d body=%s", resp.StatusCode, string(respBytes))
	}
	if got := resp.Header.Get("X-Marv-Model"); got != "localbox/qwen3-local" {
		t.Fatalf("expected X-Marv-Model=localbox/qwen3-local, got %q", got)
	}
	var parsedResp map[string]any
	if err := json.Unmarshal(respBytes, &parsedResp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if parsedResp["model"] != "virtual/smart" {
		t.Fatalf("expected response model rewritten to virtual/smart, got %v", parsedResp["model"])
	}
	localMu.Lock()
	forwarded := string(localLastBody)
	localMu.Unlock()
	for _, want := range []string{`"instructions":"Be concise"`, `"include":["reasoning.encrypted_content"]`, `"reasoning":{"effort":"low"}`, `"max_output_tokens":128`} {
		if !strings.Contains(forwarded, want) {
			t.Fatalf("expected lossless passthrough of %s in upstream body: %s", want, forwarded)
		}
	}

	// 2. Streaming SSE: nested response.model rewritten across lifecycle events, content-bearing TTFT measured on .delta.
	streamResp := postResponses(`{"model":"virtual/smart","stream":true,"input":"Stream hi"}`)
	streamBytes, _ := io.ReadAll(streamResp.Body)
	streamResp.Body.Close()
	if streamResp.StatusCode != http.StatusOK {
		t.Fatalf("stream status=%d body=%s", streamResp.StatusCode, string(streamBytes))
	}
	streamText := string(streamBytes)
	if strings.Contains(streamText, `"model":"qwen3-local"`) {
		t.Fatalf("upstream model leaked into Responses SSE stream:\n%s", streamText)
	}
	if strings.Count(streamText, `"model":"virtual/smart"`) != 3 {
		t.Fatalf("expected virtual/smart rewritten in response.created, response.in_progress, and response.completed, got:\n%s", streamText)
	}
	if !strings.Contains(streamText, `"delta":"Hello "`) || !strings.Contains(streamText, `"delta":"world"`) {
		t.Fatalf("missing output_text.delta chunks:\n%s", streamText)
	}
	recent := tel.RingBuffer().Recent(1)
	if len(recent) != 1 {
		t.Fatalf("expected 1 recent decision, got %d", len(recent))
	}
	if recent[0].TTFTMs < 25 {
		t.Fatalf("expected content-bearing TTFT >= 25ms (measured at response.output_text.delta, not response.created), got %dms", recent[0].TTFTMs)
	}
	if recent[0].ClientDialect != "openai" {
		t.Fatalf("expected client_dialect=openai, got %q", recent[0].ClientDialect)
	}

	// 3. Pre-commit TTFT fallback on streaming /v1/responses: local stalls -> falls back cleanly to cloud.
	stallLocal.Store(true)
	fbResp := postResponses(`{"model":"virtual/smart","stream":true,"input":"Fallback please"}`)
	fbBytes, _ := io.ReadAll(fbResp.Body)
	fbResp.Body.Close()
	stallLocal.Store(false)
	if fbResp.StatusCode != http.StatusOK {
		t.Fatalf("fallback status=%d body=%s", fbResp.StatusCode, string(fbBytes))
	}
	if got := fbResp.Header.Get("X-Marv-Model"); got != "openai/gpt-4.1" {
		t.Fatalf("expected fallback to openai/gpt-4.1, got %q", got)
	}
	if !strings.Contains(string(fbBytes), `"delta":"from-cloud"`) || !strings.Contains(string(fbBytes), `"model":"virtual/smart"`) {
		t.Fatalf("unexpected fallback stream:\n%s", string(fbBytes))
	}

	// 4. Capability pruning on Responses payloads:
	//    - input_image prunes local-text (vision: false) -> skips classifier (0 surviving classes) -> catch_all (openai/gpt-4.1).
	//    - text.format json_schema prunes local-text (structured_outputs: false) -> catch_all (openai/gpt-4.1).
	localBefore := localHits.Load()
	visResp := postResponses(`{
		"model": "virtual/routed",
		"input": [{"role":"user","content":[{"type":"input_text","text":"describe"},{"type":"input_image","image_url":"https://example.com/a.png"}]}]
	}`)
	_, _ = io.ReadAll(visResp.Body)
	visResp.Body.Close()
	if visResp.StatusCode != http.StatusOK || visResp.Header.Get("X-Marv-Model") != "openai/gpt-4.1" {
		t.Fatalf("vision pruning failed: status=%d model=%q", visResp.StatusCode, visResp.Header.Get("X-Marv-Model"))
	}

	schemaResp := postResponses(`{
		"model": "virtual/routed",
		"input": "extract fields",
		"text": {"format": {"type": "json_schema", "name": "out", "schema": {"type": "object"}}}
	}`)
	_, _ = io.ReadAll(schemaResp.Body)
	schemaResp.Body.Close()
	if schemaResp.StatusCode != http.StatusOK || schemaResp.Header.Get("X-Marv-Model") != "openai/gpt-4.1" {
		t.Fatalf("structured_output pruning failed: status=%d model=%q", schemaResp.StatusCode, schemaResp.Header.Get("X-Marv-Model"))
	}
	if localHits.Load() != localBefore {
		t.Fatalf("pruned localbox should not have been called for vision/structured_output requests")
	}

	// 5. :local-only fail-closed on /v1/responses when requesting a cloud-only model.
	cloudBefore := cloudHits.Load()
	loResp := postResponses(`{"model":"openai/gpt-4.1:local-only","input":"secret data"}`)
	_, _ = io.ReadAll(loResp.Body)
	loResp.Body.Close()
	if loResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for :local-only against non-local model, got %d", loResp.StatusCode)
	}
	if cloudHits.Load() != cloudBefore {
		t.Fatalf("cloud upstream must never be contacted under :local-only")
	}
}

func TestResponsesSSEHelpers(t *testing.T) {
	contentCases := []struct {
		name string
		line string
		want bool
	}{
		{"response.created framing", `data: {"type":"response.created","response":{"id":"r1","model":"gpt-4.1"}}`, false},
		{"response.in_progress framing", `data: {"type":"response.in_progress","response":{"id":"r1","model":"gpt-4.1"}}`, false},
		{"response.output_item.added framing", `data: {"type":"response.output_item.added","item":{"type":"message"}}`, false},
		{"response.content_part.added framing", `data: {"type":"response.content_part.added","part":{"type":"output_text","text":""}}`, false},
		{"response.completed framing", `data: {"type":"response.completed","response":{"id":"r1","model":"gpt-4.1"}}`, false},
		{"empty text delta", `data: {"type":"response.output_text.delta","delta":""}`, false},
		{"null delta", `data: {"type":"response.output_text.delta","delta":null}`, false},
		{"output_text.delta", `data: {"type":"response.output_text.delta","delta":"hi"}`, true},
		{"reasoning_summary_text.delta", `data: {"type":"response.reasoning_summary_text.delta","delta":"thinking"}`, true},
		{"function_call_arguments.delta", `data: {"type":"response.function_call_arguments.delta","delta":"{\"a\":1}"}`, true},
		{"refusal.delta", `data: {"type":"response.refusal.delta","delta":"cannot"}`, true},
	}
	for _, tc := range contentCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isContentBearingSSEData([]byte(tc.line), "openai"); got != tc.want {
				t.Fatalf("isContentBearingSSEData(%s) = %v, want %v", tc.line, got, tc.want)
			}
		})
	}

	// Verify byte-preserving nested response.model rewriting on Responses SSE events.
	in := []byte("data: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"model\":\"gpt-4.1\",\"note\":\"a<b>c\"}}\n")
	got := rewriteSSEDataLineModel(in, "virtual/coder", "openai")
	want := []byte("data: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"model\":\"virtual/coder\",\"note\":\"a<b>c\"}}\n")
	if !bytes.Equal(got, want) {
		t.Fatalf("rewriteSSEDataLineModel mismatch:\n got: %s\nwant: %s", got, want)
	}

	// Delta line without model passes through untouched.
	deltaLine := []byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n")
	if gotDelta := rewriteSSEDataLineModel(deltaLine, "virtual/coder", "openai"); !bytes.Equal(gotDelta, deltaLine) {
		t.Fatalf("delta line should pass through untouched, got %s", gotDelta)
	}
}
