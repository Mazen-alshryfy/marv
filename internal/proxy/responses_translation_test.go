package proxy

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// responseOutput decodes a Response object and returns its text and function calls.
func responseOutput(t *testing.T, body string) (resp map[string]any, text string, calls []map[string]any) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("response is not JSON: %v (%s)", err, body)
	}
	output, _ := resp["output"].([]any)
	for _, raw := range output {
		item := raw.(map[string]any)
		switch item["type"] {
		case "message":
			for _, p := range item["content"].([]any) {
				text += p.(map[string]any)["text"].(string)
			}
		case "function_call":
			calls = append(calls, item)
		}
	}
	return resp, text, calls
}

const responsesToolRequest = `"input":[{"role":"user","content":"Weather in Oslo?"}],"instructions":"Be brief.",` +
	`"tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}]`

// A server declared responses_api: false is sent a translated Chat Completions request,
// without ever being asked for /v1/responses, and its answer comes back as a Response.
func TestResponsesTranslatedToChatCompletions(t *testing.T) {
	h := newResponsesCapsHarness(t)
	h.declared.serveChat.Store(true)

	status, hdr, body := h.post(t, responsesPath, `{"model":"declared/m",`+responsesToolRequest+`}`)
	if status != http.StatusOK || hdr.Get("X-Marv-Model") != "declared/m" {
		t.Fatalf("expected declared/m to serve, got status=%d model=%q body=%s", status, hdr.Get("X-Marv-Model"), body)
	}
	if got := h.declared.pathsSeen(); !slices.Equal(got, []string{"/v1/chat/completions"}) {
		t.Fatalf("upstream paths = %v, want only /v1/chat/completions", got)
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(h.declared.lastBody()), &sent); err != nil {
		t.Fatalf("upstream body: %v", err)
	}
	msgs, _ := sent["messages"].([]any)
	if sent["model"] != "m" || len(msgs) != 2 || msgs[0].(map[string]any)["role"] != "system" || sent["input"] != nil {
		t.Fatalf("upstream did not get a Chat Completions request: %s", h.declared.lastBody())
	}

	resp, text, calls := responseOutput(t, body)
	if resp["object"] != "response" || resp["status"] != "completed" || resp["store"] != false || resp["model"] != "declared/m" {
		t.Fatalf("response envelope: %s", body)
	}
	if text != "chat-declared" || len(calls) != 1 || calls[0]["name"] != "get_weather" || calls[0]["call_id"] != "call_1" || calls[0]["arguments"] != `{"city":"Oslo"}` {
		t.Fatalf("response output: %s", body)
	}
	if u := resp["usage"].(map[string]any); u["input_tokens"].(float64) != 7 || u["output_tokens"].(float64) != 3 {
		t.Fatalf("usage: %v", u)
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content type = %q", ct)
	}
}

func TestResponsesTranslatedStream(t *testing.T) {
	h := newResponsesCapsHarness(t)
	h.declared.serveChat.Store(true)

	status, hdr, body := h.post(t, responsesPath, `{"model":"declared/m","stream":true,`+responsesToolRequest+`}`)
	if status != http.StatusOK || !strings.HasPrefix(hdr.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status=%d content-type=%q body=%s", status, hdr.Get("Content-Type"), body)
	}
	if !strings.Contains(h.declared.lastBody(), `"include_usage":true`) {
		t.Fatalf("a streamed translation must ask the upstream for usage: %s", h.declared.lastBody())
	}
	for _, want := range []string{
		"event: response.created\n", "event: response.output_text.delta\n", `"delta":"chat-declared"`,
		"event: response.function_call_arguments.done\n", `"arguments":"{\"city\":\"Oslo\"}"`,
		"event: response.completed\n", `"input_tokens":7`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream is missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "chat.completion.chunk") || strings.Contains(body, "[DONE]") {
		t.Fatalf("Chat Completions framing leaked into a Responses stream:\n%s", body)
	}
	if !strings.HasSuffix(strings.TrimSpace(body), "}") || strings.Index(body, "response.completed") < strings.Index(body, "response.function_call_arguments.done") {
		t.Fatalf("response.completed must be the last event:\n%s", body)
	}
}

