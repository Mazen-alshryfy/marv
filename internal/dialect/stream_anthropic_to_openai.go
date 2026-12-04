package dialect

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

type anthropicToOpenAIStream struct {
	responseModel string

	msgID   string
	model   string
	created int64

	includeUsage bool

	sentRole    bool
	sentFinish  bool
	doneSent    bool
	sawTerminal bool // message_delta with a stop_reason, or message_stop

	toolIdxByBlock map[int]int
	nextToolIdx    int
	hasToolCalls   bool

	inputTokens  int
	cachedTokens int
	outputTokens int
	hasUsage     bool
}

func newAnthropicToOpenAIStream(responseModel string, includeUsage bool) *anthropicToOpenAIStream {
	return &anthropicToOpenAIStream{
		responseModel:  responseModel,
		includeUsage:   includeUsage,
		created:        time.Now().Unix(),
		toolIdxByBlock: make(map[int]int),
	}
}

func (s *anthropicToOpenAIStream) Feed(eventName string, data []byte) ([][]byte, bool, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, false, nil
	}

	var ev struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message *struct {
			ID    string         `json:"id"`
			Model string         `json:"model"`
			Usage anthropicUsage `json:"usage"`
		} `json:"message"`
		ContentBlock *struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
			ID       string `json:"id"`
			Name     string `json:"name"`
		} `json:"content_block"`
		Delta *struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage *anthropicUsage `json:"usage"`
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &ev); err != nil {
		return nil, false, fmt.Errorf("decode anthropic SSE event: %w", err)
	}

	evType := ev.Type
	if evType == "" {
		evType = eventName
	}

	switch evType {
	case "content_block_stop":
		return nil, false, nil

	case "ping":
		// Forward upstream pings as comment keepalives once the stream is under way, so
		// the client and any intermediary see activity during long silent stretches.
		if s.sentRole && !s.doneSent {
			return [][]byte{KeepaliveFrame(OpenAI)}, false, nil
		}
		return nil, false, nil

	case "message_start":
		if ev.Message != nil {
			if ev.Message.ID != "" {
				s.msgID = ev.Message.ID
			}
			if ev.Message.Model != "" {
				s.model = ev.Message.Model
			}
			s.inputTokens = ev.Message.Usage.InputTokens +
				ev.Message.Usage.CacheCreationInputTokens +
				ev.Message.Usage.CacheReadInputTokens
			s.cachedTokens = ev.Message.Usage.CacheReadInputTokens
			s.outputTokens = ev.Message.Usage.OutputTokens
			s.hasUsage = true
		}
		if !s.sentRole {
			s.sentRole = true
			return [][]byte{s.formatChunk(map[string]any{"role": "assistant"}, nil, nil)}, false, nil
		}
		return nil, false, nil

	case "content_block_start":
		var frames [][]byte
		hasContent := false
		if !s.sentRole {
			s.sentRole = true
			frames = append(frames, s.formatChunk(map[string]any{"role": "assistant"}, nil, nil))
		}
		if ev.ContentBlock == nil {
			return frames, false, nil
		}
		switch ev.ContentBlock.Type {
		case "tool_use":
			oaiIdx := s.nextToolIdx
			s.nextToolIdx++
			s.toolIdxByBlock[ev.Index] = oaiIdx
			s.hasToolCalls = true
			hasContent = true
			frames = append(frames, s.formatChunk(map[string]any{
				"tool_calls": []map[string]any{{
					"index": oaiIdx,
					"id":    ev.ContentBlock.ID,
					"type":  "function",
					"function": map[string]any{
						"name":      ev.ContentBlock.Name,
						"arguments": "",
					},
				}},
			}, nil, nil))
		case "text":
			if ev.ContentBlock.Text != "" {
				hasContent = true
				frames = append(frames, s.formatChunk(map[string]any{
					"content": ev.ContentBlock.Text,
				}, nil, nil))
			}
		case "thinking":
			if ev.ContentBlock.Thinking != "" {
				hasContent = true
				frames = append(frames, s.formatChunk(map[string]any{
					"reasoning_content": ev.ContentBlock.Thinking,
				}, nil, nil))
			}
		}
		return frames, hasContent, nil

	case "content_block_delta":
		if ev.Delta == nil {
			return nil, false, nil
		}
		var frames [][]byte
		if !s.sentRole {
			s.sentRole = true
			frames = append(frames, s.formatChunk(map[string]any{"role": "assistant"}, nil, nil))
		}
		switch ev.Delta.Type {
		case "text_delta":
			if ev.Delta.Text == "" {
				return frames, false, nil
			}
			frames = append(frames, s.formatChunk(map[string]any{
				"content": ev.Delta.Text,
			}, nil, nil))
			return frames, true, nil

		case "thinking_delta":
			if ev.Delta.Thinking == "" {
				return frames, false, nil
			}
			frames = append(frames, s.formatChunk(map[string]any{
				"reasoning_content": ev.Delta.Thinking,
			}, nil, nil))
			return frames, true, nil

		case "input_json_delta":
			if ev.Delta.PartialJSON == "" {
				return frames, false, nil
			}
			oaiIdx, ok := s.toolIdxByBlock[ev.Index]
			if !ok {
				oaiIdx = s.nextToolIdx
				s.nextToolIdx++
				s.toolIdxByBlock[ev.Index] = oaiIdx
			}
			frames = append(frames, s.formatChunk(map[string]any{
				"tool_calls": []map[string]any{{
					"index": oaiIdx,
					"function": map[string]any{
						"arguments": ev.Delta.PartialJSON,
					},
				}},
			}, nil, nil))
			return frames, true, nil

		case "signature_delta":
			return frames, false, nil
		}
		return frames, false, nil

	case "message_delta":
		if ev.Usage != nil {
			s.outputTokens = ev.Usage.OutputTokens
			if ev.Usage.InputTokens > 0 {
				s.inputTokens = ev.Usage.InputTokens + ev.Usage.CacheCreationInputTokens + ev.Usage.CacheReadInputTokens
				s.cachedTokens = ev.Usage.CacheReadInputTokens
			}
			s.hasUsage = true
		}
		stopReason := ""
		if ev.Delta != nil {
			stopReason = ev.Delta.StopReason
		}
		if stopReason == "" {
			// A usage-only message_delta: the terminal one carries the stop_reason.
			return nil, false, nil
		}
		s.sawTerminal = true
		finishReason := mapAnthropicStopReasonToOpenAI(stopReason, s.hasToolCalls)
		var frames [][]byte
		if !s.sentRole {
			s.sentRole = true
			frames = append(frames, s.formatChunk(map[string]any{"role": "assistant"}, nil, nil))
		}
		frames = append(frames, s.formatChunk(map[string]any{}, &finishReason, nil))
		s.sentFinish = true
		return frames, false, nil

	case "message_stop":
		s.sawTerminal = true
		frames, err := s.Finish()
		return frames, false, err

	case "error":
		msg := "upstream stream error"
		errType := "api_error"
		if ev.Error != nil {
			if ev.Error.Message != "" {
				msg = ev.Error.Message
			}
			if ev.Error.Type != "" {
				errType = ev.Error.Type
			}
		}
		s.doneSent = true
		return openAIErrorFrames(errType, msg), false, &UpstreamError{Type: errType, Message: msg}

	default:
		return nil, false, nil
	}
}

