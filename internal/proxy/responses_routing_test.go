package proxy

import (
	"context"
	"errors"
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
	"github.com/mwpastore/marv/internal/tokenest"
)

// responsesMock is an OpenAI-compatible upstream whose /v1/responses behaviour is chosen
// by a keyword in the request body (honoured by the "flaky" mock only). It records every path it is asked for.
type responsesMock struct {
	srv  *httptest.Server
	hits atomic.Int32
	// serveChat makes the mock answer /v1/chat/completions (and /v1/messages, in the
	// Anthropic shape) too; by default it serves /v1/responses only.
	serveChat atomic.Bool
	mu        sync.Mutex
	paths     []string
	bodies    []string
}

func newResponsesMock(t *testing.T, name string, serveResponses bool) *responsesMock {
	t.Helper()
	m := &responsesMock{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.paths = append(m.paths, r.URL.Path)
		m.bodies = append(m.bodies, string(body))
		m.mu.Unlock()
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
			return
		}
		if r.URL.Path == "/metrics" {
			// The catalog's vLLM queue probe (engine: vllm), not an inference request:
			// answer like a server without the endpoint and do not count it as a hit.
			http.NotFound(w, r)
			return
		}
		m.hits.Add(1)
		if m.serveChat.Load() && r.URL.Path != responsesPath {
			serveChatMock(w, r.URL.Path, name, strings.Contains(string(body), `"stream":true`))
			return
		}
		if r.URL.Path != responsesPath || !serveResponses {
			http.NotFound(w, r)
			return
		}
		b := string(body)
		if name != "flaky" {
			// Only the flaky upstream misbehaves; every other one serves normally.
			b = strings.NewReplacer("stall-", "", "fail-", "").Replace(b)
		}
		stream := strings.Contains(b, `"stream":true`)
		created := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_" + name + "\",\"model\":\"m\",\"status\":\"in_progress\"}}\n\n"
		flush := func() {
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		switch {
		case strings.Contains(b, "stall-after-created") && stream:
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, created)
			flush()
			<-r.Context().Done()
		case strings.Contains(b, "fail-before-output") && stream:
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, created)
			fmt.Fprint(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_"+name+"\",\"model\":\"m\",\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"boom\"}}}\n\n")
		case strings.Contains(b, "fail-after-output") && stream:
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, created)
			fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
			fmt.Fprint(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_"+name+"\",\"model\":\"m\",\"status\":\"failed\"}}\n\n")
		case strings.Contains(b, "fail-body"):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"resp_%s","object":"response","model":"m","status":"failed","error":{"code":"server_error","message":"boom"},"output":[]}`, name)
		case stream:
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, created)
			fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"from-"+name+"\"}\n\n")
			fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_"+name+"\",\"model\":\"m\",\"status\":\"completed\"}}\n\n")
		default:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"resp_%s","object":"response","model":"m","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"from-%s"}]}]}`, name, name)
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

// serveChatMock answers a Chat Completions or Anthropic Messages request with the text
// "chat-<name>" and one get_weather tool call.
func serveChatMock(w http.ResponseWriter, path, name string, stream bool) {
	switch {
	case path == "/v1/chat/completions" && !stream:
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"chat-%s","tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Oslo\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`, name)
	case path == "/v1/chat/completions":
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range []string{
			`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
			`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":"chat-` + name + `"},"finish_reason":null}]}`,
			`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]},"finish_reason":null}]}`,
			`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Oslo\"}"}}]},"finish_reason":null}]}`,
			`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`{"id":"c1","model":"m","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`,
			`[DONE]`,
		} {
			fmt.Fprintf(w, "data: %s\n\n", chunk)
		}
	case path == "/v1/messages" && !stream:
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"chat-%s"},{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"Oslo"}}],"stop_reason":"tool_use","usage":{"input_tokens":7,"output_tokens":3}}`, name)
	case path == "/v1/messages":
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range [][2]string{
			{"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"usage":{"input_tokens":7,"output_tokens":0}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"chat-` + name + `"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"Oslo\"}"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":1}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":3}}`},
			{"message_stop", `{"type":"message_stop"}`},
		} {
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev[0], ev[1])
		}
	default:
		http.Error(w, "404 page not found", http.StatusNotFound)
	}
}