// A server that does not say whether it serves /v1/responses is asked; when it answers
// 404 the same candidate is retried as Chat Completions before any fallback. Once that
// has worked, the route is not asked for again until the memory of it lapses.
func TestResponsesMissingEndpointRetriedAsChatCompletions(t *testing.T) {
	h := newResponsesHarness(t)
	h.nores.serveChat.Store(true)
	post := func(body string, wantModel string, wantPaths ...string) {
		t.Helper()
		h.nores.resetPaths()
		status, hdr, resp := h.post(body)
		if status != http.StatusOK || hdr.Get("X-Marv-Model") != wantModel {
			t.Fatalf("%s: status=%d model=%q body=%s", body, status, hdr.Get("X-Marv-Model"), resp)
		}
		if wantModel == "nores/m" && !strings.Contains(resp, "chat-nores") {
			t.Fatalf("%s: expected the Chat Completions answer, got %s", body, resp)
		}
		if got := h.nores.pathsSeen(); !slices.Equal(got, wantPaths) {
			t.Fatalf("%s: upstream paths = %v, want %v", body, got, wantPaths)
		}
	}

	post(`{"model":"virtual/nores-first","input":"hi"}`, "nores/m", responsesPath, "/v1/chat/completions")
	rec := h.lastRecord()
	if !rec.Translated || rec.UpstreamDialect != "openai" || rec.UpstreamModel != "m" || rec.Attempts != 2 {
		t.Fatalf("decision record: translated=%v dialect=%q model=%q attempts=%d", rec.Translated, rec.UpstreamDialect, rec.UpstreamModel, rec.Attempts)
	}
	// The 404 followed by a served Chat Completions request is proof: the next requests
	// skip the route, streaming or not.
	post(`{"model":"virtual/nores-first","input":"hi","stream":true}`, "nores/m", "/v1/chat/completions")
	post(`{"model":"nores/m","input":"hi"}`, "nores/m", "/v1/chat/completions")
	if n := h.good.hits.Load(); n != 0 {
		t.Fatalf("the fallback was used although the primary can serve the request (%d hits)", n)
	}

	// A request that needs the Responses API itself is never sent in another form, and
	// still asks for the route whatever is remembered: it moves on to a candidate that
	// serves it.
	post(`{"model":"virtual/nores-first","input":"hi","tools":[{"type":"web_search"}]}`, "good/m", responsesPath)
	post(`{"model":"virtual/nores-first","input":"hi","tools":[{"type":"custom","name":"c"}]}`, "good/m", responsesPath)
	post(`{"model":"virtual/nores-first","input":"hi","store":true}`, "good/m", responsesPath)

	// Once the memory lapses the route is asked for again, so an upgraded server is noticed.
	h.server.responsesMissing.Store("nores/m", time.Now().Add(-time.Second))
	post(`{"model":"nores/m","input":"hi"}`, "nores/m", responsesPath, "/v1/chat/completions")
}

// When the Chat Completions retry fails too, nothing is learned and its answer is
// handled like any Chat Completions answer: a 404 is the upstream's word on the model
// and is relayed, exactly as for a model declared responses_api: false.
func TestResponsesRetryThatFailsIsNotRemembered(t *testing.T) {
	h := newResponsesHarness(t) // nores answers 404 on every route
	for i := 0; i < 2; i++ {
		h.nores.resetPaths()
		if status, hdr, body := h.post(`{"model":"virtual/nores-first","input":"hi"}`); status != http.StatusNotFound || hdr.Get("X-Marv-Model") == "good/m" {
			t.Fatalf("expected the upstream 404 to be relayed, got status=%d model=%q body=%s", status, hdr.Get("X-Marv-Model"), body)
		}
		if got := h.nores.pathsSeen(); !slices.Equal(got, []string{responsesPath, "/v1/chat/completions"}) {
			t.Fatalf("try %d: upstream paths = %v (a failed retry must not be remembered)", i, got)
		}
	}

	caps := newResponsesCapsHarness(t) // declared answers 404 on every route too
	if status, _, _ := caps.post(t, responsesPath, `{"model":"virtual/declared-first","input":"hi"}`); status != http.StatusNotFound {
		t.Fatalf("declared responses_api: false: expected the same relayed 404, got %d", status)
	}
	if got := caps.declared.pathsSeen(); !slices.Equal(got, []string{"/v1/chat/completions"}) {
		t.Fatalf("declared responses_api: false: upstream paths = %v", got)
	}
}

