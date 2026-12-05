package dialect

import (
	"errors"
	"fmt"
)

// ErrUntranslatable marks a request that cannot be expressed faithfully in the target
// dialect (unsupported content, a tool_choice naming a dropped tool, ...). The proxy
// treats it as a per-candidate failure and moves on to the next candidate, so a later
// target that speaks the client's dialect natively can still serve the request.
var ErrUntranslatable = errors.New("request cannot be translated")

// ErrMalformedResponse marks an upstream 2xx body that is not a completion in the
// upstream dialect (an error envelope, no choices, wrong object type). Callers must not
// treat it as a successful empty completion.
var ErrMalformedResponse = errors.New("upstream returned a malformed response")

// ErrStreamTruncated is returned by StreamTranslator.Finish when the upstream stream
// ended without the dialect's terminal event ([DONE] or a finish_reason for OpenAI;
// message_delta with a stop_reason or message_stop for Anthropic).
var ErrStreamTruncated = errors.New("upstream stream ended before a terminal event")

// UpstreamError is an error the upstream reported in-band inside an SSE stream (an
// Anthropic `error` event or an OpenAI-style `{"error":{...}}` chunk).
type UpstreamError struct {
	Type    string
	Message string
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("upstream stream error (%s): %s", e.Type, e.Message)
}

// untranslatable builds an ErrUntranslatable. Its text reaches the client, so callers
// name only the unsupported feature (a block or part type via featureName), never
// request content such as text, tool names or data.
func untranslatable(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUntranslatable, fmt.Sprintf(format, args...))
}

// featureName quotes a client-supplied type name for an error message, bounded so an
// arbitrary string in a type field is not echoed back at length.
func featureName(s string) string {
	const max = 40
	if len(s) > max {
		s = s[:max] + "..."
	}
	return fmt.Sprintf("%q", s)
}

const (
	OpenAI    = "openai"
	Anthropic = "anthropic"
)

// Responses names the OpenAI Responses API request and response shape in messages and
// records. It is not a provider dialect: providers that serve it speak OpenAI.
const Responses = "openai-responses"

// CanTranslate reports whether marv can translate inference requests and responses
// between fromDialect and toDialect. Same-dialect pairs return true (though callers
// should always prefer lossless passthrough when the upstream speaks the client dialect).
func CanTranslate(fromDialect, toDialect string) bool {
	if fromDialect == toDialect && isSupported(fromDialect) {
		return true
	}
	return (fromDialect == OpenAI && toDialect == Anthropic) ||
		(fromDialect == Anthropic && toDialect == OpenAI) ||
		// One way only: a chat model can answer TypeSafe questions, not the reverse.
		(fromDialect == TypeSafe && (toDialect == OpenAI || toDialect == Anthropic))
}

func isSupported(d string) bool {
	return d == OpenAI || d == Anthropic
}

// EndpointPath returns the canonical upstream inference path for the given dialect.
func EndpointPath(d string) string {
	switch d {
	case Anthropic:
		return "/v1/messages"
	case OpenAI:
		return "/v1/chat/completions"
	default:
		return ""
	}
}

// RequestOptions carries per-target upstream facts a request translation may
// need beyond the model name, plus optional observation hooks. A nil
// *RequestOptions is valid everywhere and means "no declaration, no hooks".
type RequestOptions struct {
	// ThinkingLevels is the thinking-level set the upstream model accepts,
	// named as the upstream accepts them on the wire it speaks. Empty means
	// unknown: translation falls back to its per-direction default sets.
	ThinkingLevels []string
	// OnThinkingAdjustment, when non-nil, is called with (requested, effective)
	// whenever translation maps a requested thinking level to a different
	// supported level (e.g. xhigh -> high on a model that does not accept it).
	OnThinkingAdjustment func(requested, effective string)
	// ThinkingForm, SamplingParams and OutputLimitField are the target model's
	// declared request forms (config.Capabilities fields of the same names).
	// Each overrides the rule otherwise derived from the upstream model name;
	// the zero value keeps that rule.
	//
	// ThinkingForm is "adaptive", "manual" or "none" for an Anthropic upstream.
	ThinkingForm string
	// SamplingParams says whether the upstream accepts non-default temperature
	// and top_p. False drops both in either direction; true keeps them; nil
	// leaves an Anthropic upstream to the model-name rule and passes them
	// through to an OpenAI upstream.
	SamplingParams *bool
	// OutputLimitField is "max_tokens" or "max_completion_tokens" for an
	// OpenAI upstream.
	OutputLimitField string
	// StructuredOutputs says whether the upstream model enforces a JSON schema on
	// its answer. Only a translated TypeSafe request reads it: true sends the
	// schema; false and nil (unknown) leave it out and rely on the prompt.
	StructuredOutputs *bool
}

// Declared request forms, spelled as config.Capabilities spells them.
const (
	thinkingFormAdaptive = "adaptive"
	thinkingFormManual   = "manual"
	thinkingFormNone     = "none"

	outputLimitMaxTokens           = "max_tokens"
	outputLimitMaxCompletionTokens = "max_completion_tokens"
)

// thinkingFormFor resolves the thinking form for an Anthropic upstream model:
// the declared form when there is one, otherwise the model-name rule.
func (o *RequestOptions) thinkingFormFor(model string) string {
	switch o.ThinkingForm {
	case thinkingFormAdaptive, thinkingFormManual, thinkingFormNone:
		return o.ThinkingForm
	}
	if usesAdaptiveThinking(model) {
		return thinkingFormAdaptive
	}
	return thinkingFormManual
}

