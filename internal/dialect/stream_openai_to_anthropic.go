package dialect

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
)

type openAIToAnthropicStream struct {
	responseModel string

	msgID        string
	model        string
	started      bool
	finished     bool
	nextBlockIdx int

	openNonToolType string // "", "thinking", "text"
	openNonToolIdx  int

	toolBlockByOAIIdx map[int]int
	openToolBlocks    map[int]bool // Anthropic block index -> open
	hasToolCalls      bool

	finishReason string
	usage        *openAIUsage
}

func newOpenAIToAnthropicStream(responseModel string) *openAIToAnthropicStream {
	return &openAIToAnthropicStream{
		responseModel:     responseModel,
		toolBlockByOAIIdx: make(map[int]int),
		openToolBlocks:    make(map[int]bool),
	}
}

type openAIStreamChunk struct {
	ID      string               `json:"id"`
	Model   string               `json:"model"`
	Choices []openAIStreamChoice `json:"choices"`
	Usage   *openAIUsage         `json:"usage,omitempty"`
	Error   *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error,omitempty"`
}

type openAIStreamChoice struct {
	Index        int               `json:"index"`
	Delta        openAIStreamDelta `json:"delta"`
	FinishReason *string           `json:"finish_reason"`
}

type openAIStreamDelta struct {
	Role             string              `json:"role,omitempty"`
	Content          string              `json:"content,omitempty"`
	ReasoningContent string              `json:"reasoning_content,omitempty"`
	Reasoning        string              `json:"reasoning,omitempty"`
	ToolCalls        []openAIToolCall    `json:"tool_calls,omitempty"`
	FunctionCall     *openAIFunctionCall `json:"function_call,omitempty"`
}

func (s *openAIToAnthropicStream) Feed(_ string, data []byte) ([][]byte, bool, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, false, nil
	}
	if bytes.Equal(trimmed, []byte("[DONE]")) {
		frames, err := s.Finish()
		return frames, false, err
	}

	var chunk openAIStreamChunk
	if err := json.Unmarshal(trimmed, &chunk); err != nil {
		return nil, false, fmt.Errorf("decode openai SSE chunk: %w", err)
	}

	if chunk.Error != nil {
		var frames [][]byte
		frames = append(frames, s.closeAllOpenBlocks()...)
		errType := chunk.Error.Type
		if errType == "" {
			errType = "api_error"
		}
		frames = append(frames, formatAnthropicSSE("error", map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    errType,
				"message": chunk.Error.Message,
			},
		}))
		s.finished = true
		return frames, false, nil
	}

	if chunk.ID != "" && s.msgID == "" {
		s.msgID = chunk.ID
	}
	if chunk.Model != "" && s.model == "" {
		s.model = chunk.Model
	}
	if chunk.Usage != nil {
		s.usage = chunk.Usage
	}

	var frames [][]byte
	hasContent := false

	// Emit message_start on the first chunk carrying choices (including role-only opening chunks).
	if len(chunk.Choices) > 0 && !s.started {
		frames = append(frames, s.emitMessageStart())
	}

	if len(chunk.Choices) > 0 {
		ch := chunk.Choices[0]
		d := ch.Delta

		// 1. Reasoning / thinking delta.
		reasoning := d.ReasoningContent
		if reasoning == "" {
			reasoning = d.Reasoning
		}
		if reasoning != "" {
			hasContent = true
			if !s.started {
				frames = append(frames, s.emitMessageStart())
			}
			if s.openNonToolType != "thinking" {
				frames = append(frames, s.closeNonToolBlock()...)
				idx := s.allocBlockIndex()
				s.openNonToolType = "thinking"
				s.openNonToolIdx = idx
				frames = append(frames, formatAnthropicSSE("content_block_start", map[string]any{
					"type":  "content_block_start",
					"index": idx,
					"content_block": map[string]any{
						"type":     "thinking",
						"thinking": "",
					},
				}))
			}
			frames = append(frames, formatAnthropicSSE("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": s.openNonToolIdx,
				"delta": map[string]any{
					"type":     "thinking_delta",
					"thinking": reasoning,
				},
			}))
		}

		// 2. Text delta.
		if d.Content != "" {
			hasContent = true
			if !s.started {
				frames = append(frames, s.emitMessageStart())
			}
			if s.openNonToolType != "text" {
				frames = append(frames, s.closeNonToolBlock()...)
				idx := s.allocBlockIndex()
				s.openNonToolType = "text"
				s.openNonToolIdx = idx
				frames = append(frames, formatAnthropicSSE("content_block_start", map[string]any{
					"type":  "content_block_start",
					"index": idx,
					"content_block": map[string]any{
						"type": "text",
						"text": "",
					},
				}))
			}
			frames = append(frames, formatAnthropicSSE("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": s.openNonToolIdx,
				"delta": map[string]any{
					"type": "text_delta",
					"text": d.Content,
				},
			}))
		}

		// 3. Tool call deltas (supports both sequential and interleaved parallel tool calls).
		toolCalls := d.ToolCalls
		if len(toolCalls) == 0 && d.FunctionCall != nil {
			idx0 := 0
			toolCalls = []openAIToolCall{{
				Index:    &idx0,
				Function: *d.FunctionCall,
			}}
		}
		for _, tc := range toolCalls {
			hasContent = true
			if !s.started {
				frames = append(frames, s.emitMessageStart())
			}
			// Close any open thinking/text block before emitting tool_use blocks.
			frames = append(frames, s.closeNonToolBlock()...)

			oaiIdx := s.resolveToolCallIndex(tc)
			blockIdx, exists := s.toolBlockByOAIIdx[oaiIdx]
			if !exists {
				blockIdx = s.allocBlockIndex()
				s.toolBlockByOAIIdx[oaiIdx] = blockIdx
				s.openToolBlocks[blockIdx] = true
				s.hasToolCalls = true

				id := tc.ID
				if id == "" {
					id = fmt.Sprintf("toolu_marv_%d", blockIdx)
				}
				frames = append(frames, formatAnthropicSSE("content_block_start", map[string]any{
					"type":  "content_block_start",
					"index": blockIdx,
					"content_block": map[string]any{
						"type":  "tool_use",
						"id":    id,
						"name":  tc.Function.Name,
						"input": map[string]any{},
					},
				}))
			}
			if tc.Function.Arguments != "" {
				frames = append(frames, formatAnthropicSSE("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": blockIdx,
					"delta": map[string]any{
						"type":         "input_json_delta",
						"partial_json": tc.Function.Arguments,
					},
				}))
			}
		}

		if ch.FinishReason != nil && *ch.FinishReason != "" {
			s.finishReason = *ch.FinishReason
		}
	}

	return frames, hasContent, nil
}