// A model declared responses_api: true is taken at its word: a 404 from the route is
// about the model, so the request is not retried in another form even though the
// server would answer it as Chat Completions.
func TestResponsesDeclaredOnIsNotRetriedAsChatCompletions(t *testing.T) {
	h := newResponsesCapsHarness(t)
	h.claims.serveChat.Store(true)
	for i := 0; i < 2; i++ {
		h.claims.resetPaths()
		if status, _, body := h.post(t, responsesPath, `{"model":"claims/m","input":"hi"}`); status != http.StatusNotFound {
			t.Fatalf("expected the route's 404 to be relayed, got %d: %s", status, body)
		}
		if got := h.claims.pathsSeen(); !slices.Equal(got, []string{responsesPath}) {
			t.Fatalf("declared responses_api: true: upstream paths = %v, want only %s", got, responsesPath)
		}
	}
}

// An Anthropic-only provider serves a translatable /v1/responses request through
// /v1/messages, non-streaming and streaming.
func TestResponsesTranslatedToAnthropic(t *testing.T) {
	h := newResponsesHarness(t)
	h.anth.serveChat.Store(true)

	status, hdr, body := h.post(`{"model":"anth/m","max_output_tokens":64,` + responsesToolRequest + `}`)
	if status != http.StatusOK || hdr.Get("X-Marv-Model") != "anth/m" {
		t.Fatalf("status=%d model=%q body=%s", status, hdr.Get("X-Marv-Model"), body)
	}
	if got := h.anth.pathsSeen(); !slices.Equal(got, []string{"/v1/messages"}) {
		t.Fatalf("upstream paths = %v, want only /v1/messages", got)
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(h.anth.lastBody()), &sent); err != nil {
		t.Fatalf("upstream body: %v", err)
	}
	if msgs, _ := sent["messages"].([]any); len(msgs) != 1 || sent["max_tokens"].(float64) != 64 || sent["system"] == nil || sent["input"] != nil {
		t.Fatalf("upstream did not get an Anthropic Messages request: %s", h.anth.lastBody())
	}
	resp, text, calls := responseOutput(t, body)
	if resp["object"] != "response" || text != "chat-anth" || len(calls) != 1 || calls[0]["call_id"] != "toolu_1" || calls[0]["arguments"] != `{"city":"Oslo"}` {
		t.Fatalf("response: %s", body)
	}
	if rec := h.lastRecord(); !rec.Translated || rec.UpstreamDialect != "anthropic" {
		t.Fatalf("decision record: translated=%v dialect=%q", rec.Translated, rec.UpstreamDialect)
	}

	status, _, body = h.post(`{"model":"anth/m","stream":true,` + responsesToolRequest + `}`)
	if status != http.StatusOK {
		t.Fatalf("stream status=%d body=%s", status, body)
	}
	for _, want := range []string{"event: response.created\n", `"delta":"chat-anth"`, `"call_id":"toolu_1"`, "event: response.completed\n", `"output_tokens":3`} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream is missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "message_start") || strings.Contains(body, "chat.completion.chunk") {
		t.Fatalf("upstream framing leaked into a Responses stream:\n%s", body)
	}
}

// A request the translator cannot express is refused with a 400 that names the
// feature, and the upstream is not called.
func TestResponsesUntranslatableRefused(t *testing.T) {
	h := newResponsesHarness(t)
	h.anth.serveChat.Store(true)
	status, _, body := h.post(`{"model":"anth/m","input":[{"role":"user","content":[{"type":"input_file","file_id":"file_1"}]}]}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "openai-responses request to anthropic") || !strings.Contains(body, "input_file") {
		t.Fatalf("expected a 400 naming the untranslatable part, got %d: %s", status, body)
	}
	if n := h.anth.hits.Load(); n != 0 {
		t.Fatalf("upstream was called for an untranslatable request (%d hits)", n)
	}
}

// An upstream error on a translated request comes back in the OpenAI error envelope.
func TestResponsesTranslatedUpstreamError(t *testing.T) {
	h := newResponsesHarness(t)
	// The Anthropic mock answers 404 for /v1/messages unless told to serve chat.
	status, _, body := h.post(`{"model":"anth/m","input":"hi"}`)
	if status != http.StatusNotFound {
		t.Fatalf("expected the upstream 404 to be relayed, got %d: %s", status, body)
	}
	var env struct {
		Error *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil || env.Error == nil || env.Error.Message == "" {
		t.Fatalf("error is not in the OpenAI envelope: %s", body)
	}
}
