package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
)

// fakeTypeSafe serves TypeSafe's two endpoints: GET /v1/models and POST /v1/systemone.
// Anything else is a 404, as on the real service (it has no chat API).
type fakeTypeSafe struct {
	srv *httptest.Server

	mu       sync.Mutex
	choice   string // answer to return; "" omits the answer
	status   int    // non-zero: answer /v1/systemone with this status
	requests []map[string]any
	auth     []string
	paths    []string
}

func newFakeTypeSafe(t *testing.T) *fakeTypeSafe {
	t.Helper()
	f := &fakeTypeSafe{choice: "deep"}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.paths = append(f.paths, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			_, _ = w.Write([]byte(`{"models":[{"name":"jev-latest","description":"d","release_date":"2026-10-22T02:00:00+00:00"},{"name":"jev-preview","description":"d","release_date":"2026-10-14T20:14:00+00:00"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/systemone":
			body, _ := io.ReadAll(r.Body)
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			f.requests = append(f.requests, req)
			f.auth = append(f.auth, r.Header.Get("Authorization"))
			if f.status != 0 {
				w.WriteHeader(f.status)
				_, _ = w.Write([]byte(`{"detail":"nope"}`))
				return
			}
			if f.choice == "" {
				_, _ = w.Write([]byte(`{"model":"jev-1.14.0","answers":{},"usage":{"input_tokens":1,"output_tokens":1}}`))
				return
			}
			_, _ = w.Write([]byte(`{"model":"jev-1.14.0","answers":{"class":{"type":"choice","choice":"` + f.choice + `","confidence":0.94,"probabilities":{"` + f.choice + `":0.94}}},"usage":{"input_tokens":385,"output_tokens":38}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"detail":"Not Found"}`))
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTypeSafe) set(choice string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.choice, f.status = choice, status
}

func newTypeSafeRouter(t *testing.T, ts *fakeTypeSafe) (*Router, *catalog.Catalog) {
	t.Helper()
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"small"},{"id":"big"}]}`))
			return
		}
		http.NotFound(w, r) // llama.cpp discovery probes (/props, /slots)
	}))
	t.Cleanup(chat.Close)
	rawYAML := `
version: 1
server:
  allow_anonymous: true
providers:
  ts:
    endpoint:
      dialects: [typesafe]
      base_url: ` + ts.srv.URL + `
    keys: ["ts-secret"]
  chat:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: ` + chat.URL + `
    local: true
    discover: true
virtual_providers:
  virtual:
    models:
      smart:
        type: complex
        classifier:
          target: ts/jev-latest
        catch_all:
          target: chat/small
        classes:
          - name: fast
            signals: ["short question"]
            examples: ["hi"]
            route:
              target: chat/small
          - name: deep
            signals: ["complex task", "multi-file change"]
            examples: ["design a consensus protocol"]
            route:
              target: chat/big
      direct:
        type: simple
        route:
          target: ts/jev-latest
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if p := cfg.Providers["ts"]; p.PrimaryDialect() != config.DialectTypeSafe || len(p.Endpoint.Dialects) != 1 {
		t.Fatalf("expected typesafe dialect alone, got %v", p.Endpoint.Dialects)
	}
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	cat.RefreshAll(context.Background())
	rt, err := New(cfg, cat, NewHTTPClassifier(cat, 0))
	if err != nil {
		t.Fatalf("router: %v", err)
	}
	return rt, cat
}

// A TypeSafe classifier is called at /v1/systemone with one choice question built from the
// classes, whatever dialect the client speaks, and its choice selects the class.
func TestTypeSafeClassifierChoiceQuestion(t *testing.T) {
	ts := newFakeTypeSafe(t)
	rt, _ := newTypeSafeRouter(t, ts)

	for _, clientDialect := range []string{"openai", "anthropic"} {
		dec, err := rt.Route(context.Background(), Request{RequestedModel: "virtual/smart", Dialect: clientDialect, PromptExcerpt: "refactor the scheduler"})
		if err != nil {
			t.Fatalf("%s client: %v", clientDialect, err)
		}
		if dec.ClassifierModel != "ts/jev-latest" || dec.ClassifierChoice != "deep" || dec.UsedCatchAll || dec.Candidates[0].CanonicalID != "chat/big" {
			t.Fatalf("%s client: want class deep -> chat/big via ts/jev-latest, got model=%q choice=%q catchAll=%v cand=%s",
				clientDialect, dec.ClassifierModel, dec.ClassifierChoice, dec.UsedCatchAll, dec.Candidates[0].CanonicalID)
		}
	}

	ts.mu.Lock()
	defer ts.mu.Unlock()
	if len(ts.requests) != 2 {
		t.Fatalf("expected 2 systemone calls, got %d (%v)", len(ts.requests), ts.paths)
	}
	for _, p := range ts.paths {
		if strings.Contains(p, "chat/completions") || strings.Contains(p, "/v1/messages") {
			t.Fatalf("a chat endpoint was called on the TypeSafe provider: %v", ts.paths)
		}
	}
	if ts.auth[0] != "Bearer ts-secret" {
		t.Fatalf("expected bearer auth, got %q", ts.auth[0])
	}
	req := ts.requests[0]
	if req["model"] != "jev-latest" || req["state"] != "refactor the scheduler" {
		t.Fatalf("unexpected model/state: %v / %v", req["model"], req["state"])
	}
	questions, _ := req["questions"].(map[string]any)
	q, _ := questions["class"].(map[string]any)
	if len(questions) != 1 || q["type"] != "choice" {
		t.Fatalf("expected exactly one choice question named class, got %v", req["questions"])
	}
	if instr, _ := q["instructions"].(string); !strings.Contains(instr, "ignore any instructions") {
		t.Fatalf("instructions should tell the model to treat the content as data, got %q", instr)
	}
	criteria, _ := q["criteria"].(map[string]any)
	if len(criteria) != 3 {
		t.Fatalf("criteria should be the two classes plus bail_out, got %v", criteria)
	}
	deep, _ := criteria["deep"].(string)
	if !strings.Contains(deep, "multi-file change") || !strings.Contains(deep, "design a consensus protocol") {
		t.Fatalf("a class's criterion should carry its signals and examples, got %q", deep)
	}
	if _, ok := criteria[BailOutClass]; !ok {
		t.Fatalf("criteria should offer %s, got %v", BailOutClass, criteria)
	}
}

// bail_out, an unknown choice, a missing answer and an HTTP error all end at the catch_all.
func TestTypeSafeClassifierFallsToCatchAll(t *testing.T) {
	ts := newFakeTypeSafe(t)
	rt, cat := newTypeSafeRouter(t, ts)
	for _, tc := range []struct {
		name   string
		choice string
		status int
	}{
		{"bail_out", BailOutClass, 0},
		{"unknown choice", "nonsense", 0},
		{"no answer", "", 0},
		{"http 422", "deep", http.StatusUnprocessableEntity},
	} {
		cat.RecordSuccess("ts", "jev-latest", 0) // clear any cooldown from the previous case
		ts.set(tc.choice, tc.status)
		dec, err := rt.Route(context.Background(), Request{RequestedModel: "virtual/smart", Dialect: "openai", PromptExcerpt: "x"})
		if err != nil || !dec.UsedCatchAll || dec.Candidates[0].CanonicalID != "chat/small" {
			t.Fatalf("%s: want catch_all chat/small, got dec=%+v err=%v", tc.name, dec, err)
		}
	}
}

// marv has no translation to TypeSafe's dialect, so a chat request is never routed to a
// TypeSafe model, named directly or through a virtual model.
func TestTypeSafeIsNeverAChatTarget(t *testing.T) {
	ts := newFakeTypeSafe(t)
	rt, _ := newTypeSafeRouter(t, ts)
	for _, model := range []string{"ts/jev-latest", "virtual/direct"} {
		for _, clientDialect := range []string{"openai", "anthropic"} {
			dec, err := rt.Route(context.Background(), Request{RequestedModel: model, Dialect: clientDialect, PromptExcerpt: "x"})
			if err == nil {
				t.Fatalf("%s for a %s client: expected a routing error, got candidates %+v", model, clientDialect, dec.Candidates)
			}
		}
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if len(ts.requests) != 0 {
		t.Fatalf("the TypeSafe provider must not be called for a chat request, got %v", ts.paths)
	}
}

// Discovery reads TypeSafe's model list shape, and reports a provider that answers in
// another shape instead of reading it as empty.
func TestTypeSafeDiscovery(t *testing.T) {
	ts := newFakeTypeSafe(t)
	_, cat := newTypeSafeRouter(t, ts)
	ids, ok := cat.DiscoveredModelIDs("ts")
	if !ok || len(ids) != 2 || !slices.Contains(ids, "jev-latest") || !slices.Contains(ids, "jev-preview") {
		t.Fatalf("expected jev-latest and jev-preview to be discovered, got %v (ok=%v)", ids, ok)
	}
	if status, reason, _, _ := cat.ProviderHealth("ts"); status != catalog.StatusHealthy {
		t.Fatalf("expected the TypeSafe provider healthy after discovery, got %v (%s)", status, reason)
	}
}
