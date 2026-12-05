package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/telemetry"
)

// POST /v1/systemone is relayed unchanged, except for the model name and the key, to a
// TypeSafe provider, and the answer comes back.
func TestSystemOnePassthrough(t *testing.T) {
	const answer = `{"model":"jev-1.14.0","answers":{"q":{"type":"choice","choice":"a","confidence":0.9}},"usage":{"input_tokens":385,"output_tokens":38}}`
	var mu sync.Mutex
	var bodies, auths, paths []string
	var chatCalls int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"models":[{"name":"jev-latest"}]}`))
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies, auths, paths = append(bodies, string(b)), append(auths, r.Header.Get("Authorization")), append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(ts.Close)
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			mu.Lock()
			chatCalls++
			mu.Unlock()
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(chat.Close)
	srv, _ := newReviewTestServer(t, `
version: 2
server:
  allow_anonymous: true
providers:
  ts:
    endpoint:
      dialects: [typesafe]
      base_url: `+ts.URL+`
    keys: ["ts-secret"]
    passthrough: ["jev-latest"]
  chat:
    endpoint:
      base_url: `+chat.URL+`
    keys: ["k"]
    passthrough: ["m"]
virtual_providers:
  virtual:
    models:
      plain:
        type: simple
        route:
          target: chat/m
      viats:
        type: simple
        route:
          target: ts/jev-latest
      smart:
        type: complex
        classifier:
          target: ts/jev-latest
        catch_all:
          target: chat/m
        classes:
          - name: fast
            signals: ["short question"]
            examples: ["hi"]
            route:
              target: chat/m
          - name: deep
            signals: ["complex task"]
            examples: ["design a protocol"]
            route:
              target: chat/m
routing:
  catch_all: virtual/smart