func (s *openAIToAnthropicStream) Finish() ([][]byte, error) {
	if s.finished || !s.started {
		return nil, nil
	}
	s.finished = true

	var frames [][]byte
	frames = append(frames, s.closeAllOpenBlocks()...)

	stopReason := mapOpenAIFinishReasonToAnthropic(s.finishReason, s.hasToolCalls)
	usageMap := map[string]any{
		"output_tokens": 0,
	}
	if s.usage != nil {
		usageMap["output_tokens"] = s.usage.CompletionTokens
		cached := 0
		if s.usage.PromptTokensDetails != nil && s.usage.PromptTokensDetails.CachedTokens > 0 {
			cached = s.usage.PromptTokensDetails.CachedTokens
		}
		if cached > 0 && s.usage.PromptTokens >= cached {
			usageMap["input_tokens"] = s.usage.PromptTokens - cached
			usageMap["cache_read_input_tokens"] = cached
		} else if s.usage.PromptTokens > 0 {
			usageMap["input_tokens"] = s.usage.PromptTokens
		}
	}

	frames = append(frames, formatAnthropicSSE("message_delta", map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason":   stopReason,
			"stop_sequence": nil,
		},
		"usage": usageMap,
	}))
	frames = append(frames, formatAnthropicSSE("message_stop", map[string]any{
		"type": "message_stop",
	}))
	return frames, nil
}

func (s *openAIToAnthropicStream) emitMessageStart() []byte {
	s.started = true
	id := s.msgID
	if id == "" {
		id = "msg_marv"
	}
	model := s.responseModel
	if model == "" {
		model = s.model
	}
	inputTokens := 0
	if s.usage != nil {
		inputTokens = s.usage.PromptTokens
	}
	return formatAnthropicSSE("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            id,
			"type":          "message",
			"role":          "assistant",
			"content":       []any{},
			"model":         model,
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage": map[string]any{
				"input_tokens":  inputTokens,
				"output_tokens": 0,
			},
		},
	})
}

func (s *openAIToAnthropicStream) allocBlockIndex() int {
	idx := s.nextBlockIdx
	s.nextBlockIdx++
	return idx
}

func (s *openAIToAnthropicStream) closeNonToolBlock() [][]byte {
	if s.openNonToolType == "" {
		return nil
	}
	idx := s.openNonToolIdx
	s.openNonToolType = ""
	s.openNonToolIdx = 0
	return [][]byte{formatAnthropicSSE("content_block_stop", map[string]any{
		"type":  "content_block_stop",
		"index": idx,
	})}
}

func (s *openAIToAnthropicStream) closeAllOpenBlocks() [][]byte {
	var frames [][]byte
	frames = append(frames, s.closeNonToolBlock()...)
	if len(s.openToolBlocks) > 0 {
		idxs := make([]int, 0, len(s.openToolBlocks))
		for idx := range s.openToolBlocks {
			idxs = append(idxs, idx)
		}
		sort.Ints(idxs)
		for _, idx := range idxs {
			frames = append(frames, formatAnthropicSSE("content_block_stop", map[string]any{
				"type":  "content_block_stop",
				"index": idx,
			}))
		}
		clear(s.openToolBlocks)
	}
	return frames
}

func (s *openAIToAnthropicStream) resolveToolCallIndex(tc openAIToolCall) int {
	if tc.Index != nil {
		return *tc.Index
	}
	if tc.ID != "" {
		return len(s.toolBlockByOAIIdx)
	}
	if n := len(s.toolBlockByOAIIdx); n > 0 {
		return n - 1
	}
	return 0
}

func formatAnthropicSSE(eventName string, payload any) []byte {
	b, _ := marshalNoEscapeHTML(payload)
	out := make([]byte, 0, len("event: \ndata: \n\n")+len(eventName)+len(b))
	out = append(out, "event: "...)
	out = append(out, eventName...)
	out = append(out, "\ndata: "...)
	out = append(out, b...)
	out = append(out, "\n\n"...)
	return out
}
