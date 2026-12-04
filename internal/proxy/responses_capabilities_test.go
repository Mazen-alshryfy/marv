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

type responsesCapsHarness struct {
	url                         string
	declared, good, tools, bare *responsesMock
	// claims is declared responses_api: true but does not serve the route.
	claims *responsesMock
}

func newResponsesCapsHarness(t *testing.T) *responsesCapsHarness {
	t.Helper()
	h := &responsesCapsHarness{
		declared: newResponsesMock(t, "declared", false),
		good:     newResponsesMock(t, "good", true),
		tools:    newResponsesMock(t, "tools", true),
		bare:     newResponsesMock(t, "bare", true),
		claims:   newResponsesMock(t, "claims", false),
	}
	rawYAML := `
version: 2
server:
  allow_anonymous: true
providers:
  declared:
    endpoint:
      base_url: ` + h.declared.srv.URL + `
    keys: ["k"]
    passthrough: ["m"]
    default_capabilities:
      responses_api: false
  good:
    endpoint:
      base_url: ` + h.good.srv.URL + `
    keys: ["k"]
    passthrough: ["m"]
  tools:
    endpoint:
      base_url: ` + h.tools.srv.URL + `
    keys: ["k"]
    passthrough: ["m"]
    models:
      m:
        capabilities:
          responses_api: true
          hosted_tools: [web_search]
  bare:
    endpoint:
      base_url: ` + h.bare.srv.URL + `
    keys: ["k"]
    passthrough: ["m"]
    default_capabilities:
      hosted_tools: []
  claims:
    endpoint:
      base_url: ` + h.claims.srv.URL + `
    keys: ["k"]
    passthrough: ["m"]
    default_capabilities:
      responses_api: true
virtual_providers:
  virtual:
    models:
      declared-first:
        type: simple
        route:
          target: declared/m
          fallbacks:
            - target: good/m
              weight: 100
      bare-first:
        type: simple
        route:
          target: bare/m
          fallbacks:
            - target: tools/m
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
	t.Cleanup(srv.Close)
	h.url = srv.URL
	return h
}

func (h *responsesCapsHarness) post(t *testing.T, path, body string) (int, http.Header, string) {
	t.Helper()
	resp, err := http.Post(h.url+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

// A provider declared responses_api: false is pruned before dispatch (it is never asked)
// for a /v1/responses request that needs the Responses API itself, here a built-in
// tool. Its other endpoints are unaffected.
func TestResponsesAPICapabilityPrunesBeforeDispatch(t *testing.T) {
	h := newResponsesCapsHarness(t)
	const nativeOnly = `,"input":"hi","tools":[{"type":"web_search"}]}`

	status, hdr, body := h.post(t, responsesPath, `{"model":"virtual/declared-first"`+nativeOnly)
	if status != http.StatusOK || hdr.Get("X-Marv-Model") != "good/m" || !strings.Contains(body, "from-good") {
		t.Fatalf("expected good/m to serve, got status=%d model=%q body=%s", status, hdr.Get("X-Marv-Model"), body)
	}
	if n := h.declared.hits.Load(); n != 0 {
		t.Fatalf("a provider declared responses_api: false must not be sent a request that needs the Responses API, got %d", n)
	}

	// Named directly there is nowhere else to go: the client is told why, and the
	// upstream is still not asked.
	status, _, body = h.post(t, responsesPath, `{"model":"declared/m"`+nativeOnly)
	if status != http.StatusBadRequest || !strings.Contains(body, "Responses API") || !strings.Contains(body, "set in marv's config") {
		t.Fatalf("expected a 400 naming the Responses API and its source, got %d: %s", status, body)
	}
	if n := h.declared.hits.Load(); n != 0 {
		t.Fatalf("upstream was asked despite responses_api: false (%d hits)", n)
	}

	// The same model still takes Chat Completions requests (the mock answers 404 there,
	// which is the upstream's answer, not a marv capability rejection).
	h.post(t, "/v1/chat/completions", `{"model":"declared/m","messages":[{"role":"user","content":"hi"}]}`)
	if n := h.declared.hits.Load(); n != 1 {
		t.Fatalf("responses_api: false must not affect /v1/chat/completions (hits=%d)", n)
	}
}

// A declared hosted_tools set prunes on the built-in tool types a request uses.
func TestHostedToolsCapabilityPrunes(t *testing.T) {
	h := newResponsesCapsHarness(t)
	req := func(model string, toolTypes ...string) string {
		tools := []map[string]string{}
		for _, typ := range toolTypes {
			tools = append(tools, map[string]string{"type": typ, "name": "f"})
		}
		b, _ := json.Marshal(map[string]any{"model": model, "input": "hi", "tools": tools})
		return string(b)
	}

	// Declared web_search covers its preview spelling; function tools need no declaration.
	if status, _, body := h.post(t, responsesPath, req("tools/m", "web_search_preview", "function")); status != http.StatusOK {
		t.Fatalf("declared hosted tool must be served, got %d: %s", status, body)
	}
	before := h.tools.hits.Load()
	status, _, body := h.post(t, responsesPath, req("tools/m", "web_search", "code_interpreter"))
	if status != http.StatusBadRequest || !strings.Contains(body, `hosted tool \"code_interpreter\"`) {
		t.Fatalf("expected a 400 naming the unsupported hosted tool, got %d: %s", status, body)
	}
	if h.tools.hits.Load() != before {
		t.Fatalf("upstream was asked for a hosted tool it does not support")
	}

	// An empty set supports no hosted tool: the request moves on to a model that does.
	status, hdr, body := h.post(t, responsesPath, req("virtual/bare-first", "web_search"))
	if status != http.StatusOK || hdr.Get("X-Marv-Model") != "tools/m" {
		t.Fatalf("expected tools/m to serve, got status=%d model=%q body=%s", status, hdr.Get("X-Marv-Model"), body)
	}
	if n := h.bare.hits.Load(); n != 0 {
		t.Fatalf("a model with hosted_tools: [] must not be sent a hosted-tool request (%d hits)", n)
	}
	// Without hosted tools it serves as usual.
	if status, hdr, _ := h.post(t, responsesPath, req("virtual/bare-first", "function")); status != http.StatusOK || hdr.Get("X-Marv-Model") != "bare/m" {
		t.Fatalf("expected bare/m to serve a function-tool request, got status=%d model=%q", status, hdr.Get("X-Marv-Model"))
	}
	// Unknown (good/m declares nothing) fails open.
	if status, _, body := h.post(t, responsesPath, req("good/m", "web_search")); status != http.StatusOK {
		t.Fatalf("undeclared hosted_tools must fail open, got %d: %s", status, body)
	}
}

