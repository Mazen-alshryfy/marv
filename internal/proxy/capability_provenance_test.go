package proxy

import (
	"net/http"
	"strings"
	"testing"

	"github.com/mwpastore/marv/internal/config"
)

// A GPT-5 request whose max_completion_tokens exceeds the embedded table's
// limit gets a 400 that says the limit is marv's table value and how to
// override it, without the rule or its URL; the decision record carries both.
func TestCapabilityRejectionFromTableInErrorAndDecisionRecord(t *testing.T) {
	oai := modelsOnlyUpstream(t, "gpt-5.4-mini", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a rejected request reached the upstream: %s", r.URL.Path)
	})
	srv, tel := newReviewTestServer(t, `
version: 1
server:
  allow_anonymous: true
providers:
  oai:
    type: openai
    base_url: `+oai.URL+`
    passthrough: ["gpt-5.4-mini"]
`)
	resp, body := postJSON(t, srv.URL+"/v1/chat/completions",
		`{"model":"oai/gpt-5.4-mini","max_completion_tokens":200000,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("want 400, got %d %s", resp.StatusCode, body)
	}
	for _, s := range []string{"exceed max_output_tokens (128000)", "built-in capability table", "embedded_capabilities: false"} {
		if !strings.Contains(body, s) {
			t.Errorf("client error missing %q: %s", s, body)
		}
	}
	if strings.Contains(body, "developers.openai.com") || strings.Contains(body, "{gpt-5.4-mini") {
		t.Errorf("client error leaks the table rule or source: %s", body)
	}

	rec := tel.RingBuffer().Recent(1)[0]
	if rec.StatusCode != http.StatusBadRequest || len(rec.CapabilityRejections) != 1 {
		t.Fatalf("decision record: status %d rejections %+v", rec.StatusCode, rec.CapabilityRejections)
	}
	cr := rec.CapabilityRejections[0]
	if cr.Target != "oai/gpt-5.4-mini" || cr.Field != "max_output_tokens" || cr.Source == nil ||
		cr.Source.Kind != config.SourceEmbeddedTable ||
		cr.Source.Rule != "{gpt-5.4-mini,gpt-5.4-mini-2026-03-17}" ||
		cr.Source.URL != "https://developers.openai.com/api/docs/models/gpt-5.4-mini" {
		t.Fatalf("decision record rejection lacks table provenance: %+v (source %+v)", cr, cr.Source)
	}
}