// dropsSamplingParams reports whether temperature and top_p must be left out
// of a request to an Anthropic upstream model.
func (o *RequestOptions) dropsSamplingParams(model string) bool {
	if o.SamplingParams != nil {
		return !*o.SamplingParams
	}
	return rejectsSamplingParams(model)
}

// takesMaxCompletionTokens reports whether an OpenAI upstream model takes
// max_completion_tokens instead of max_tokens.
func (o *RequestOptions) takesMaxCompletionTokens(model string) bool {
	switch o.OutputLimitField {
	case outputLimitMaxCompletionTokens:
		return true
	case outputLimitMaxTokens:
		return false
	}
	return usesMaxCompletionTokens(model)
}

func (o *RequestOptions) orEmpty() *RequestOptions {
	if o == nil {
		return &RequestOptions{}
	}
	return o
}

// TranslateRequest translates an inference request JSON body from fromDialect into
// toDialect, setting the upstream model name. opts supplies the target model's
// declared thinking levels and request forms (see RequestOptions); nil uses defaults.
func TranslateRequest(fromDialect, toDialect string, body []byte, upstreamModel string, opts *RequestOptions) ([]byte, error) {
	switch {
	case fromDialect == OpenAI && toDialect == Anthropic:
		return openAIToAnthropicRequest(body, upstreamModel, opts.orEmpty())
	case fromDialect == Anthropic && toDialect == OpenAI:
		return anthropicToOpenAIRequest(body, upstreamModel, opts.orEmpty())
	case fromDialect == TypeSafe && toDialect == OpenAI:
		return typeSafeToOpenAIRequest(body, upstreamModel, opts.orEmpty())
	case fromDialect == TypeSafe && toDialect == Anthropic:
		chat, err := typeSafeToOpenAIRequest(body, upstreamModel, opts.orEmpty())
		if err != nil {
			return nil, err
		}
		return openAIToAnthropicRequest(chat, upstreamModel, opts.orEmpty())
	default:
		return nil, fmt.Errorf("unsupported request translation %q -> %q", fromDialect, toDialect)
	}
}

// TranslateResponse translates a successful non-streaming inference response body
// from upstreamDialect into clientDialect. If responseModel is non-empty, it overrides
// the response's `model` field (e.g. for response_model_mode: requested).
func TranslateResponse(upstreamDialect, clientDialect string, body []byte, responseModel string) ([]byte, error) {
	switch {
	case upstreamDialect == Anthropic && clientDialect == OpenAI:
		return anthropicToOpenAIResponse(body, responseModel)
	case upstreamDialect == OpenAI && clientDialect == Anthropic:
		return openAIToAnthropicResponse(body, responseModel)
	default:
		return nil, fmt.Errorf("unsupported response translation %q -> %q", upstreamDialect, clientDialect)
	}
}

// StreamTranslator incrementally translates upstream SSE events into downstream SSE frames.
type StreamTranslator interface {
	// Feed consumes one complete upstream SSE event (eventName may be empty for OpenAI).
	// It returns zero or more complete SSE frames (each ending with "\n\n") ready to flush
	// downstream, and reports whether the event carried generated content (text, thinking,
	// or tool-call delta) for content-bearing TTFT measurement.
	//
	// When the upstream reports an error in-band, Feed returns a *UpstreamError together
	// with the client-dialect error frames: before the response is committed the caller
	// should discard the frames and fall back; after, it should write them and record a
	// failure.
	Feed(eventName string, data []byte) (frames [][]byte, hasContent bool, err error)

	// Finish flushes any open blocks and terminal framing when the upstream stream ends.
	// If no terminal event was seen it returns a client-dialect error frame together with
	// ErrStreamTruncated instead of fabricating a clean completion. Calling Finish
	// multiple times or after a terminal event is a no-op.
	Finish() (frames [][]byte, err error)

	// Usage returns the token usage the upstream has reported so far, as total input
	// tokens (cache reads and writes included) and output tokens, from the state the
	// translator already keeps for its own usage frames. ok is false while the upstream
	// has reported none.
	Usage() (inputTokens, outputTokens int, ok bool)
}

// KeepaliveFrame returns a frame that keeps a clientDialect SSE stream (and any
// intermediary) alive without carrying content.
func KeepaliveFrame(clientDialect string) []byte {
	if clientDialect == Anthropic {
		return []byte("event: ping\ndata: {\"type\":\"ping\"}\n\n")
	}
	return []byte(": keepalive\n\n")
}

// NewStreamTranslator constructs a stateful SSE translator from upstreamDialect to clientDialect.
// includeUsage mirrors an OpenAI client's stream_options.include_usage: when true, usage
// is sent in a separate chunk with empty choices after the finish chunk.
func NewStreamTranslator(upstreamDialect, clientDialect, responseModel string, includeUsage bool) (StreamTranslator, error) {
	switch {
	case upstreamDialect == OpenAI && clientDialect == Anthropic:
		return newOpenAIToAnthropicStream(responseModel), nil
	case upstreamDialect == Anthropic && clientDialect == OpenAI:
		return newAnthropicToOpenAIStream(responseModel, includeUsage), nil
	default:
		return nil, fmt.Errorf("unsupported stream translation %q -> %q", upstreamDialect, clientDialect)
	}
}
