package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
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
version: 1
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
              target: ts/jev-latest
          - name: deep
            signals: ["complex task"]
            examples: ["design a protocol"]
            route:
              target: ts/jev-latest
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

	// Only a TypeSafe model can serve the endpoint. A chat model named directly is a 400
	// dialect mismatch; a virtual model with no TypeSafe target has nothing eligible (503),
	// as on /v1/responses. Neither request reaches an upstream.
	// A complex virtual model is not classified on this endpoint (the classifier here is
	// the TypeSafe server, so a call would show up in bodies): it resolves to its catch_all.
	for model, want := range map[string]int{"chat/m": http.StatusBadRequest, "virtual/plain": http.StatusServiceUnavailable, "virtual/smart": http.StatusServiceUnavailable} {
		mu.Unlock()
		resp, body := postJSON(t, srv.URL+"/v1/systemone", `{"model":"`+model+`","state":"x","questions":{}}`)
		mu.Lock()
		if resp.StatusCode != want {
			t.Fatalf("%s: expected %d, got %d %s", model, want, resp.StatusCode, body)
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
