package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
)

// newDialectRouter builds a router over a fake TypeSafe server and a fake chat server,
// with the given virtual providers and routing sections.
func newDialectRouter(t *testing.T, ts *fakeTypeSafe, rest string) *Router {
	t.Helper()
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"small"},{"id":"big"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(chat.Close)
	cfg, err := config.Load([]byte(`
version: 2
server:
  allow_anonymous: true
providers:
  ts:
    endpoint:
      dialects: [typesafe]
      base_url: `+ts.srv.URL+`
    keys: ["ts-secret"]
  chat:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: `+chat.URL+`
    local: true
    discover: true
`+rest), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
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
	return rt
}

// A virtual model answers only the dialects it serves. Asking in another is a dialect
// mismatch, as for a concrete model, and never a search for an eligible target.
// Translation is one way: a chat target can answer a TypeSafe request, a TypeSafe target
// cannot answer a chat request.
func TestVirtualModelRefusesOtherDialects(t *testing.T) {
	ts := newFakeTypeSafe(t)
	rt := newDialectRouter(t, ts, `
virtual_providers:
  virtual:
    models:
      answers:
        type: simple
        route:
          target: ts/jev-latest
          fallbacks:
            - target: ts/jev-preview
              weight: 100
      chat:
        type: simple
        route:
          target: chat/small
      openai-only:
        type: simple
        dialects: [openai]
        route:
          target: chat/small
routing:
  rules:
    - name: by-dialect
      scope: all
      when: 'model == "default" && dialect == "typesafe"'
      target: virtual/answers
    - name: default-chat
      scope: all
      when: 'model == "default"'
      target: virtual/chat
    - name: wrong-way
      scope: all
      when: 'model == "misrouted"'
      target: virtual/answers
  catch_all: virtual/openai-only
`)
	snap := rt.Snapshot()
	if got := strings.Join(snap.VirtualModelDialects("virtual/answers"), ","); got != "typesafe" {
		t.Fatalf("virtual/answers serves %q", got)
	}
	if got := strings.Join(snap.ModelDialects("ts/jev-latest"), ",") + "|" + strings.Join(snap.ModelDialects("chat/small"), ",") + "|" + strings.Join(snap.ModelDialects("virtual/openai-only"), ","); got != "typesafe|openai,anthropic,typesafe|openai" {
		t.Fatalf("ModelDialects = %q", got)
	}
	if snap.ModelDialects("nope/m") != nil || snap.VirtualModelDialects("chat/small") != nil {
		t.Fatalf("an unknown provider or a real model has no virtual-model dialects")
	}

	route := func(model, dialect string) (*Decision, error) {
		return rt.Route(context.Background(), Request{RequestedModel: model, Dialect: dialect, PromptExcerpt: "x"})
	}
	for _, tc := range []struct {
		model, dialect string
		want           string // first candidate, or "" for an error
		wantErr        error
		errHas, errNot string
	}{
		{model: "virtual/answers", dialect: "typesafe", want: "ts/jev-latest"},
		{model: "virtual/answers", dialect: "openai", wantErr: ErrDialectMismatch, errHas: `"virtual/answers" serves typesafe`},
		{model: "virtual/answers", dialect: "anthropic", wantErr: ErrDialectMismatch, errHas: `endpoint expects "anthropic"`},
		{model: "virtual/chat", dialect: "openai", want: "chat/small"},
		{model: "virtual/chat", dialect: "anthropic", want: "chat/small"},
		// A chat target can answer a /v1/systemone request (it is translated), so a simple
		// virtual model over chat targets serves that too, unless it says otherwise.
		{model: "virtual/chat", dialect: "typesafe", want: "chat/small"},
		{model: "chat/small", dialect: "typesafe", want: "chat/small"},
		{model: "virtual/openai-only", dialect: "typesafe", wantErr: ErrDialectMismatch, errHas: `"virtual/openai-only" serves openai,`},
		// (The reverse never works: see TestTypeSafeIsNeverAChatTarget.)
		{model: "virtual/openai-only", dialect: "openai", want: "chat/small"},
		{model: "virtual/openai-only", dialect: "anthropic", wantErr: ErrDialectMismatch, errHas: `"virtual/openai-only" serves openai,`},
		// Rules see the dialect, so one model name can mean a different model per endpoint.
		{model: "default", dialect: "typesafe", want: "ts/jev-latest"},
		{model: "default", dialect: "openai", want: "chat/small"},
		// A rule that sends a request to a model that cannot serve it: the client is not
		// told which model that was.
		{model: "misrouted", dialect: "openai", wantErr: ErrDialectMismatch, errNot: "answers"},
		// The top-level catch_all is for unknown models of a dialect it serves.
		{model: "unknown-model", dialect: "openai", want: "chat/small"},
		{model: "unknown-model", dialect: "typesafe", wantErr: ErrModelNotFound, errHas: `"unknown-model"`, errNot: "openai-only"},
		// No dialect given (internal callers): no check.
		{model: "virtual/answers", dialect: "", want: "ts/jev-latest"},
	} {
		dec, err := route(tc.model, tc.dialect)
		name := tc.model + " as " + tc.dialect
		if tc.wantErr == nil {
			if err != nil || len(dec.Candidates) == 0 || dec.Candidates[0].CanonicalID != tc.want {
				t.Errorf("%s: want %s, got err=%v dec=%+v", name, tc.want, err, dec.Candidates)
			}
			continue
		}
		if !errors.Is(err, tc.wantErr) || !strings.Contains(err.Error(), tc.errHas) || (tc.errNot != "" && strings.Contains(err.Error(), tc.errNot)) {
			t.Errorf("%s: want %v containing %q (and not %q), got %v", name, tc.wantErr, tc.errHas, tc.errNot, err)
		}
	}
	// A TypeSafe virtual model has fallbacks like any other.
	dec, err := route("virtual/answers", "typesafe")
	if err != nil || len(dec.Candidates) != 2 || dec.Candidates[1].CanonicalID != "ts/jev-preview" {
		t.Fatalf("TypeSafe virtual model plan: err=%v candidates=%+v", err, dec.Candidates)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if len(ts.requests) != 0 {
		t.Fatalf("routing alone must not call the TypeSafe server")
	}
}

// Issue #59: a classifier whose primary speaks TypeSafe (called on /v1/systemone with a
// choice question) and whose fallback is a chat model on another provider (called on
// /v1/chat/completions with the classifier prompt), here OpenRouter's
// `typesafe/jev-router`, whose ID contains a slash. When the primary fails, the fallback
// has to be asked in its own dialect and its answer has to pick the class.
func TestClassifierFallsBackFromTypeSafeToChatModel(t *testing.T) {
	ts := newFakeTypeSafe(t)
	var mu sync.Mutex
	var orBodies []map[string]any
	var orAuth []string
	orAnswer, orStatus := `{"class":"deep"}`, 0
	openrouter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"typesafe/jev-router","supported_parameters":["response_format","structured_outputs","max_tokens","temperature"]},{"id":"qwen/qwen4-max"}]}`))
		case "/v1/chat/completions":
			body, _ := io.ReadAll(r.Body)
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			defer mu.Unlock()
			orBodies = append(orBodies, req)
			orAuth = append(orAuth, r.Header.Get("Authorization"))
			if orStatus != 0 {
				w.WriteHeader(orStatus)
				_, _ = w.Write([]byte(`{"error":{"message":"nope"}}`))
				return
			}
			out, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": orAnswer}}}})
			_, _ = w.Write(out)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(openrouter.Close)

	rt := newDialectRouter(t, ts, `
  openrouter:
    endpoint:
      base_url: `+openrouter.URL+`
    keys: ["or-secret"]
    discover: true
