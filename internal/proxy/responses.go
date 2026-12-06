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
	"time"

	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/store"
	"github.com/mwpastore/marv/internal/telemetry"
	"github.com/mwpastore/marv/internal/tokenest"
)

// responsesPath is the OpenAI Responses API endpoint. It is a different API from Chat
// Completions, not another spelling of it: it is stateful and many OpenAI-compatible
// servers do not implement it. A request that uses none of its server-held state or
// built-in tools can be translated (see dialect.TranslateResponsesRequest); any other is
// passed through unchanged, to a server that implements the endpoint.
const responsesPath = "/v1/responses"

// errUpstreamResponseFailed marks a Responses API generation that the upstream reported as
// failed (`response.failed` or an `error` event, or a body with `status: "failed"`) even
// though the HTTP status was 2xx.
var errUpstreamResponseFailed = errors.New("upstream reported the response as failed")

// checkResponsesEgress is the last guard before a /v1/responses request leaves marv. It
// fails closed both ways: a request sent unchanged must be going to a provider that
// natively speaks OpenAI at its own /v1/responses route (anywhere else it would lose its
// `input` and arrive as an empty conversation), and a request translated into another
// shape must not be going to a /v1/responses route.
func checkResponsesEgress(endpointPath string, translated bool, p *config.ProviderConfig, upstreamURL string) error {
	if endpointPath != responsesPath {
		return nil
	}
	u, err := url.Parse(upstreamURL)
	toResponses := err == nil && strings.HasSuffix(u.Path, responsesPath)
	if translated {
		if err != nil || toResponses {
			return fmt.Errorf("%w: a translated %s request may not be sent to an upstream %s route", router.ErrDialectMismatch, responsesPath, responsesPath)
		}
		return nil
	}
	if p == nil || !p.Speaks("openai") {
		return fmt.Errorf("%w: %s requires a provider that natively serves the OpenAI Responses API", router.ErrDialectMismatch, responsesPath)
	}
	if !toResponses {
		return fmt.Errorf("%w: %s request may only be sent to an upstream %s route", router.ErrDialectMismatch, responsesPath, responsesPath)
	}
	return nil
}

// responsesTranslatable reports whether a /v1/responses request can be served by an
// upstream without the Responses API. State held by the server that created it, an
// explicit request to store the response, and every tool type but "function" (built-in
// tools and custom tools alike) cannot be translated.
func responsesTranslatable(ins tokenest.Inspection) bool {
	r := ins.Responses
	return !r.Stateful && !r.Background && !r.StoreRequested && !r.CustomTools && len(r.HostedTools) == 0
}

// responsesAPIDeclared returns the model's declared capabilities.responses_api, or nil
// when nothing is declared.
func (s *Server) responsesAPIDeclared(canonicalID string) *bool {
	if s.catalog == nil {
		return nil
	}
	if e, ok := s.catalog.Get(canonicalID); ok && e != nil && e.Capabilities != nil {
		return e.Capabilities.ResponsesAPI
	}
	return nil
}

// responsesMissingTTL is how long marv remembers that a model's server answered 404/405
// for /v1/responses and then served the same request as Chat Completions. Until it
// lapses, translatable requests skip the failed attempt; after it, the route is asked
// for again, so a server upgraded to serve it is noticed without a restart.
const responsesMissingTTL = 10 * time.Minute

// responsesKnownMissing reports whether canonicalID's server is remembered not to serve
// /v1/responses (see responsesMissingTTL).
func (s *Server) responsesKnownMissing(canonicalID string) bool {
	v, ok := s.responsesMissing.Load(canonicalID)
	if !ok {
		return false
	}
	if time.Now().After(v.(time.Time)) {
		s.responsesMissing.Delete(canonicalID)
		return false
	}
	return true
}

// noteResponsesMissing remembers that canonicalID's server does not serve /v1/responses.
// It is called only on proof: a 404/405 from that route followed by a successful answer
// to the same request as Chat Completions, which rules out an unknown model.
func (s *Server) noteResponsesMissing(canonicalID string) {
	s.responsesMissing.Store(canonicalID, time.Now().Add(responsesMissingTTL))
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
		return http.StatusBadRequest, "requests that use previous_response_id, conversation or item_reference must name a concrete model unless marv knows which upstream holds that state and the requested virtual model routes to it: the state is held by the one upstream that created it, and a virtual model may send the request elsewhere. marv knows only responses and conversations it relayed for this virtual key since it started, and nothing named only by an item_reference"
	}
	if dec != nil && dec.LocalOnly && len(ins.Responses.NetworkTools) > 0 {
		return http.StatusForbidden, fmt.Sprintf("local-only requests may not use hosted tools that make the upstream contact the network (%s)", strings.Join(ins.Responses.NetworkTools, ", "))
	}
	return 0, ""
}

// statePinLabel names how upstream-held state steered a request, for the decision record.
func statePinLabel(target, key bool) string {
	switch {
	case target && key:
		return telemetry.StatePinTargetKey
	case target:
		return telemetry.StatePinTarget
	case key:
		return telemetry.StatePinKey
	}
	return ""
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
		"hint", "the provider does not serve the OpenAI Responses API at this URL (many OpenAI-compatible servers implement only /v1/chat/completions); marv retries a request that needs nothing only the Responses API has as Chat Completions and, when that works, skips the route for that model for 10 minutes; otherwise it tries the next candidate. Declare responses_api: false in the provider's default_capabilities to settle it (an unknown model can also cause this)",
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
// stateful request the history lives upstream. When marv relayed the response or
// conversation it continues and the upstream reported its size (pin.Tokens), the history
// is that size, added to what is visible. Otherwise its size is unknown and the estimate is
// a lower bound only: assume up to the target's input window when the catalog knows it,
// capped at statefulTTFTAssumedTokensCap. The visible estimate always wins when larger, so a
// stateful request never gets less than a stateless one of the same size. Stateless requests
// and the breaker's TTFT threshold use the estimate unchanged.
func (s *Server) statefulTTFTTokens(ins tokenest.Inspection, canonicalID string, pin *store.ResponseState) int {
	est := ins.Capabilities.EstimatedInputTokens
	if !ins.Responses.Stateful || s.catalog == nil {
		return est
	}
	if pin != nil && pin.Tokens > 0 {
		return est + pin.Tokens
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
