package dialect

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// reasoningPingInterval bounds how long the downstream Anthropic stream stays silent
// while upstream reasoning deltas (which are not forwarded, see feed) are arriving.
const reasoningPingInterval = 5 * time.Second

type openAIToAnthropicStream struct {
	responseModel string

	msgID        string
	model        string
	started      bool
	finished     bool
	sawTerminal  bool // [DONE] or a finish_reason arrived
	nextBlockIdx int
	lastEmit     time.Time

	textOpen bool
	textIdx  int

	// Tool calls are emitted one block at a time so Anthropic clients never see two open
	// content blocks: the first tool streams live; tools that start while it is open are
	// buffered and emitted whole once it is closed (by text, the finish, or end of stream).
	toolByOAIIdx map[int]*o2aStreamTool
	liveTool     *o2aStreamTool
	pendingTools []*o2aStreamTool
	hasToolCalls bool

	finishReason string
	usage        *openAIUsage
}

type o2aStreamTool struct {
	id       string
	name     string
	args     strings.Builder // buffered arguments (pending tools only)
	state    int             // toolPending, toolLive, toolClosed
	blockIdx int
}

const (
	toolPending = iota
	toolLive
	toolClosed
)

func newOpenAIToAnthropicStream(responseModel string) *openAIToAnthropicStream {
	return &openAIToAnthropicStream{
		responseModel: responseModel,
		toolByOAIIdx:  make(map[int]*o2aStreamTool),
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
	frames, hasContent, err := s.feed(data)
	if len(frames) > 0 {
		s.lastEmit = time.Now()
	}
	return frames, hasContent, err
}

func (s *openAIToAnthropicStream) feed(data []byte) ([][]byte, bool, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, false, nil
	}
	if bytes.Equal(trimmed, []byte("[DONE]")) {
		s.sawTerminal = true
		frames, err := s.Finish()
		return frames, false, err
	}

	var chunk openAIStreamChunk
	if err := json.Unmarshal(trimmed, &chunk); err != nil {
		return nil, false, fmt.Errorf("decode openai SSE chunk: %w", err)
	}

	if chunk.Error != nil {
		errType := chunk.Error.Type
		if errType == "" {
			errType = "api_error"
		}
		s.finished = true
		upErr := &UpstreamError{Type: errType, Message: chunk.Error.Message}
		return [][]byte{anthropicErrorFrame(errType, chunk.Error.Message)}, false, upErr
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

		// 1. Reasoning deltas are not forwarded: Anthropic clients replay thinking blocks
		// verbatim, and an unsigned thinking block in history makes every later turn that
		// reaches a native Anthropic upstream fail with a 400. Keep the client's connection
		// alive with an occasional ping while the upstream is reasoning.
		if d.ReasoningContent != "" || d.Reasoning != "" {
			hasContent = true
			if len(frames) == 0 && time.Since(s.lastEmit) >= reasoningPingInterval {
				frames = append(frames, KeepaliveFrame(Anthropic))
			}
		}

		// 2. Text delta.
		if d.Content != "" {
			hasContent = true
			frames = append(frames, s.flushTools()...)
			if !s.textOpen {
				s.textOpen = true
				s.textIdx = s.allocBlockIndex()
				frames = append(frames, formatAnthropicSSE("content_block_start", map[string]any{
					"type":  "content_block_start",
					"index": s.textIdx,
					"content_block": map[string]any{
						"type": "text",
						"text": "",
					},
				}))
			}
			frames = append(frames, formatAnthropicSSE("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": s.textIdx,
				"delta": map[string]any{
					"type": "text_delta",
					"text": d.Content,
				},
			}))
		}

		// 3. Tool call deltas (sequential and interleaved parallel tool calls).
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
			oaiIdx := s.resolveToolCallIndex(tc)
			t, exists := s.toolByOAIIdx[oaiIdx]
			if !exists {
				t = &o2aStreamTool{id: tc.ID, name: tc.Function.Name}
				s.toolByOAIIdx[oaiIdx] = t
				s.hasToolCalls = true
				if s.liveTool == nil && len(s.pendingTools) == 0 {
					frames = append(frames, s.closeTextBlock()...)
					frames = append(frames, s.startToolBlock(t))
				} else {
					s.pendingTools = append(s.pendingTools, t)
				}
			} else if t.state == toolPending {
				if t.id == "" {
					t.id = tc.ID
				}
				if t.name == "" {
					t.name = tc.Function.Name
				}
			}
			if tc.Function.Arguments == "" {
				continue
			}
			switch t.state {
			case toolLive:
				frames = append(frames, inputJSONDelta(t.blockIdx, tc.Function.Arguments))
			case toolPending:
				t.args.WriteString(tc.Function.Arguments)
			default:
				return nil, false, fmt.Errorf("openai SSE: arguments for tool call %d arrived after its block was closed", oaiIdx)
			}
		}

		if ch.FinishReason != nil && *ch.FinishReason != "" {
			s.finishReason = *ch.FinishReason
			s.sawTerminal = true
		}
	}

	return frames, hasContent, nil
}

