package dialect

import (
	"encoding/json"
	"net/http"
	"strings"
)

// TranslateError converts an upstream error response body from upstreamDialect into the
// error JSON envelope expected by clientDialect. It always returns valid JSON; if the
// upstream body is not structured JSON (e.g. a gateway plain-text or HTML error), the
// trimmed body text is wrapped cleanly without failing.
func TranslateError(upstreamDialect, clientDialect string, statusCode int, body []byte) []byte {
	msg, errType := extractErrorMessageAndType(upstreamDialect, body)
	if msg == "" {
		msg = http.StatusText(statusCode)
		if msg == "" {
			msg = "upstream error"
		}
	}

	switch clientDialect {
	case TypeSafe:
		// The TypeSafe API reports an error as {"detail": "..."}.
		b, _ := json.Marshal(map[string]any{"detail": msg})
		return b
	case Anthropic:
		out := map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    mapToAnthropicErrorType(statusCode, errType),
				"message": msg,
			},
		}
		b, _ := json.Marshal(out)
		return b
	default: // OpenAI
		out := map[string]any{
			"error": map[string]any{
				"message": msg,
				"type":    mapToOpenAIErrorType(statusCode, errType),
				"param":   nil,
				"code":    nil,
			},
		}
		b, _ := json.Marshal(out)
		return b
	}
}

func extractErrorMessageAndType(upstreamDialect string, body []byte) (msg, errType string) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return "", ""
	}
	var env struct {
		Error *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    any    `json:"code"`
		} `json:"error"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(body, &env) == nil {
		if env.Error != nil {
			msg = strings.TrimSpace(env.Error.Message)
			errType = strings.TrimSpace(env.Error.Type)
		}
		if msg == "" {
			msg = strings.TrimSpace(env.Message)
		}
		if msg == "" {
			msg = strings.TrimSpace(env.Detail)
		}
		if msg != "" {
			return msg, errType
		}
	}
	// Non-JSON upstream error body (truncate to avoid huge HTML pages).
	if len(trimmed) > 512 {
		trimmed = trimmed[:512] + "..."
	}
	return trimmed, ""
}

func mapToAnthropicErrorType(status int, upstreamType string) string {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case 529, http.StatusServiceUnavailable:
		return "overloaded_error"
	default:
		if status >= 500 {
			return "api_error"
		}
		if upstreamType != "" {
			return upstreamType
		}
		return "api_error"
	}
}

func mapToOpenAIErrorType(status int, upstreamType string) string {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case 529, http.StatusServiceUnavailable:
		return "server_error"
	default:
		if status >= 500 {
			return "server_error"
		}
		if upstreamType != "" {
			return upstreamType
		}
		return "api_error"
	}
}
