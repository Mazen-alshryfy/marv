package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mwpastore/marv/internal/telemetry"
)

const (
	anthStartCached = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"model\":\"c\",\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":5,\"output_tokens\":1}}}\n\n"
	anthDeltaStop   = "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":9}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	oaiUsageChunk   = `data: {"id":"c","model":"m","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}` + "\n\n"
	oaiStopNoDone   = `data: {"id":"c","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":null}` + "\n\n"

	oaiJSONUsage   = `{"id":"x","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"the word \"usage\" in content"},"finish_reason":"stop"}],"usage":{"prompt_tokens":15,"completion_tokens":5,"total_tokens":20}}`
	oaiJSONNoUsage = `{"id":"x","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`
	anthJSONUsage  = `{"id":"m1","type":"message","role":"assistant","model":"c","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":12,"cache_creation_input_tokens":8,"cache_read_input_tokens":100,"output_tokens":7}}`

	respJSONUsage  = `{"id":"r","object":"response","status":"completed","model":"m","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":20,"input_tokens_details":{"cached_tokens":4},"output_tokens":6,"output_tokens_details":{"reasoning_tokens":2},"total_tokens":26}}`
	respCreated    = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"model\":\"m\",\"status\":\"in_progress\",\"usage\":null}}\n\n"
	respTextDelta  = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n"
	respCompleted  = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"model\":\"m\",\"status\":\"completed\",\"usage\":{\"input_tokens\":20,\"output_tokens\":6,\"total_tokens\":26}}}\n\n"
	usageTestYAML1 = `
version: 1
server:
  allow_anonymous: true
providers:
  oai:
    endpoint:
      base_url: `
)

func usageTestConfig(oaiURL, anthURL string) string {
	return usageTestYAML1 + oaiURL + `
    passthrough: ["m"]
  anth:
    endpoint:
      dialects: [anthropic]
      base_url: ` + anthURL + `
    keys: ["k"]
    passthrough: ["c"]
`
}

func counterValue(t *testing.T, tel *telemetry.Collector, name string, match map[string]string) float64 {
	t.Helper()
	h := &countHarness{tel: tel}
	return h.counter(t, name, match)
}

