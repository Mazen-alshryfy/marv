package proxy

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// A chat request naming a TypeSafe model is refused without contacting the provider:
// TypeSafe has no chat API and marv has no translation to its dialect.
func TestTypeSafeModelRefusesChatRequests(t *testing.T) {
	var inference atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"models":[{"name":"jev-latest"}]}`))
			return
		}
		inference.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(ts.Close)
	srv, _ := newReviewTestServer(t, `
version: 2
server:
  allow_anonymous: true
providers:
  ts:
    endpoint:
      dialects: [typesafe]
      base_url: `+ts.URL+`
    keys: ["k"]
    passthrough: ["jev-latest"]
`)
	for _, tc := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"ts/jev-latest","messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/messages", `{"model":"ts/jev-latest","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/responses", `{"model":"ts/jev-latest","input":"hi"}`},
	} {
		resp, body := postJSON(t, srv.URL+tc.path, tc.body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: expected a 400 dialect refusal, got %d %s", tc.path, resp.StatusCode, body)
		}
	}
	if n := inference.Load(); n != 0 {
		t.Fatalf("the TypeSafe provider received %d inference request(s) for chat clients", n)
	}
}
