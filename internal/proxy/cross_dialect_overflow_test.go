package proxy

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A context-overflow 400 from an upstream of the other dialect is relayed to the client in
// the client's own error envelope, not the upstream's.
func TestCrossDialectOverflowIsRelayedInClientDialect(t *testing.T) {
	const upstreamMsg = "This model's maximum context length is 8192 tokens. However, your messages resulted in 9000 tokens."
	oai := modelsOnlyUpstream(t, "m", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"` + upstreamMsg + `","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`))
	})
	srv, tel := newReviewTestServer(t, `
version: 1
server:
  allow_anonymous: true
providers:
  oai:
    type: openai
    base_url: `+oai.URL+`
    passthrough: ["m"]
`)
	resp, body := postJSON(t, srv.URL+"/v1/messages", `{"model":"oai/m","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected the overflow 400, got %d %s", resp.StatusCode, body)
	}
	var env struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("body is not JSON: %v: %s", err, body)
	}
	if env.Type != "error" || env.Error.Type == "" {
		t.Fatalf("expected an Anthropic error envelope, got %s", body)
	}
	if !strings.Contains(env.Error.Message, "maximum context length is 8192") {
		t.Fatalf("the upstream's overflow message should survive translation, got %s", body)
	}
	if strings.Contains(body, `"code"`) || strings.Contains(body, `"param"`) {
		t.Fatalf("OpenAI-only envelope fields leaked to an Anthropic client: %s", body)
	}
	if rec := tel.RingBuffer().Recent(1)[0]; rec.StatusCode != http.StatusBadRequest {
		t.Fatalf("decision record should carry 400, got %d (%s)", rec.StatusCode, rec.Error)
	}
}