// Usage implements StreamTranslator. OpenAI's prompt_tokens already includes cached tokens.
func (s *openAIToAnthropicStream) Usage() (int, int, bool) {
	if s.usage == nil {
		return 0, 0, false
	}
	return s.usage.PromptTokens, s.usage.CompletionTokens, true
}

func (s *openAIToAnthropicStream) Finish() ([][]byte, error) {
	if s.finished || !s.started {
		return nil, nil
	}
	s.finished = true

	if !s.sawTerminal {
		// The upstream stopped without [DONE] or a finish_reason: do not dress a truncated
		// stream up as a clean completion.
		return [][]byte{anthropicErrorFrame("api_error", "upstream stream ended before completion")}, ErrStreamTruncated
	}

	var frames [][]byte
	frames = append(frames, s.closeTextBlock()...)
	frames = append(frames, s.flushTools()...)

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

func anthropicErrorFrame(errType, message string) []byte {
	return formatAnthropicSSE("error", map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    errType,
			"message": message,
		},
	})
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

func contentBlockStop(idx int) []byte {
	return formatAnthropicSSE("content_block_stop", map[string]any{
		"type":  "content_block_stop",
		"index": idx,
	})
}

func inputJSONDelta(idx int, partial string) []byte {
	return formatAnthropicSSE("content_block_delta", map[string]any{
		"type":  "content_block_delta",
		"index": idx,
		"delta": map[string]any{
			"type":         "input_json_delta",
			"partial_json": partial,
		},
	})
}

func (s *openAIToAnthropicStream) closeTextBlock() [][]byte {
	if !s.textOpen {
		return nil
	}
	s.textOpen = false
	return [][]byte{contentBlockStop(s.textIdx)}
}

// startToolBlock opens t as a new content block and makes it the live tool.
func (s *openAIToAnthropicStream) startToolBlock(t *o2aStreamTool) []byte {
	t.blockIdx = s.allocBlockIndex()
	t.state = toolLive
	s.liveTool = t
	id := t.id
	if id == "" {
		id = fmt.Sprintf("toolu_marv_%d", t.blockIdx)
	}
	return formatAnthropicSSE("content_block_start", map[string]any{
		"type":  "content_block_start",
		"index": t.blockIdx,
		"content_block": map[string]any{
			"type":  "tool_use",
			"id":    SanitizeToolID(id),
			"name":  t.name,
			"input": map[string]any{},
		},
	})
}

// flushTools closes the live tool block, then emits every buffered tool as a complete
// start/delta/stop sequence, leaving no tool block open.
func (s *openAIToAnthropicStream) flushTools() [][]byte {
	var frames [][]byte
	if t := s.liveTool; t != nil {
		t.state = toolClosed
		s.liveTool = nil
		frames = append(frames, contentBlockStop(t.blockIdx))
	}
	for _, t := range s.pendingTools {
		frames = append(frames, s.startToolBlock(t))
		if t.args.Len() > 0 {
			frames = append(frames, inputJSONDelta(t.blockIdx, t.args.String()))
		}
		t.state = toolClosed
		s.liveTool = nil
		frames = append(frames, contentBlockStop(t.blockIdx))
	}
	s.pendingTools = nil
	return frames
}

func (s *openAIToAnthropicStream) resolveToolCallIndex(tc openAIToolCall) int {
	if tc.Index != nil {
		return *tc.Index
	}
	if tc.ID != "" {
		return len(s.toolByOAIIdx)
	}
	if n := len(s.toolByOAIIdx); n > 0 {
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