`)
	const req = `{"model":"ts/jev-latest","state":"some content","stream":true,"questions":{"q":{"type":"choice","instructions":"pick","criteria":{"a":"A","b":"B"}}}}`
	resp, body := postJSON(t, srv.URL+"/v1/systemone", req)
	// response_model_mode defaults to "requested", so `model` echoes the name the client
	// used, as on the chat endpoints; everything else is the upstream's answer.
	wantAnswer := strings.Replace(answer, `"jev-1.14.0"`, `"ts/jev-latest"`, 1)
	if resp.StatusCode != http.StatusOK || string(body) != wantAnswer {
		t.Fatalf("expected the upstream answer with the requested model name, got %d %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("unexpected content type %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 || paths[0] != "/v1/systemone" || auths[0] != "Bearer ts-secret" {
		t.Fatalf("expected one keyed /v1/systemone call, got paths=%v auths=%v", paths, auths)
	}
	var sent, want map[string]any
	if err := json.Unmarshal([]byte(bodies[0]), &sent); err != nil {
		t.Fatalf("upstream body: %v", err)
	}
	_ = json.Unmarshal([]byte(req), &want)
	want["model"] = "jev-latest"
	if a, b := mustJSON(t, sent), mustJSON(t, want); a != b {
		t.Fatalf("upstream body changed beyond the model name:\n got %s\nwant %s", a, b)
	}

	// A complex virtual model does not serve the endpoint: the request has no prompt to
	// classify, so it is a 400 dialect mismatch, and the classifier is not called (it is
	// the TypeSafe server here, so a call would show up in bodies). An unknown model does
	// not fall into a top-level catch_all that cannot serve the endpoint: it stays
	// unknown. Neither reaches an upstream. (Chat models do serve the endpoint, by
	// translation: see TestSystemOneTranslatedForChatModels.)
	for model, want := range map[string]int{
		"virtual/smart": http.StatusBadRequest,
		"no-such-model": http.StatusNotFound,
	} {
		mu.Unlock()
		resp, body := postJSON(t, srv.URL+"/v1/systemone", `{"model":"`+model+`","state":"x","questions":{}}`)
		mu.Lock()
		if resp.StatusCode != want {
			t.Fatalf("%s: expected %d, got %d %s", model, want, resp.StatusCode, body)
		}
		if want == http.StatusBadRequest && !strings.Contains(string(body), "typesafe") {
			t.Fatalf("%s: the 400 should name the dialect, got %s", model, body)
		}
	}
	// And the other way round: a TypeSafe virtual model on a chat endpoint is a 400.
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"} {
		mu.Unlock()
		resp, body := postJSON(t, srv.URL+path, `{"model":"virtual/viats","max_tokens":5,"input":"hi","messages":[{"role":"user","content":"hi"}]}`)
		mu.Lock()
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "serves typesafe") {
			t.Fatalf("%s to a TypeSafe virtual model: expected a 400 dialect mismatch, got %d %s", path, resp.StatusCode, body)
		}
	}
	if chatCalls != 0 || len(bodies) != 1 {
		t.Fatalf("refused requests reached an upstream: chat=%d typesafe=%d", chatCalls, len(bodies))
	}

	// A simple virtual model whose target is a TypeSafe model serves the endpoint.
	mu.Unlock()
	resp, body = postJSON(t, srv.URL+"/v1/systemone", `{"model":"virtual/viats","state":"x","questions":{}}`)
	mu.Lock()
	if resp.StatusCode != http.StatusOK || len(bodies) != 2 || !strings.Contains(bodies[1], `"jev-latest"`) {
		t.Fatalf("virtual model with a TypeSafe target: got %d %s (upstream calls %d)", resp.StatusCode, body, len(bodies))
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A /v1/systemone request for a chat model is translated: the model is asked to rate the
// options, and the client gets a TypeSafe answer built from the ratings. A TypeSafe
// virtual model can therefore fall back to a chat model.
func TestSystemOneTranslatedForChatModels(t *testing.T) {
	const ratings = `{"intent":{"refund":80,"replace":20}}`
	var mu sync.Mutex
	var tsCalls int
	var chatBodies, chatPaths []string
	tsDown := true
	chatContent := ratings
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"models":[{"name":"jev-latest"}]}`))
			return
		}
		mu.Lock()
		defer mu.Unlock()
		tsCalls++
		if tsDown {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"detail":"QUEUE_FULL"}`))
			return
		}
		_, _ = w.Write([]byte(`{"model":"jev-1","answers":{"intent":{"type":"choice","choice":"replace","confidence":0.9,"probabilities":{"refund":0.1,"replace":0.9}}},"usage":{"input_tokens":3,"output_tokens":2}}`))
	}))
	t.Cleanup(ts.Close)
	chatHandler := func(listShape string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(listShape))
				return
			}
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			defer mu.Unlock()
			chatBodies, chatPaths = append(chatBodies, string(b)), append(chatPaths, r.URL.Path)
			if chatContent == "ERROR" {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"message":"slow down","type":"rate_limit_error"}}`))
				return
			}
			content, _ := json.Marshal(chatContent)
			if r.URL.Path == "/v1/messages" {
				_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[{"type":"text","text":` + string(content) + `}],"stop_reason":"end_turn","usage":{"input_tokens":40,"output_tokens":9}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"gpt-x","choices":[{"index":0,"message":{"role":"assistant","content":` + string(content) + `},"finish_reason":"stop"}],"usage":{"prompt_tokens":50,"completion_tokens":12,"total_tokens":62}}`))
		}
	}
	oai := httptest.NewServer(chatHandler(`{"data":[{"id":"m"}]}`))
	t.Cleanup(oai.Close)
	anth := httptest.NewServer(chatHandler(`{"data":[{"id":"m","type":"model"}],"has_more":false}`))
	t.Cleanup(anth.Close)

	srv, tel := newReviewTestServer(t, `
version: 2
server:
  allow_anonymous: true
providers:
  ts:
    endpoint:
      dialects: [typesafe]
      base_url: `+ts.URL+`
    keys: ["ts-secret"]
    passthrough: ["jev-latest"]
  oai:
    endpoint:
      base_url: `+oai.URL+`
    keys: ["k"]
    passthrough: ["m"]
  anth:
    endpoint:
      dialects: [anthropic]
      base_url: `+anth.URL+`
    keys: ["k"]
    passthrough: ["m"]
virtual_providers:
  virtual:
    models:
      answers:
        type: simple
        route:
          target: ts/jev-latest
          fallbacks:
            - target: oai/m
              weight: 100