func TestTokenUsageCounters(t *testing.T) {
	const (
		chat     = "/v1/chat/completions"
		messages = "/v1/messages"
		resp     = "/v1/responses"
	)
	type upstream struct {
		stream bool
		body   string   // non-streaming body
		chunks []string // SSE chunks
	}
	cases := []struct {
		name       string
		path       string
		model      string // oai/m or anth/c
		up         upstream
		in, out    float64
		wantMissed bool
	}{
		{"chat non-stream", chat, "oai/m", upstream{body: oaiJSONUsage}, 15, 5, false},
		{"chat non-stream without usage", chat, "oai/m", upstream{body: oaiJSONNoUsage}, 0, 0, true},
		{"chat stream with include_usage", chat, "oai/m", upstream{stream: true, chunks: []string{oaiRole, oaiText, oaiStopNoDone, oaiUsageChunk, "data: [DONE]\n\n"}}, 11, 3, false},
		{"chat stream without usage", chat, "oai/m", upstream{stream: true, chunks: []string{oaiRole, oaiText, oaiStop}}, 0, 0, true},
		{"messages non-stream with cache", messages, "anth/c", upstream{body: anthJSONUsage}, 120, 7, false},
		{"messages stream", messages, "anth/c", upstream{stream: true, chunks: []string{anthStartCached, anthText, anthDeltaStop}}, 15, 9, false},
		{"responses non-stream", resp, "oai/m", upstream{body: respJSONUsage}, 20, 6, false},
		{"responses stream", resp, "oai/m", upstream{stream: true, chunks: []string{respCreated, respTextDelta, respCompleted}}, 20, 6, false},
		{"translated non-stream anthropic client", messages, "oai/m", upstream{body: oaiJSONUsage}, 15, 5, false},
		// The translated Anthropic body always has a usage object; marv must read the
		// upstream's (absent) usage, not the zeros the translation fills in.
		{"translated non-stream anthropic client without usage", messages, "oai/m", upstream{body: oaiJSONNoUsage}, 0, 0, true},
		{"translated non-stream openai client", chat, "anth/c", upstream{body: anthJSONUsage}, 120, 7, false},
		{"translated stream anthropic client", messages, "oai/m", upstream{stream: true, chunks: []string{oaiRole, oaiText, oaiStopNoDone, oaiUsageChunk, "data: [DONE]\n\n"}}, 11, 3, false},
		{"translated stream openai client", chat, "anth/c", upstream{stream: true, chunks: []string{anthStartCached, anthText, anthDeltaStop}}, 15, 9, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mk := func(model string) *httptest.Server {
				if tc.up.stream {
					return sseUpstream(t, model, tc.up.chunks...)
				}
				return jsonUpstream(t, model, tc.up.body)
			}
			var oai, anth *httptest.Server
			if strings.HasPrefix(tc.model, "oai/") {
				oai, anth = mk("m"), jsonUpstream(t, "c", "{}")
			} else {
				oai, anth = jsonUpstream(t, "m", "{}"), mk("c")
			}
			srv, tel := newReviewTestServer(t, usageTestConfig(oai.URL, anth.URL))

			var body string
			stream := ""
			if tc.up.stream {
				stream = `"stream":true,`
			}
			switch tc.path {
			case resp:
				body = `{"model":"` + tc.model + `",` + stream + `"input":"hi"}`
			case messages:
				body = `{"model":"` + tc.model + `",` + stream + `"max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
			default:
				body = `{"model":"` + tc.model + `",` + stream + `"messages":[{"role":"user","content":"hi"}]}`
			}
			res, out := postJSON(t, srv.URL+tc.path, body)
			if res.StatusCode != http.StatusOK {
				t.Fatalf("status %d: %s", res.StatusCode, out)
			}

			provider, model := "oai", "m"
			if strings.HasPrefix(tc.model, "anth/") {
				provider, model = "anth", "c"
			}
			lbl := func(dir string) map[string]string {
				return map[string]string{"upstream_provider": provider, "upstream_model": model, "direction": dir}
			}
			if got := counterValue(t, tel, "marv_tokens_total", lbl("input")); got != tc.in {
				t.Errorf("input tokens = %v, want %v", got, tc.in)
			}
			if got := counterValue(t, tel, "marv_tokens_total", lbl("output")); got != tc.out {
				t.Errorf("output tokens = %v, want %v", got, tc.out)
			}
			missed := counterValue(t, tel, "marv_token_usage_missing_total", map[string]string{"upstream_provider": provider, "upstream_model": model})
			if want := map[bool]float64{true: 1, false: 0}[tc.wantMissed]; missed != want {
				t.Errorf("marv_token_usage_missing_total = %v, want %v", missed, want)
			}
			rec := tel.RingBuffer().Recent(1)[0]
			if tc.wantMissed != (rec.Usage == nil) {
				t.Errorf("decision usage = %+v, wantMissed %v", rec.Usage, tc.wantMissed)
			}
		})
	}
}

// A usage line is only parsed once the event it belongs to has been flushed downstream:
// note must keep it pending, and the bound on pending lines must hold for an upstream
// that never ends its events.
func TestSSEUsageTrackerDefersParsing(t *testing.T) {
	var tr sseUsageTracker
	tr.note([]byte(`data: {"usage":{"prompt_tokens":3,"completion_tokens":1}}` + "\n"))
	tr.note([]byte("event: x\n")) // not a data line
	tr.note([]byte(`data: {"choices":[]}` + "\n"))
	if tr.acc.PromptTokens != nil || len(tr.pending) != 1 {
		t.Fatalf("note parsed eagerly or kept the wrong lines: acc=%+v pending=%d", tr.acc, len(tr.pending))
	}
	for i := 0; i < 3*maxPendingUsageLines; i++ {
		tr.note([]byte(`data: {"usage":{"prompt_tokens":3,"completion_tokens":2}}` + "\n"))
	}
	if len(tr.pending) > maxPendingUsageLines {
		t.Fatalf("pending grew to %d", len(tr.pending))
	}
	if u := tr.result(); u == nil || u.InputTokens != 3 || u.OutputTokens != 2 {
		t.Fatalf("result = %+v", u)
	}
}