virtual_providers:
  virtual:
    models:
      coder:
        type: complex
        classifier:
          target: ts/jev-latest
          fallbacks:
            - target: openrouter/typesafe/jev-router
              weight: 100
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
`)
	if e, ok := rt.catalog.Get("openrouter/typesafe/jev-router"); !ok || e.UpstreamID != "typesafe/jev-router" || e.Status != catalog.StatusHealthy {
		t.Fatalf("the fallback classifier model must resolve in the catalog: %+v (found=%v)", e, ok)
	}
	route := func() *Decision {
		t.Helper()
		// Clear cooldowns left by the previous case's failures.
		rt.catalog.RecordSuccess("ts", "jev-latest", 0)
		rt.catalog.RecordSuccess("openrouter", "typesafe/jev-router", 0)
		dec, err := rt.Route(context.Background(), Request{RequestedModel: "virtual/coder", Dialect: "anthropic", PromptExcerpt: "refactor the whole scheduler"})
		if err != nil {
			t.Fatalf("route: %v", err)
		}
		return dec
	}
	calls := func() (typeSafe, chat int) {
		ts.mu.Lock()
		typeSafe = len(ts.requests)
		ts.mu.Unlock()
		mu.Lock()
		defer mu.Unlock()
		return typeSafe, len(orBodies)
	}

	// Primary healthy: it classifies, and the fallback is not called.
	ts.set("fast", 0)
	dec := route()
	if dec.ClassifierChoice != "fast" || dec.ClassifierModel != "ts/jev-latest" || dec.Candidates[0].CanonicalID != "chat/small" {
		t.Fatalf("primary: choice=%q model=%q candidates=%+v", dec.ClassifierChoice, dec.ClassifierModel, dec.Candidates)
	}
	if tsN, orN := calls(); tsN != 1 || orN != 0 {
		t.Fatalf("primary healthy: typesafe=%d openrouter=%d calls", tsN, orN)
	}

	// Primary down (5xx, then overloaded): the fallback is asked as a chat model and its
	// answer picks the class.
	for i, status := range []int{http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusTooManyRequests} {
		ts.set("fast", status)
		dec = route()
		if dec.ClassifierChoice != "deep" || dec.ClassifierModel != "openrouter/typesafe/jev-router" || dec.UsedCatchAll || dec.Candidates[0].CanonicalID != "chat/big" {
			t.Fatalf("primary %d: choice=%q model=%q catch_all=%v err=%q candidates=%+v", status, dec.ClassifierChoice, dec.ClassifierModel, dec.UsedCatchAll, dec.ClassifierError, dec.Candidates)
		}
		if _, orN := calls(); orN != i+1 {
			t.Fatalf("primary %d: openrouter was called %d times, want %d", status, orN, i+1)
		}
	}
	mu.Lock()
	req := orBodies[0]
	auth := orAuth[0]
	mu.Unlock()
	if req["model"] != "typesafe/jev-router" || auth != "Bearer or-secret" {
		t.Fatalf("fallback request: model=%v auth=%q", req["model"], auth)
	}
	msgs, _ := req["messages"].([]any)
	if len(msgs) != 2 || msgs[1].(map[string]any)["content"] != "refactor the whole scheduler" || !strings.Contains(msgs[0].(map[string]any)["content"].(string), "deep") {
		t.Fatalf("fallback request is not the chat classifier prompt: %v", req["messages"])
	}
	if _, typeSafeShape := req["questions"]; typeSafeShape || req["response_format"] == nil {
		t.Fatalf("fallback request must be Chat Completions with a response_format, got keys %v", keysOf(req))
	}

	// Both down, or the fallback answers nonsense: the catch_all serves the request.
	for name, set := range map[string]func(){
		"fallback 5xx":      func() { orStatus = http.StatusBadGateway },
		"fallback nonsense": func() { orStatus, orAnswer = 0, `I think this is a hard one` },
		"fallback bail_out": func() { orStatus, orAnswer = 0, `{"class":"bail_out"}` },
	} {
		mu.Lock()
		set()
		mu.Unlock()
		dec = route()
		if !dec.UsedCatchAll || dec.Candidates[0].CanonicalID != "chat/small" {
			t.Fatalf("%s: want the catch_all, got choice=%q catch_all=%v candidates=%+v", name, dec.ClassifierChoice, dec.UsedCatchAll, dec.Candidates)
		}
	}

	// Primary back: it classifies again.
	ts.set("deep", 0)
	if dec = route(); dec.ClassifierModel != "ts/jev-latest" || dec.ClassifierChoice != "deep" {
		t.Fatalf("after recovery: model=%q choice=%q", dec.ClassifierModel, dec.ClassifierChoice)
	}
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// Issue #59, the other half: if OpenRouter did not list the fallback model, marv still
// starts, reports the model as not listed, never calls it, and classifies with the
// primary alone (falling to the catch_all when that is down too).
func TestClassifierFallbackNotListedUpstream(t *testing.T) {
	ts := newFakeTypeSafe(t)
	var chatCalls int
	var mu sync.Mutex
	openrouter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen/qwen4-max"}]}`))
			return
		}
		mu.Lock()
		chatCalls++
		mu.Unlock()
		http.NotFound(w, r)
	}))
	t.Cleanup(openrouter.Close)
	rt := newDialectRouter(t, ts, `
  openrouter:
    endpoint:
      base_url: `+openrouter.URL+`
    keys: ["or-secret"]
    discover: true
virtual_providers:
  virtual:
    models:
      coder:
        type: complex
        classifier:
          target: ts/jev-latest
          fallbacks:
            - target: openrouter/typesafe/jev-router
              weight: 100
        catch_all:
          target: chat/small
        classes:
          - name: fast
            signals: ["short question"]
            examples: ["hi"]
            route:
              target: chat/small
          - name: deep
            signals: ["complex task"]
            examples: ["design a consensus protocol"]
            route:
              target: chat/big
`)
	e, ok := rt.catalog.Get("openrouter/typesafe/jev-router")
	if !ok || e.Status == catalog.StatusHealthy || !strings.Contains(e.StatusReason, "not listed") {
		t.Fatalf("an unlisted classifier fallback must be tracked and reported: %+v (found=%v)", e, ok)
	}
	req := Request{RequestedModel: "virtual/coder", Dialect: "openai", PromptExcerpt: "x"}

	ts.set("deep", 0)
	dec, err := rt.Route(context.Background(), req)
	if err != nil || dec.ClassifierChoice != "deep" || dec.ClassifierModel != "ts/jev-latest" {
		t.Fatalf("primary alone: err=%v choice=%q model=%q", err, dec.ClassifierChoice, dec.ClassifierModel)
	}
	ts.set("deep", http.StatusInternalServerError)
	dec, err = rt.Route(context.Background(), req)
	if err != nil || !dec.UsedCatchAll || dec.Candidates[0].CanonicalID != "chat/small" {
		t.Fatalf("primary down, fallback unlisted: err=%v catch_all=%v candidates=%+v", err, dec.UsedCatchAll, dec.Candidates)
	}
	mu.Lock()
	defer mu.Unlock()
	if chatCalls != 0 {
		t.Fatalf("an unlisted model was called %d times", chatCalls)
	}
}