`)
	const question = `"state":"Refund my order, it arrived broken.","questions":{"intent":{"type":"choice","instructions":"What does the customer want?","criteria":{"refund":"Money back","replace":"A new item"}}}}`
	type answer struct {
		Model   string `json:"model"`
		Answers map[string]struct {
			Type          string             `json:"type"`
			Choice        string             `json:"choice"`
			Confidence    float64            `json:"confidence"`
			Probabilities map[string]float64 `json:"probabilities"`
		} `json:"answers"`
		Usage map[string]int `json:"usage"`
	}
	ask := func(model string) (int, answer, string) {
		t.Helper()
		resp, body := postJSON(t, srv.URL+"/v1/systemone", `{"model":"`+model+`",`+question)
		var a answer
		_ = json.Unmarshal([]byte(body), &a)
		return resp.StatusCode, a, string(body)
	}
	lastRecord := func() telemetry.DecisionRecord {
		t.Helper()
		recent := tel.RingBuffer().Recent(1)
		if len(recent) != 1 {
			t.Fatalf("expected a decision record")
		}
		return recent[0]
	}

	for model, want := range map[string]struct {
		path, dialect string
		in, out       int
	}{
		"oai/m":  {"/v1/chat/completions", "openai", 50, 12},
		"anth/m": {"/v1/messages", "anthropic", 40, 9},
	} {
		mu.Lock()
		chatBodies, chatPaths = nil, nil
		mu.Unlock()
		status, a, body := ask(model)
		in := a.Answers["intent"]
		if status != http.StatusOK || a.Model != model || in.Type != "choice" || in.Choice != "refund" || in.Confidence != 0.8 || in.Probabilities["replace"] != 0.2 {
			t.Fatalf("%s: %d %s", model, status, body)
		}
		if a.Usage["input_tokens"] != want.in || a.Usage["output_tokens"] != want.out {
			t.Fatalf("%s: usage = %v", model, a.Usage)
		}
		mu.Lock()
		if len(chatPaths) != 1 || chatPaths[0] != want.path || !strings.Contains(chatBodies[0], "Refund my order") || !strings.Contains(chatBodies[0], `\"refund\": Money back`) || strings.Contains(chatBodies[0], `"questions"`) {
			t.Fatalf("%s: upstream got %v %v", model, chatPaths, chatBodies)
		}
		mu.Unlock()
		if rec := lastRecord(); !rec.Translated || rec.UpstreamDialect != want.dialect || rec.ClientDialect != "typesafe" || rec.Endpoint != systemOnePath {
			t.Fatalf("%s record: translated=%v upstream=%q client=%q", model, rec.Translated, rec.UpstreamDialect, rec.ClientDialect)
		}
	}

	// The TypeSafe virtual model: its TypeSafe primary is down, so the chat fallback
	// answers; once the primary is back it answers natively and the chat model is left alone.
	mu.Lock()
	chatBodies, chatPaths, tsCalls = nil, nil, 0
	mu.Unlock()
	status, a, body := ask("virtual/answers")
	if status != http.StatusOK || a.Answers["intent"].Choice != "refund" || a.Model != "virtual/answers" {
		t.Fatalf("fallback to the chat model: %d %s", status, body)
	}
	mu.Lock()
	if tsCalls == 0 || len(chatPaths) != 1 {
		t.Fatalf("expected the primary to be tried and the fallback to answer: typesafe=%d chat=%v", tsCalls, chatPaths)
	}
	tsDown, chatBodies, chatPaths = false, nil, nil
	mu.Unlock()
	// Let the primary's failure cooldown lapse by naming a fresh request after recovery.
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, a, body = ask("ts/jev-latest")
		if status == http.StatusOK || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status != http.StatusOK || a.Answers["intent"].Choice != "replace" || a.Answers["intent"].Confidence != 0.9 {
		t.Fatalf("native answer must be relayed as it is: %d %s", status, body)
	}

	// A chat model whose answer cannot be read is a failed candidate, not a guessed
	// answer; and an upstream error reaches the client in the TypeSafe shape.
	mu.Lock()
	chatContent = "The customer clearly wants a refund."
	mu.Unlock()
	if status, _, body = ask("oai/m"); status < 500 || strings.Contains(body, `"answers"`) {
		t.Fatalf("unreadable answer: expected a 5xx, got %d %s", status, body)
	}
	mu.Lock()
	chatContent = "ERROR"
	mu.Unlock()
	if status, _, body = ask("oai/m"); status != http.StatusTooManyRequests || !strings.Contains(body, `"detail":"slow down"`) {
		t.Fatalf("upstream error: got %d %s", status, body)
	}
	// What a chat model cannot be asked is refused before anything is sent.
	mu.Lock()
	chatBodies = nil
	mu.Unlock()
	resp, raw := postJSON(t, srv.URL+"/v1/systemone", `{"model":"oai/m","state":"x","questions":{"q":{"type":"score","criteria":{"a":"A"}}}}`)
	mu.Lock()
	defer mu.Unlock()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), `question type \"score\"`) || len(chatBodies) != 0 {
		t.Fatalf("untranslatable question: got %d %s (upstream calls %d)", resp.StatusCode, raw, len(chatBodies))
	}
}
