package dialect

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// anthropicToOpenAIRequest translates an Anthropic /v1/messages payload into
// an OpenAI /v1/chat/completions payload.
func anthropicToOpenAIRequest(body []byte, upstreamModel string) ([]byte, error) {
	var in struct {
		Model         string                 `json:"model"`
		MaxTokens     json.RawMessage        `json:"max_tokens,omitempty"`
		System        json.RawMessage        `json:"system,omitempty"`
		Messages      []anthropicMessage     `json:"messages"`
		Temperature   *float64               `json:"temperature,omitempty"`
		TopP          *float64               `json:"top_p,omitempty"`
		StopSequences []string               `json:"stop_sequences,omitempty"`
		Stream        bool                   `json:"stream,omitempty"`
		Tools         []anthropicTool        `json:"tools,omitempty"`
		ToolChoice    *anthropicToolChoice   `json:"tool_choice,omitempty"`
		Thinking      *anthropicThinking     `json:"thinking,omitempty"`
		OutputConfig  *anthropicOutputConfig `json:"output_config,omitempty"`
		OutputFormat  *anthropicOutputFormat `json:"output_format,omitempty"`
		Metadata      *anthropicMetadata     `json:"metadata,omitempty"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("decode anthropic request: %w", err)
	}

	type openAIMessageOut struct {
		Role             string           `json:"role"`
		Content          any              `json:"content"`
		ToolCallID       string           `json:"tool_call_id,omitempty"`
		ToolCalls        []openAIToolCall `json:"tool_calls,omitempty"`
		ReasoningContent string           `json:"reasoning_content,omitempty"`
	}

	outMsgs := make([]openAIMessageOut, 0, len(in.Messages)+1)

	if sysText := extractAnthropicSystemText(in.System); sysText != "" {
		outMsgs = append(outMsgs, openAIMessageOut{
			Role:    "system",
			Content: sysText,
		})
	}

	for _, msg := range in.Messages {
		trimmed := bytes.TrimSpace(msg.Content)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			outMsgs = append(outMsgs, openAIMessageOut{Role: msg.Role, Content: ""})
			continue
		}
		if trimmed[0] == '"' {
			var s string
			if err := json.Unmarshal(trimmed, &s); err != nil {
				return nil, fmt.Errorf("decode anthropic message string content: %w", err)
			}
			outMsgs = append(outMsgs, openAIMessageOut{Role: msg.Role, Content: s})
			continue
		}
		if trimmed[0] != '[' {
			return nil, fmt.Errorf("unexpected anthropic content JSON shape in role %q", msg.Role)
		}

		var blocks []anthropicContentBlock
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return nil, fmt.Errorf("decode anthropic content blocks: %w", err)
		}

		switch msg.Role {
		case "user":
			var toolResults []openAIMessageOut
			var userParts []openAIContentPart
			for _, b := range blocks {
				switch b.Type {
				case "tool_result":
					toolResults = append(toolResults, openAIMessageOut{
						Role:       "tool",
						ToolCallID: b.ToolUseID,
						Content:    anthropicToolResultToString(b.Content),
					})
				case "text":
					userParts = append(userParts, openAIContentPart{
						Type: "text",
						Text: b.Text,
					})
				case "image":
					if url := anthropicImageToOpenAIURL(b.Source); url != "" {
						userParts = append(userParts, openAIContentPart{
							Type:     "image_url",
							ImageURL: &openAIImageURL{URL: url},
						})
					}
				}
			}
			outMsgs = append(outMsgs, toolResults...)
			if len(userParts) > 0 {
				if len(userParts) == 1 && userParts[0].Type == "text" {
					outMsgs = append(outMsgs, openAIMessageOut{Role: "user", Content: userParts[0].Text})
				} else {
					outMsgs = append(outMsgs, openAIMessageOut{Role: "user", Content: userParts})
				}
			} else if len(toolResults) == 0 {
				outMsgs = append(outMsgs, openAIMessageOut{Role: "user", Content: ""})
			}

		case "assistant":
			var textParts []string
			var thinkingParts []string
			var toolCalls []openAIToolCall
			for _, b := range blocks {
				switch b.Type {
				case "text":
					if b.Text != "" {
						textParts = append(textParts, b.Text)
					}
				case "thinking":
					if b.Thinking != "" {
						thinkingParts = append(thinkingParts, b.Thinking)
					}
				case "tool_use":
					args := "{}"
					if t := bytes.TrimSpace(b.Input); len(t) > 0 && string(t) != "null" {
						var buf bytes.Buffer
						if json.Compact(&buf, t) == nil {
							args = buf.String()
						} else {
							args = string(t)
						}
					}
					toolCalls = append(toolCalls, openAIToolCall{
						ID:   b.ID,
						Type: "function",
						Function: openAIFunctionCall{
							Name:      b.Name,
							Arguments: args,
						},
					})
				}
			}
			var content any
			joined := strings.Join(textParts, "")
			if joined != "" || len(toolCalls) == 0 {
				content = joined
			}
			outMsgs = append(outMsgs, openAIMessageOut{
				Role:             "assistant",
				Content:          content,
				ToolCalls:        toolCalls,
				ReasoningContent: strings.Join(thinkingParts, ""),
			})

		default:
			outMsgs = append(outMsgs, openAIMessageOut{
				Role:    msg.Role,
				Content: extractTextFromAnthropicBlocks(blocks),
			})
		}
	}

	out := struct {
		Model             string             `json:"model"`
		Messages          []openAIMessageOut `json:"messages"`
		MaxTokens         int                `json:"max_tokens,omitempty"`
		Temperature       *float64           `json:"temperature,omitempty"`
		TopP              *float64           `json:"top_p,omitempty"`
		Stop              []string           `json:"stop,omitempty"`
		Stream            bool               `json:"stream,omitempty"`
		StreamOptions     *openAIStreamOpts  `json:"stream_options,omitempty"`
		Tools             []openAITool       `json:"tools,omitempty"`
		ToolChoice        any                `json:"tool_choice,omitempty"`
		ParallelToolCalls *bool              `json:"parallel_tool_calls,omitempty"`
		ResponseFormat    any                `json:"response_format,omitempty"`
		ReasoningEffort   string             `json:"reasoning_effort,omitempty"`
		User              string             `json:"user,omitempty"`
	}{
		Model:       upstreamModel,
		Messages:    outMsgs,
		MaxTokens:   parseTolerantPositiveInt(in.MaxTokens),
		Temperature: in.Temperature,
		TopP:        in.TopP,
		Stop:        in.StopSequences,
		Stream:      in.Stream,
	}

	if in.Stream {
		out.StreamOptions = &openAIStreamOpts{IncludeUsage: true}
	}
	if in.Metadata != nil && in.Metadata.UserID != "" {
		out.User = in.Metadata.UserID
	}

	// Tools
	for _, t := range in.Tools {
		if t.Name == "" {
			continue
		}
		// Skip Anthropic server-side built-in tools that have no input_schema.
		if t.Type != "" && t.Type != "custom" && len(bytes.TrimSpace(t.InputSchema)) == 0 {
			continue
		}
		params := normalizeJSONObject(t.InputSchema, `{"type":"object","properties":{}}`)
		out.Tools = append(out.Tools, openAITool{
			Type: "function",
			Function: openAIFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  params,
				Strict:      t.Strict,
			},
		})
	}

	// Tool choice
	if in.ToolChoice != nil {
		switch in.ToolChoice.Type {
		case "auto":
			out.ToolChoice = "auto"
		case "any":
			out.ToolChoice = "required"
		case "none":
			out.ToolChoice = "none"
		case "tool":
			if in.ToolChoice.Name != "" {
				out.ToolChoice = map[string]any{
					"type": "function",
					"function": map[string]string{
						"name": in.ToolChoice.Name,
					},
				}
			}
		}
		if in.ToolChoice.DisableParallelToolUse != nil && *in.ToolChoice.DisableParallelToolUse {
			f := false
			out.ParallelToolCalls = &f
		}
	}

	// Thinking -> reasoning_effort
	if in.Thinking != nil {
		switch in.Thinking.Type {
		case "enabled":
			switch {
			case in.Thinking.BudgetTokens <= 2048:
				out.ReasoningEffort = "low"
			case in.Thinking.BudgetTokens <= 8192:
				out.ReasoningEffort = "medium"
			default:
				out.ReasoningEffort = "high"
			}
		case "adaptive":
			if in.OutputConfig != nil && in.OutputConfig.Effort != "" {
				out.ReasoningEffort = in.OutputConfig.Effort
			} else {
				out.ReasoningEffort = "medium"
			}
		}
	}

	// Structured outputs: output_config.format (GA) or deprecated output_format -> response_format
	var outFmt *anthropicOutputFormat
	if in.OutputConfig != nil && in.OutputConfig.Format != nil {
		outFmt = in.OutputConfig.Format
	} else if in.OutputFormat != nil {
		outFmt = in.OutputFormat
	}
	if outFmt != nil && outFmt.Type == "json_schema" && len(bytes.TrimSpace(outFmt.Schema)) > 0 {
		out.ResponseFormat = map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   "response",
				"schema": outFmt.Schema,
				"strict": true,
			},
		}
	}

	return marshalNoEscapeHTML(out)
}

// openAIToAnthropicResponse translates a non-streaming OpenAI /v1/chat/completions response
// into an Anthropic /v1/messages response.
func openAIToAnthropicResponse(body []byte, responseModel string) ([]byte, error) {
	var in openAIResponse
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("decode openai response: %w", err)
	}

	id := in.ID
	if id == "" {
		id = "msg_marv"
	}
	model := responseModel
	if model == "" {
		model = in.Model
	}

	content := make([]anthropicContentBlock, 0)
	stopReason := "end_turn"
	hasTools := false

	if len(in.Choices) > 0 {
		ch := in.Choices[0]
		reasoning := ch.Message.ReasoningContent
		if reasoning == "" {
			reasoning = ch.Message.Reasoning
		}
		if reasoning != "" {
			content = append(content, anthropicContentBlock{
				Type:     "thinking",
				Thinking: reasoning,
			})
		}
		if ch.Message.Content != nil && *ch.Message.Content != "" {
			content = append(content, anthropicContentBlock{
				Type: "text",
				Text: *ch.Message.Content,
			})
		}
		for i, tc := range ch.Message.ToolCalls {
			hasTools = true
			tcID := tc.ID
			if tcID == "" {
				tcID = fmt.Sprintf("toolu_marv_%d", i+1)
			}
			content = append(content, anthropicContentBlock{
				Type:  "tool_use",
				ID:    tcID,
				Name:  tc.Function.Name,
				Input: parseJSONObjectOrWrap(tc.Function.Arguments),
			})
		}
		if len(ch.Message.ToolCalls) == 0 && ch.Message.FunctionCall != nil && ch.Message.FunctionCall.Name != "" {
			hasTools = true
			content = append(content, anthropicContentBlock{
				Type:  "tool_use",
				ID:    "toolu_marv_1",
				Name:  ch.Message.FunctionCall.Name,
				Input: parseJSONObjectOrWrap(ch.Message.FunctionCall.Arguments),
			})
		}
		stopReason = mapOpenAIFinishReasonToAnthropic(ch.FinishReason, hasTools)
	}

	var usage anthropicUsage
	if in.Usage != nil {
		usage.OutputTokens = in.Usage.CompletionTokens
		cached := 0
		if in.Usage.PromptTokensDetails != nil && in.Usage.PromptTokensDetails.CachedTokens > 0 {
			cached = in.Usage.PromptTokensDetails.CachedTokens
		}
		if cached > 0 && in.Usage.PromptTokens >= cached {
			usage.InputTokens = in.Usage.PromptTokens - cached
			usage.CacheReadInputTokens = cached
		} else {
			usage.InputTokens = in.Usage.PromptTokens
		}
	}

	out := anthropicResponse{
		ID:           id,
		Type:         "message",
		Role:         "assistant",
		Model:        model,
		Content:      content,
		StopReason:   stopReason,
		StopSequence: nil,
		Usage:        usage,
	}

	return marshalNoEscapeHTML(out)
}

func mapOpenAIFinishReasonToAnthropic(finishReason string, hasToolCalls bool) string {
	switch finishReason {
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	case "content_filter":
		return "refusal"
	case "stop", "":
		if hasToolCalls {
			return "tool_use"
		}
		return "end_turn"
	default:
		if hasToolCalls {
			return "tool_use"
		}
		return "end_turn"
	}
}

func extractAnthropicSystemText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s
		}
		return ""
	}
	if trimmed[0] == '[' {
		var blocks []anthropicContentBlock
		if json.Unmarshal(trimmed, &blocks) == nil {
			return extractTextFromAnthropicBlocks(blocks)
		}
	}
	return ""
}

func extractTextFromAnthropicBlocks(blocks []anthropicContentBlock) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func anthropicImageToOpenAIURL(src *anthropicImageSource) string {
	if src == nil {
		return ""
	}
	switch src.Type {
	case "base64":
		mt := src.MediaType
		if mt == "" {
			mt = "image/png"
		}
		return "data:" + mt + ";base64," + src.Data
	case "url":
		return src.URL
	default:
		return ""
	}
}

func anthropicToolResultToString(content any) string {
	if content == nil {
		return ""
	}
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if t, _ := m["type"].(string); t == "text" {
					if s, ok := m["text"].(string); ok {
						parts = append(parts, s)
						continue
					}
				}
			}
			if b, err := marshalNoEscapeHTML(item); err == nil {
				parts = append(parts, string(b))
			}
		}
		return strings.Join(parts, "\n")
	default:
		b, err := marshalNoEscapeHTML(v)
		if err != nil {
			return ""
		}
		return string(b)
	}
}
