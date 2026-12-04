package dialect

import "fmt"

const (
	OpenAI    = "openai"
	Anthropic = "anthropic"
)

// CanTranslate reports whether marv can translate inference requests and responses
// between fromDialect and toDialect. Same-dialect pairs return true (though callers
// should always prefer lossless passthrough when the upstream speaks the client dialect).
func CanTranslate(fromDialect, toDialect string) bool {
	if fromDialect == toDialect && isSupported(fromDialect) {
		return true
	}
	return (fromDialect == OpenAI && toDialect == Anthropic) ||
		(fromDialect == Anthropic && toDialect == OpenAI)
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

// TranslateRequest translates an inference request JSON body from fromDialect into
// toDialect, setting the upstream model name.
func TranslateRequest(fromDialect, toDialect string, body []byte, upstreamModel string) ([]byte, error) {
	switch {
	case fromDialect == OpenAI && toDialect == Anthropic:
		return openAIToAnthropicRequest(body, upstreamModel)
	case fromDialect == Anthropic && toDialect == OpenAI:
		return anthropicToOpenAIRequest(body, upstreamModel)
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
	Feed(eventName string, data []byte) (frames [][]byte, hasContent bool, err error)

	// Finish flushes any open blocks and terminal framing when the upstream stream ends.
	// Calling Finish multiple times or after a terminal event is a no-op.
	Finish() (frames [][]byte, err error)
}

// NewStreamTranslator constructs a stateful SSE translator from upstreamDialect to clientDialect.
func NewStreamTranslator(upstreamDialect, clientDialect, responseModel string) (StreamTranslator, error) {
	switch {
	case upstreamDialect == OpenAI && clientDialect == Anthropic:
		return newOpenAIToAnthropicStream(responseModel), nil
	case upstreamDialect == Anthropic && clientDialect == OpenAI:
		return newAnthropicToOpenAIStream(responseModel), nil
	default:
		return nil, fmt.Errorf("unsupported stream translation %q -> %q", upstreamDialect, clientDialect)
	}
}