// pathsSeen returns the inference paths the mock was asked for, in order.
func (m *responsesMock) pathsSeen() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, p := range m.paths {
		if p != "/v1/models" && p != "/metrics" {
			out = append(out, p)
		}
	}
	return out
}

// resetPaths forgets the paths seen so far.
func (m *responsesMock) resetPaths() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.paths = nil
}

func (m *responsesMock) lastBody() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.bodies) == 0 {
		return ""
	}
	return m.bodies[len(m.bodies)-1]
}

type responsesHarness struct {
	t                        *testing.T
	server                   *Server
	url                      string
	tel                      *telemetry.Collector
	good, flaky, nores, anth *responsesMock
	local                    *responsesMock
}

func newResponsesHarness(t *testing.T) *responsesHarness {
	t.Helper()
	h := &responsesHarness{
		t:     t,
		good:  newResponsesMock(t, "good", true),
		flaky: newResponsesMock(t, "flaky", true),
		nores: newResponsesMock(t, "nores", false),
		anth:  newResponsesMock(t, "anth", true),
		local: newResponsesMock(t, "local", true),
	}
	rawYAML := `
version: 2
server:
  allow_anonymous: true
  timeouts:
    ttft: 150ms
    ttft_per_1k_tokens: 0s
providers:
  good:
    endpoint:
      base_url: ` + h.good.srv.URL + `
    keys: ["k"]
    passthrough: ["m"]
  flaky:
    endpoint:
      base_url: ` + h.flaky.srv.URL + `
    keys: ["k"]
    passthrough: ["m"]
  nores:
    endpoint:
      engine: vllm
      base_url: ` + h.nores.srv.URL + `
    keys: ["k"]
    passthrough: ["m"]
  anth:
    endpoint:
      dialects: [anthropic]
      base_url: ` + h.anth.srv.URL + `
    keys: ["k"]
    passthrough: ["m"]
  loc:
    endpoint:
      engine: vllm
      base_url: ` + h.local.srv.URL + `
    local: true
    passthrough: ["m"]
virtual_providers:
  virtual:
    models:
      nores-first:
        type: simple
        route:
          target: nores/m
          fallbacks:
            - target: good/m
              weight: 100
      flaky-first:
        type: simple
        route:
          target: flaky/m
          fallbacks:
            - target: good/m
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
	h.tel = telemetry.New(cfg.Telemetry, nil)
	h.server = New(rt, cat, h.tel)
	srv := httptest.NewServer(h.server.DataHandler())
	t.Cleanup(srv.Close)
	h.url = srv.URL
	return h
}

func (h *responsesHarness) post(body string) (int, http.Header, string) {
	h.t.Helper()
	resp, err := http.Post(h.url+responsesPath, "application/json", strings.NewReader(body))
	if err != nil {
		h.t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

func (h *responsesHarness) lastRecord() telemetry.DecisionRecord {
	h.t.Helper()
	recent := h.tel.RingBuffer().Recent(1)
	if len(recent) != 1 {
		h.t.Fatalf("expected a decision record, got %d", len(recent))
	}
	return recent[0]
}

// A server that speaks OpenAI but not /v1/responses answers 404. For a request that needs
// the Responses API itself (here a built-in tool) that must not stop a configured
// fallback from serving it.
func TestResponsesEndpointMissingFallsBack(t *testing.T) {
	h := newResponsesHarness(t)
	for _, stream := range []bool{false, true} {
		body := fmt.Sprintf(`{"model":"virtual/nores-first","input":"hi","tools":[{"type":"web_search"}],"stream":%v}`, stream)
		status, hdr, resp := h.post(body)
		if status != http.StatusOK || hdr.Get("X-Marv-Model") != "good/m" || !strings.Contains(resp, "from-good") {
			t.Fatalf("stream=%v: expected fallback to good/m, got status=%d model=%q body=%s", stream, status, hdr.Get("X-Marv-Model"), resp)
		}
	}
	if h.nores.hits.Load() == 0 {
		t.Fatalf("primary was never tried")
	}
	// With no other candidate the upstream 404 is still relayed as-is.
	if status, _, _ := h.post(`{"model":"nores/m","input":"hi","tools":[{"type":"web_search"}]}`); status != http.StatusNotFound {
		t.Fatalf("expected the upstream 404 to be relayed for a lone candidate, got %d", status)
	}
	if got := h.lastRecord().Endpoint; got != responsesPath {
		t.Fatalf("decision record endpoint = %q, want %q", got, responsesPath)
	}
}

// OpenAI sends response.created before generation starts. A model that stalls after it
// must still hit the first-token deadline and fall back before marv commits a 200.
func TestResponsesStallAfterCreatedFallsBack(t *testing.T) {
	h := newResponsesHarness(t)
	status, hdr, resp := h.post(`{"model":"virtual/flaky-first","stream":true,"input":"stall-after-created"}`)
	if status != http.StatusOK || hdr.Get("X-Marv-Model") != "good/m" || !strings.Contains(resp, "from-good") {
		t.Fatalf("expected fallback to good/m after a post-created stall, got status=%d model=%q body=%s", status, hdr.Get("X-Marv-Model"), resp)
	}
	if strings.Contains(resp, "resp_flaky") {
		t.Fatalf("framing from the stalled primary leaked downstream:\n%s", resp)
	}
}

// response.failed before any output is a model failure: fall back, never a 200 success.
func TestResponsesFailedBeforeOutputFallsBack(t *testing.T) {
	h := newResponsesHarness(t)
	status, hdr, resp := h.post(`{"model":"virtual/flaky-first","stream":true,"input":"fail-before-output"}`)
	if status != http.StatusOK || hdr.Get("X-Marv-Model") != "good/m" || strings.Contains(resp, "response.failed") {
		t.Fatalf("expected fallback past response.failed, got status=%d model=%q body=%s", status, hdr.Get("X-Marv-Model"), resp)
	}

	// The same for a non-streaming 2xx whose body says status: failed.
	status, hdr, resp = h.post(`{"model":"virtual/flaky-first","input":"fail-body"}`)
	if status != http.StatusOK || hdr.Get("X-Marv-Model") != "good/m" || !strings.Contains(resp, "from-good") {
		t.Fatalf("expected fallback past a failed non-stream body, got status=%d model=%q body=%s", status, hdr.Get("X-Marv-Model"), resp)
	}

	// With no fallback the failed body is relayed as the upstream sent it, and recorded as an error.
	status, _, resp = h.post(`{"model":"flaky/m","input":"fail-body"}`)
	if status != http.StatusOK || !strings.Contains(resp, `"status":"failed"`) {
		t.Fatalf("expected the failed body relayed, got status=%d body=%s", status, resp)
	}
	if rec := h.lastRecord(); rec.Error == "" {
		t.Fatalf("failed response recorded with no error: %+v", rec)
	}
}

// After commit the client already has the stream; a later response.failed must still be
// recorded as a failure rather than a success.
func TestResponsesFailedAfterOutputRecordedAsFailure(t *testing.T) {
	h := newResponsesHarness(t)
	status, _, resp := h.post(`{"model":"flaky/m","stream":true,"input":"fail-after-output"}`)
	if status != http.StatusOK || !strings.Contains(resp, "response.failed") {
		t.Fatalf("expected the committed stream to be relayed in full, got status=%d body=%s", status, resp)
	}
	rec := h.lastRecord()
	if rec.StatusCode == http.StatusOK || !strings.Contains(rec.Error, "failed") {
		t.Fatalf("post-commit response.failed recorded as success: status=%d error=%q", rec.StatusCode, rec.Error)
	}
}

// State named by previous_response_id, conversation or item_reference lives with one
// upstream. A virtual model could send it anywhere, so it is refused; a concrete model works.
func TestResponsesStatefulRequestsNeedConcreteModel(t *testing.T) {
	h := newResponsesHarness(t)
	for _, body := range []string{
		`{"model":"virtual/flaky-first","previous_response_id":"resp_1","input":"continue"}`,
		`{"model":"virtual/flaky-first","conversation":"conv_1","input":"continue"}`,
		`{"model":"virtual/flaky-first","input":[{"type":"item_reference","id":"msg_1"},{"role":"user","content":"continue"}]}`,
	} {
		before := h.flaky.hits.Load() + h.good.hits.Load()
		if status, _, resp := h.post(body); status != http.StatusBadRequest || !strings.Contains(resp, "concrete model") {
			t.Fatalf("expected 400 for stateful request on a virtual model, got %d %s", status, resp)
		}
		if h.flaky.hits.Load()+h.good.hits.Load() != before {
			t.Fatalf("a refused stateful request reached an upstream")
		}
	}
	status, _, _ := h.post(`{"model":"good/m","previous_response_id":"resp_1","input":"continue"}`)
	if status != http.StatusOK || !strings.Contains(h.good.lastBody(), `"previous_response_id":"resp_1"`) {
		t.Fatalf("expected stateful passthrough on a concrete model, got %d body=%s", status, h.good.lastBody())
	}
}

func TestResponsesBackgroundRejected(t *testing.T) {
	h := newResponsesHarness(t)
	before := h.good.hits.Load()
	if status, _, resp := h.post(`{"model":"good/m","background":true,"input":"x"}`); status != http.StatusBadRequest || !strings.Contains(resp, "background") {
		t.Fatalf("expected 400 for background: true, got %d %s", status, resp)
	}
	if h.good.hits.Load() != before {
		t.Fatalf("background request reached the upstream")
	}
}

func TestResponsesLocalOnlyRefusesNetworkTools(t *testing.T) {
	h := newResponsesHarness(t)
	for _, tool := range []string{`{"type":"web_search"}`, `{"type":"mcp","server_label":"x","server_url":"https://example.com/mcp"}`} {
		body := `{"model":"loc/m:local-only","input":"x","tools":[` + tool + `]}`
		if status, _, resp := h.post(body); status != http.StatusForbidden {
			t.Fatalf("expected 403 for %s under local-only, got %d %s", tool, status, resp)
		}
	}
	if h.local.hits.Load() != 0 {
		t.Fatalf("local upstream was contacted with a network-reaching hosted tool")
	}
	// Function tools are fine, and so are network tools without local-only.
	if status, _, _ := h.post(`{"model":"loc/m:local-only","input":"x","tools":[{"type":"function","name":"f","parameters":{"type":"object"}}]}`); status != http.StatusOK {
		t.Fatalf("expected function tools to pass under local-only, got %d", status)
	}
	if status, _, _ := h.post(`{"model":"good/m","input":"x","tools":[{"type":"web_search"}]}`); status != http.StatusOK {
		t.Fatalf("expected web_search to pass without local-only, got %d", status)
	}
}

// A request that needs the Responses API itself (server-held state, a built-in tool)
// cannot be translated. An Anthropic-only provider must never receive it, in any form:
// in particular never as a /v1/messages call with an empty conversation.
func TestResponsesNeverSentToNonNativeProvider(t *testing.T) {
	h := newResponsesHarness(t)
	for _, body := range []string{
		`{"model":"anth/m","input":"hello","previous_response_id":"resp_1"}`,
		`{"model":"anth/m","input":[{"type":"item_reference","id":"msg_1"}]}`,
		`{"model":"anth/m","input":"hello","tools":[{"type":"web_search"}]}`,
	} {
		if status, _, resp := h.post(body); status != http.StatusBadRequest {
			t.Fatalf("%s: expected 400 for an Anthropic-only provider, got %d: %s", body, status, resp)
		}
	}
	if n := h.anth.hits.Load(); n != 0 {
		h.anth.mu.Lock()
		defer h.anth.mu.Unlock()
		t.Fatalf("Anthropic-only upstream was called %d times: paths=%v bodies=%v", n, h.anth.paths, h.anth.bodies)
	}
}

// checkResponsesEgress is the last guard before a /v1/responses request leaves marv. It
// must refuse whatever an earlier layer lets through: an untranslated request going
// anywhere but a native /v1/responses route, and a translated one going to such a route.
func TestCheckResponsesEgress(t *testing.T) {
	openai := &config.ProviderConfig{Endpoint: config.ProviderEndpoint{Dialects: []string{"openai"}}}
	anthOnly := &config.ProviderConfig{Endpoint: config.ProviderEndpoint{Dialects: []string{"anthropic"}}}
	anthBoth := &config.ProviderConfig{Endpoint: config.ProviderEndpoint{Dialects: []string{"anthropic", "openai"}}}
	cases := []struct {
		name       string
		endpoint   string
		translated bool
		p          *config.ProviderConfig
		url        string
		ok         bool
	}{
		{"native", responsesPath, false, openai, "http://u/v1/responses", true},
		{"native with base path", responsesPath, false, openai, "http://u/openai/v1/responses", true},
		{"anthropic primary that also speaks openai", responsesPath, false, anthBoth, "http://u/v1/responses", true},
		{"anthropic-only provider", responsesPath, false, anthOnly, "http://u/v1/responses", false},
		{"untranslated to messages", responsesPath, false, anthOnly, "http://u/v1/messages", false},
		{"untranslated to chat completions", responsesPath, false, openai, "http://u/v1/chat/completions", false},
		{"untranslated to messages on an openai provider", responsesPath, false, openai, "http://u/v1/messages", false},
		{"nil provider", responsesPath, false, nil, "http://u/v1/responses", false},
		{"translated to chat completions", responsesPath, true, openai, "http://u/v1/chat/completions", true},
		{"translated to messages", responsesPath, true, anthOnly, "http://u/v1/messages", true},
		{"translated but sent to a responses route", responsesPath, true, openai, "http://u/v1/responses", false},
		{"translated with an unparseable URL", responsesPath, true, openai, "http://u/%zz", false},
		{"other endpoints are not checked", "/v1/chat/completions", false, anthOnly, "http://u/v1/messages", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkResponsesEgress(tc.endpoint, tc.translated, tc.p, tc.url)
			if (err == nil) != tc.ok {
				t.Fatalf("checkResponsesEgress = %v, want ok=%v", err, tc.ok)
			}
			if err != nil && !errors.Is(err, router.ErrDialectMismatch) {
				t.Fatalf("expected ErrDialectMismatch (maps to 400), got %v", err)
			}
		})
	}
}

// A /v1/responses 404 is about the endpoint. It must not be reported as a wrongly declared
// dialect, nor use up that once-per-provider warning; and a primary-dialect 404 is noted too.
func TestResponsesNotFoundDiagnostics(t *testing.T) {
	s := &Server{}
	anthBoth := &config.ProviderConfig{Endpoint: config.ProviderEndpoint{Dialects: []string{"anthropic", "openai"}}}
	s.noteDeclaredDialectUnsupported("anth", anthBoth, "openai", "http://u/v1/responses", http.StatusNotFound)
	if _, seen := s.dialectWarned.Load("anth\x00openai"); seen {
		t.Fatalf("a /v1/responses 404 consumed the declared-dialect warning")
	}
	if _, seen := s.dialectWarned.Load("anth\x00" + responsesPath); !seen {
		t.Fatalf("expected a responses_endpoint_unsupported note for the provider")
	}
	openai := &config.ProviderConfig{Endpoint: config.ProviderEndpoint{Dialects: []string{"openai"}}}
	s.noteDeclaredDialectUnsupported("vllm", openai, "openai", "http://u/v1/responses", http.StatusNotFound)
	if _, seen := s.dialectWarned.Load("vllm\x00" + responsesPath); !seen {
		t.Fatalf("a primary-dialect /v1/responses 404 was not noted")
	}
}

// The nested response.model splice applies to Responses events only, so Chat Completions
// chunks pass through byte-identical.
func TestRewriteNestedResponseModelGatedOnEventType(t *testing.T) {
	chat := []byte("data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"response\":{\"model\":\"vendor-x\"},\"choices\":[]}\n")
	if got := rewriteSSEDataLineModel(chat, "virtual/v", "openai"); string(got) != string(chat) {
		t.Fatalf("chat chunk was rewritten: %s", got)
	}
	ev := []byte("data: {\"type\":\"response.completed\",\"response\":{\"model\":\"m\"}}\n")
	if got := rewriteSSEDataLineModel(ev, "virtual/v", "openai"); !strings.Contains(string(got), `"model":"virtual/v"`) {
		t.Fatalf("responses event was not rewritten: %s", got)
	}
}

// A stateful request's history lives upstream, so its estimate is only a lower bound: the
// first-token deadline is scaled to the target's input window instead (up to a cap), when known.
func TestStatefulTTFTTokensUseInputWindow(t *testing.T) {
	cfg, err := config.Load([]byte(`
version: 2
server:
  allow_anonymous: true
providers:
  p:
    endpoint:
      base_url: http://127.0.0.1:1
    keys: ["k"]
    passthrough: ["m", "unknown"]
`), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	window := 100_000
	cat.SetModelHealthForTest("p/m", catalog.StatusHealthy, &config.Capabilities{MaxInputTokens: &window})
	s := &Server{catalog: cat}

	ins := tokenest.Inspection{}
	ins.Capabilities.EstimatedInputTokens = 6
	if got := s.statefulTTFTTokens(ins, "p/m", nil); got != 6 {
		t.Fatalf("stateless request: got %d, want its own estimate 6", got)
	}
	ins.Responses.Stateful = true
	if got := s.statefulTTFTTokens(ins, "p/m", nil); got != window {
		t.Fatalf("stateful request: got %d, want the input window %d", got, window)
	}
	if got := s.statefulTTFTTokens(ins, "p/unknown", nil); got != 6 {
		t.Fatalf("stateful request, unknown window: got %d, want the estimate 6", got)
	}
}

// The assumed history is capped, so a huge input window cannot switch slow-first-token
// fallback off; a visible estimate above the cap still wins.
func TestStatefulTTFTTokensCapped(t *testing.T) {
	cfg, err := config.Load([]byte(`
version: 2
server:
  allow_anonymous: true
providers:
  p:
    endpoint:
      base_url: http://127.0.0.1:1
    keys: ["k"]
    passthrough: ["huge"]
`), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	window := 1_000_000
	cat.SetModelHealthForTest("p/huge", catalog.StatusHealthy, &config.Capabilities{ContextWindow: &window})
	s := &Server{catalog: cat}

	ins := tokenest.Inspection{}
	ins.Responses.Stateful = true
	ins.Capabilities.EstimatedInputTokens = 6
	if got := s.statefulTTFTTokens(ins, "p/huge", nil); got != statefulTTFTAssumedTokensCap {
		t.Fatalf("stateful request on a 1M window: got %d tokens, want the cap %d", got, statefulTTFTAssumedTokensCap)
	}
	// Worst case at default settings: base + 64s, not base + ~500s.
	budget := router.EffectiveTTFTBudget(30*time.Second, 500*time.Millisecond, s.statefulTTFTTokens(ins, "p/huge", nil))
	if budget != 94*time.Second {
		t.Fatalf("worst-case stateful budget = %v, want 1m34s", budget)
	}

	ins.Capabilities.EstimatedInputTokens = 300_000
	if got := s.statefulTTFTTokens(ins, "p/huge", nil); got != 300_000 {
		t.Fatalf("visible estimate above the cap: got %d, want the estimate 300000", got)
	}
	ins.Responses.Stateful = false
	if got := s.statefulTTFTTokens(ins, "p/huge", nil); got != 300_000 {
		t.Fatalf("stateless request: got %d, want its own estimate", got)
	}
}
