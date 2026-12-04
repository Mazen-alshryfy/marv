package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

// A declared per-model thinking_levels set drives cross-dialect translation
// (high on {medium,xhigh} maps up to xhigh), and the mapping lands on the
// decision record so a swapped level is never invisible.
func TestThinkingLevelsFromCatalogMappedAndRecorded(t *testing.T) {
	var mu sync.Mutex
	var lastAnthBody string

	anthUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"claude-opus-5-5"}]}`))
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastAnthBody = string(b)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{
			"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-opus-5-5",
			"content": [{"type": "text", "text": "ok"}],
			"stop_reason": "end_turn",
			"usage": {"input_tokens": 5, "output_tokens": 1}
		}`))
	}))
	defer anthUpstream.Close()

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
    models:
      claude-opus-5-5:
        capabilities:
          reasoning: true
          thinking_levels: [medium, xhigh]
virtual_providers:
  virtual:
    models:
      to_anth:
        type: simple
        route:
          target: anth/claude-opus-5-5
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
	if entry, ok := cat.Get("anth/claude-opus-5-5"); !ok || entry.Capabilities == nil ||
		len(entry.Capabilities.ThinkingLevels) != 2 {
		t.Fatalf("catalog entry lacks declared thinking_levels: %+v", entry)
	}
	rt, err := router.New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("router: %v", err)
	}
	tel := telemetry.New(cfg.Telemetry, nil)
	srv := httptest.NewServer(New(rt, cat, tel).DataHandler())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{
		"model": "virtual/to_anth",
		"reasoning_effort": "high",
		"messages": [{"role": "user", "content": "Hi"}]
	}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, body)
	}

	mu.Lock()
	upstream := lastAnthBody
	mu.Unlock()
	var sent struct {
		OutputConfig struct {
			Effort string `json:"effort"`
		} `json:"output_config"`
	}
	if err := json.Unmarshal([]byte(upstream), &sent); err != nil {
		t.Fatalf("decode upstream body: %v (%s)", err, upstream)
	}
	if sent.OutputConfig.Effort != "xhigh" {
		t.Fatalf("upstream effort = %q, want xhigh (nearest-ties-up on {medium,xhigh}); body: %s", sent.OutputConfig.Effort, upstream)
	}

	recs := tel.RingBuffer().Recent(1)
	if len(recs) != 1 || recs[0].ThinkingMapping != "high->xhigh" {
		t.Fatalf("decision record lacks the thinking mapping: %+v", recs)
	}
}