// Usage implements StreamTranslator. inputTokens already sums Anthropic's input_tokens and
// its cache creation and cache read counts.
func (s *anthropicToOpenAIStream) Usage() (int, int, bool) {
	return s.inputTokens, s.outputTokens, s.hasUsage
}

func (s *anthropicToOpenAIStream) Finish() ([][]byte, error) {
	if s.doneSent || !s.sentRole {
		return nil, nil
	}
	s.doneSent = true
	if !s.sawTerminal {
		// The upstream stopped without message_delta/message_stop: report it rather than
		// fabricating finish_reason "stop" around a truncated reply.
		return openAIErrorFrames("api_error", "upstream stream ended before completion"), ErrStreamTruncated
	}
	var frames [][]byte
	if !s.sentFinish {
		fr := mapAnthropicStopReasonToOpenAI("", s.hasToolCalls)
		frames = append(frames, s.formatChunk(map[string]any{}, &fr, nil))
		s.sentFinish = true
	}
	// OpenAI contract: usage travels in its own chunk with empty choices after the finish
	// chunk, and only when the client asked for it with stream_options.include_usage.
	if u := s.buildUsage(); u != nil && s.includeUsage {
		frames = append(frames, s.formatUsageChunk(u))
	}
	frames = append(frames, []byte("data: [DONE]\n\n"))
	return frames, nil
}

func openAIErrorFrames(errType, msg string) [][]byte {
	errFrame := formatOpenAISSE(map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
		},
	})
	return [][]byte{errFrame, []byte("data: [DONE]\n\n")}
}

func (s *anthropicToOpenAIStream) formatUsageChunk(u *openAIUsage) []byte {
	id := s.msgID
	if id == "" {
		id = "chatcmpl-marv"
	}
	model := s.responseModel
	if model == "" {
		model = s.model
	}
	return formatOpenAISSE(map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": s.created,
		"model":   model,
		"choices": []any{},
		"usage":   u,
	})
}

func (s *anthropicToOpenAIStream) buildUsage() *openAIUsage {
	if !s.hasUsage {
		return nil
	}
	u := &openAIUsage{
		PromptTokens:     s.inputTokens,
		CompletionTokens: s.outputTokens,
		TotalTokens:      s.inputTokens + s.outputTokens,
	}
	if s.cachedTokens > 0 {
		u.PromptTokensDetails = &openAIPromptTokensDetails{
			CachedTokens: s.cachedTokens,
		}
	}
	return u
}

func (s *anthropicToOpenAIStream) formatChunk(delta map[string]any, finishReason *string, usage *openAIUsage) []byte {
	id := s.msgID
	if id == "" {
		id = "chatcmpl-marv"
	}
	model := s.responseModel
	if model == "" {
		model = s.model
	}
	var fr any
	if finishReason != nil {
		fr = *finishReason
	}
	chunk := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": s.created,
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"delta":         delta,
			"finish_reason": fr,
		}},
	}
	if usage != nil {
		chunk["usage"] = usage
	}
	return formatOpenAISSE(chunk)
}

func formatOpenAISSE(payload any) []byte {
	b, _ := marshalNoEscapeHTML(payload)
	out := make([]byte, 0, len("data: \n\n")+len(b))
	out = append(out, "data: "...)
	out = append(out, b...)
	out = append(out, "\n\n"...)
	return out
}
