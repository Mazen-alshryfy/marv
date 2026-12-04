package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/tokenest"
)

// responsesPath is the OpenAI Responses API endpoint. It is a different API from Chat
// Completions, not another spelling of it: it is stateful, many OpenAI-compatible servers do
// not implement it, and marv cannot translate it to any other wire format.
const responsesPath = "/v1/responses"

// errUpstreamResponseFailed marks a Responses API generation that the upstream reported as
// failed (`response.failed` or an `error` event, or a body with `status: "failed"`) even
// though the HTTP status was 2xx.
var errUpstreamResponseFailed = errors.New("upstream reported the response as failed")

// checkResponsesEgress fails closed unless a /v1/responses request is about to be sent,
// unchanged in kind, to a provider that natively speaks OpenAI at its own /v1/responses
// route. No translation exists for this API: a request rewritten for another endpoint (such
// as /v1/messages or /v1/chat/completions) would lose its `input` and reach the upstream
// with an empty conversation, so it must never leave marv.
func checkResponsesEgress(endpointPath string, p *config.ProviderConfig, upstreamURL string) error {
	if endpointPath != responsesPath {
		return nil
	}
	if p == nil || !p.Speaks("openai") {
		return fmt.Errorf("%w: %s requires a provider that natively serves the OpenAI Responses API", router.ErrDialectMismatch, responsesPath)
	}
	u, err := url.Parse(upstreamURL)
	if err != nil || !strings.HasSuffix(u.Path, responsesPath) {
		return fmt.Errorf("%w: %s request may only be sent to an upstream %s route", router.ErrDialectMismatch, responsesPath, responsesPath)
	}
	return nil
}

// responsesRequestError returns a client-facing reason to reject a /v1/responses request
// before routing, or "" when it may proceed.
func responsesRequestError(ins tokenest.Inspection) string {
	if ins.Responses.Background {
		return "background: true is not supported: marv does not serve GET /v1/responses/{id} or cancel, so a background response could never be retrieved through it"
	}
	return ""
}

// responsesRouteError returns a client-facing reason to reject a routed /v1/responses
// request, with the HTTP status to use, or "" when it may proceed.
func responsesRouteError(ins tokenest.Inspection, dec *router.Decision) (int, string) {
	if ins.Responses.Stateful && dec != nil && len(dec.VirtualPath) > 0 {
		return http.StatusBadRequest, "requests that use previous_response_id, conversation or item_reference must name a concrete model: that state is held by the one upstream that created it, and a virtual model may send the request elsewhere"
	}
	if dec != nil && dec.LocalOnly && len(ins.Responses.NetworkTools) > 0 {
		return http.StatusForbidden, fmt.Sprintf("local-only requests may not use hosted tools that make the upstream contact the network (%s)", strings.Join(ins.Responses.NetworkTools, ", "))
	}
	return 0, ""
}

// responsesEndpointMissing reports whether an upstream answer to /v1/responses means the
// server does not implement the route (many OpenAI-compatible servers serve only Chat
// Completions), so another candidate may still serve the request.
func responsesEndpointMissing(endpointPath string, status int) bool {
	return endpointPath == responsesPath && (status == http.StatusNotFound || status == http.StatusMethodNotAllowed)
}

// noteResponsesUnsupported warns once per provider that it answered 404/405 for
// /v1/responses. This is about the endpoint, not the dialect: the provider may serve
// OpenAI Chat Completions perfectly well.
func (s *Server) noteResponsesUnsupported(providerID, upstreamURL string, status int) {
	if _, seen := s.dialectWarned.LoadOrStore(providerID+"\x00"+responsesPath, struct{}{}); seen {
		return
	}
	slog.Warn("responses_endpoint_unsupported",
		"provider", providerID,
		"url", upstreamURL,
		"status", status,
		"hint", "the provider does not serve the OpenAI Responses API at this URL (many OpenAI-compatible servers implement only /v1/chat/completions); marv tries the next candidate, if any (an unknown model can also cause this)",
	)
}

// responsesSSEEventType returns the `type` of a Responses API SSE data payload, or "" when
// the line is not a JSON object with a string `type`.
func responsesSSEEventType(trimmedLine []byte) string {
	payload := bytes.TrimSpace(bytes.TrimPrefix(trimmedLine, []byte("data:")))
	if len(payload) == 0 || payload[0] != '{' || !bytes.Contains(payload, []byte(`"type"`)) {
		return ""
	}
	start, end, err := findObjectKeyStringValueSpan(payload, "type")
	if err != nil {
		return ""
	}
	var typ string
	if json.Unmarshal(payload[start:end], &typ) != nil {
		return ""
	}
	return typ
}

// isResponsesFramingEvent reports whether a Responses API event is lifecycle framing that
// OpenAI emits before any generation has started. A stream that has sent only these has not
// shown that the model is producing anything, so it must not be committed downstream.
func isResponsesFramingEvent(typ string) bool {
	switch typ {
	case "response.created", "response.in_progress", "response.queued":
		return true
	}
	return false
}

// isResponsesFailureEvent reports whether a Responses API event says generation failed.
// A bare `error` event counts only once the stream is known to be a Responses stream.
func isResponsesFailureEvent(typ string, responsesStream bool) bool {
	return typ == "response.failed" || (responsesStream && typ == "error")
}

// isFailedResponseBody reports whether a non-streaming Responses API body reports
// `status: "failed"`.
func isFailedResponseBody(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	start, end, err := findObjectKeyStringValueSpan(trimmed, "status")
	if err != nil {
		return false
	}
	var status string
	return json.Unmarshal(trimmed[start:end], &status) == nil && status == "failed"
}

// statefulTTFTAssumedTokensCap bounds the history size assumed for a stateful request when
// scaling its first-token deadline. The history is held upstream and never seen here, so the
// visible estimate understates it; but assuming the target's whole input window (1M tokens on
// some models, i.e. base + ~500s at the default 500ms per 1k) would switch slow-first-token
// fallback off for every such request. 128k tokens is a large agentic history and adds 64s
// at the default rate: enough headroom for a long prefill, while a stalled model still falls
// back within about a minute of the base budget.
const statefulTTFTAssumedTokensCap = 128_000

// statefulTTFTTokens returns the token count to scale the first-token deadline by. For a
// stateful request the history lives upstream and its size is unknown, so the estimate is
// a lower bound only: assume up to the target's input window when the catalog knows it,
// capped at statefulTTFTAssumedTokensCap. The visible estimate always wins when larger, so a
// stateful request never gets less than a stateless one of the same size. Stateless requests
// and the breaker's TTFT threshold use the estimate unchanged.
func (s *Server) statefulTTFTTokens(ins tokenest.Inspection, canonicalID string) int {
	est := ins.Capabilities.EstimatedInputTokens
	if !ins.Responses.Stateful || s.catalog == nil {
		return est
	}
	entry, ok := s.catalog.Get(canonicalID)
	if !ok || entry.Capabilities == nil {
		return est
	}
	window := 0
	if c := entry.Capabilities; c.MaxInputTokens != nil {
		window = *c.MaxInputTokens
	} else if c.ContextWindow != nil {
		window = *c.ContextWindow
	}
	if window > statefulTTFTAssumedTokensCap {
		window = statefulTTFTAssumedTokensCap
	}
	if window > est {
		return window
	}
	return est
}