// Declared request forms reach cross-dialect translation from the catalog: an upstream
// model ID the name rules cannot read (a deployment name) gets the declared forms.
func TestDeclaredRequestFormsDriveTranslation(t *testing.T) {
	var mu sync.Mutex
	var lastBody string
	upstream := func(reply string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				_, _ = w.Write([]byte(`{"data":[{"id":"prod-7"}]}`))
				return
			}
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			lastBody = string(b)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(reply))
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	anth := upstream(`{"id":"msg_1","type":"message","role":"assistant","model":"prod-7","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":1}}`)
	oai := upstream(`{"id":"c1","object":"chat.completion","model":"prod-7","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)

	rawYAML := `
version: 2
server:
  allow_anonymous: true
providers:
  anth:
    endpoint:
      dialects: [anthropic]
      base_url: ` + anth.URL + `
    keys: ["k"]
    passthrough: ["prod-7"]
    default_capabilities:
      sampling_params: false
    models:
      prod-7:
        capabilities:
          thinking_form: adaptive
  oai:
    endpoint:
      base_url: ` + oai.URL + `
    keys: ["k"]
    passthrough: ["prod-7"]
    models:
      prod-7:
        capabilities:
          output_limit_field: max_completion_tokens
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

	sentBody := func() string {
		mu.Lock()
		defer mu.Unlock()
		return lastBody
	}
	post := func(path, body string) map[string]any {
		t.Helper()
		resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d: %s", path, resp.StatusCode, b)
		}
		var sent map[string]any
		if err := json.Unmarshal([]byte(sentBody()), &sent); err != nil {
			t.Fatalf("upstream body: %v (%s)", err, sentBody())
		}
		return sent
	}

	sent := post("/v1/chat/completions", `{"model":"anth/prod-7","reasoning_effort":"high","temperature":0.2,"messages":[{"role":"user","content":"hi"}]}`)
	if th, _ := sent["thinking"].(map[string]any); th == nil || th["type"] != "adaptive" {
		t.Fatalf("declared thinking_form: adaptive not applied: %s", sentBody())
	}
	sent = post("/v1/chat/completions", `{"model":"anth/prod-7","temperature":0.2,"top_p":0.9,"messages":[{"role":"user","content":"hi"}]}`)
	if _, ok := sent["temperature"]; ok {
		t.Fatalf("provider default sampling_params: false not applied: %s", sentBody())
	}
	if _, ok := sent["top_p"]; ok {
		t.Fatalf("provider default sampling_params: false not applied: %s", sentBody())
	}

	sent = post("/v1/messages", `{"model":"oai/prod-7","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	if _, ok := sent["max_tokens"]; ok {
		t.Fatalf("declared output_limit_field not applied: %s", sentBody())
	}
	if got, _ := sent["max_completion_tokens"].(float64); got != 64 {
		t.Fatalf("declared output_limit_field not applied: %s", sentBody())
	}
}
