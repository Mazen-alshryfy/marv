package dialect

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mwpastore/marv/internal/thinking"
)

// anthropicToOpenAIRequest translates an Anthropic /v1/messages payload into
// an OpenAI /v1/chat/completions payload. opts carries the target model's
// declared thinking levels and the adjustment hook (see RequestOptions); nil
// uses defaults.
func anthropicToOpenAIRequest(body []byte, upstreamModel string, opts *RequestOptions) ([]byte, error) {
	opts = opts.orEmpty()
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
			return nil, fmt.Errorf("unexpected anthropic content JSON shape in role %s", featureName(msg.Role))
		}

		var blocks []anthropicContentBlock
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return nil, fmt.Errorf("decode anthropic content blocks: %w", err)
		}

		switch msg.Role {
		case "user":
			var toolResults []openAIMessageOut
			var toolImages []openAIContentPart
			var userParts []openAIContentPart
			for _, b := range blocks {
				switch b.Type {
				case "tool_result":
					text, images, err := anthropicToolResultToOpenAI(b.Content)
					if err != nil {
						return nil, err
					}
					if b.IsError {
						// OpenAI tool messages have no error flag; say it in the content.
						text = "[tool error] " + text
					}
					toolResults = append(toolResults, openAIMessageOut{
						Role:       "tool",
						ToolCallID: b.ToolUseID,
						Content:    text,
					})
					toolImages = append(toolImages, images...)
				case "text":
					userParts = append(userParts, openAIContentPart{
						Type: "text",
						Text: b.Text,
					})
				case "image":
					url := anthropicImageToOpenAIURL(b.Source)
					if url == "" {
						return nil, untranslatable("image source type %s has no OpenAI equivalent", featureName(imageSourceType(b.Source)))
					}
					userParts = append(userParts, openAIContentPart{
						Type:     "image_url",
						ImageURL: &openAIImageURL{URL: url},
					})
				default:
					return nil, untranslatable("user content block type %s has no OpenAI equivalent", featureName(b.Type))
				}
			}
			outMsgs = append(outMsgs, toolResults...)
			// Tool messages carry text only: images a tool returned follow the tool
			// messages in a user message, where the model can see them.
			userParts = append(toolImages, userParts...)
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
				case "redacted_thinking":
					// Opaque encrypted reasoning: meaningless to another provider.
				default:
					return nil, untranslatable("assistant content block type %s has no OpenAI equivalent", featureName(b.Type))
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
		Model               string             `json:"model"`
		Messages            []openAIMessageOut `json:"messages"`
		MaxTokens           int                `json:"max_tokens,omitempty"`
		MaxCompletionTokens int                `json:"max_completion_tokens,omitempty"`
		Temperature         *float64           `json:"temperature,omitempty"`
		TopP                *float64           `json:"top_p,omitempty"`
		Stop                []string           `json:"stop,omitempty"`
		Stream              bool               `json:"stream,omitempty"`
		StreamOptions       *openAIStreamOpts  `json:"stream_options,omitempty"`
		Tools               []openAITool       `json:"tools,omitempty"`
		ToolChoice          any                `json:"tool_choice,omitempty"`
		ParallelToolCalls   *bool              `json:"parallel_tool_calls,omitempty"`
		ResponseFormat      any                `json:"response_format,omitempty"`
		ReasoningEffort     string             `json:"reasoning_effort,omitempty"`
		User                string             `json:"user,omitempty"`
	}{
		Model:       upstreamModel,
		Messages:    outMsgs,
		Temperature: in.Temperature,
		TopP:        in.TopP,
		Stop:        in.StopSequences,
		Stream:      in.Stream,
	}
	// A declared sampling_params: false drops both, as it does toward Anthropic. There is
	// no model-name rule in this direction: undeclared, they pass through.
	if opts.SamplingParams != nil && !*opts.SamplingParams {
		out.Temperature = nil
		out.TopP = nil
	}
	// OpenAI reasoning models (o-series, GPT-5 family) reject max_tokens and require
	// max_completion_tokens; many OpenAI-compatible servers only know max_tokens. A
	// declared output_limit_field overrides the model-name rule.
	if opts.takesMaxCompletionTokens(upstreamModel) {
		out.MaxCompletionTokens = parseTolerantPositiveInt(in.MaxTokens)
	} else {
		out.MaxTokens = parseTolerantPositiveInt(in.MaxTokens)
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

	// Tool choice. OpenAI rejects tool_choice and parallel_tool_calls without tools (built-in
	// server tools are dropped above), and a named choice must refer to a surviving tool.
	if in.ToolChoice != nil && in.ToolChoice.Type == "tool" && in.ToolChoice.Name != "" {
		found := false
		for _, t := range out.Tools {
			found = found || t.Function.Name == in.ToolChoice.Name
		}
		if !found {
			return nil, untranslatable("tool_choice names a tool that is not among the translatable tools")
		}
	}
	if in.ToolChoice != nil && len(out.Tools) > 0 {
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

	// Thinking / effort -> reasoning_effort. output_config.effort is valid without a
	// thinking field (always-adaptive models), so it is read on its own.
	effort := ""
	if in.OutputConfig != nil {
		effort = openAIEffortForAnthropic(in.OutputConfig.Effort)
	}
	switch {
	case in.Thinking != nil && in.Thinking.Type == "disabled":
	case in.Thinking != nil && in.Thinking.Type == "enabled":
		switch {
		case in.Thinking.BudgetTokens <= 2048:
			out.ReasoningEffort = "low"
		case in.Thinking.BudgetTokens <= 8192:
			out.ReasoningEffort = "medium"
		default:
			out.ReasoningEffort = "high"
		}
	case effort != "":
		out.ReasoningEffort = effort
	case in.Thinking != nil && in.Thinking.Type == "adaptive":
		out.ReasoningEffort = "medium"
	}
	// Constrain the chosen level to what the target actually accepts: its declared
	// thinking_levels, or {low, medium, high} when undeclared (OpenAI's
	// reasoning_effort is documented to accept those everywhere). A mismatch maps
	// to the nearest supported level, ties up.
	out.ReasoningEffort = mapThinkingLevel(opts, out.ReasoningEffort, defaultOpenAIReasoningLevels)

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
	var in struct {
		openAIResponse
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("decode openai response: %w", err)
	}
	// Some gateways answer 200 with an error envelope; never turn that (or any body with
	// no choices) into a successful empty message.
	if t := bytes.TrimSpace(in.Error); len(t) > 0 && !bytes.Equal(t, []byte("null")) {
		return nil, fmt.Errorf("%w: openai body carries an error: %s", ErrMalformedResponse, truncateForError(t))
	}
	if len(in.Choices) == 0 {
		return nil, fmt.Errorf("%w: openai body has no choices", ErrMalformedResponse)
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

	{
		ch := in.Choices[0]
		// reasoning_content is not returned as a thinking block: Anthropic clients replay
		// assistant blocks verbatim, and an unsigned thinking block makes every later turn
		// that reaches a native Anthropic upstream fail with a 400.
		if ch.Message.Content != nil && *ch.Message.Content != "" {
			content = append(content, anthropicContentBlock{
				Type: "text",
				Text: *ch.Message.Content,
			})
		}
		for i, tc := range ch.Message.ToolCalls {
			hasTools = true
			tcID := SanitizeToolID(tc.ID)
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

// anthropicToolResultToOpenAI splits Anthropic tool_result content into the text of an
// OpenAI tool message and any images, which OpenAI tool messages cannot carry. Each image
// leaves a short placeholder in the text; other non-text items are untranslatable.
func anthropicToolResultToOpenAI(content any) (string, []openAIContentPart, error) {
	if content == nil {
		return "", nil, nil
	}
	switch v := content.(type) {
	case string:
		return v, nil, nil
	case []any:
		var parts []string
		var images []openAIContentPart
		for _, item := range v {
			m, _ := item.(map[string]any)
			t, _ := m["type"].(string)
			switch t {
			case "text":
				s, _ := m["text"].(string)
				parts = append(parts, s)
			case "image":
				var src anthropicImageSource
				if raw, err := json.Marshal(m["source"]); err == nil {
					_ = json.Unmarshal(raw, &src)
				}
				url := anthropicImageToOpenAIURL(&src)
				if url == "" {
					return "", nil, untranslatable("tool_result image source type %s has no OpenAI equivalent", featureName(src.Type))
				}
				images = append(images, openAIContentPart{Type: "image_url", ImageURL: &openAIImageURL{URL: url}})
				parts = append(parts, "[image returned by the tool; attached in the next user message]")
			default:
				return "", nil, untranslatable("tool_result content type %s has no OpenAI equivalent", featureName(t))
			}
		}
		return strings.Join(parts, "\n"), images, nil
	default:
		b, err := marshalNoEscapeHTML(v)
		if err != nil {
			return "", nil, nil
		}
		return string(b), nil, nil
	}
}

func imageSourceType(src *anthropicImageSource) string {
	if src == nil {
		return ""
	}
	return src.Type
}

// openAIEffortForAnthropic normalizes an Anthropic output_config.effort to a
// canonical thinking level, returning "" (drop) for names outside the scale and
// for "none", which marv has always expressed as the absence of reasoning_effort.
// Constraining the level to the target's supported set happens after the switch
// in anthropicToOpenAIRequest, not here.
func openAIEffortForAnthropic(effort string) string {
	e := strings.ToLower(strings.TrimSpace(effort))
	if e == "none" || !thinking.IsValid(e) {
		return ""
	}
	return e
}

// usesMaxCompletionTokens reports whether an OpenAI model needs max_completion_tokens
// instead of max_tokens: the o-series and GPT-5 family reasoning models. An optional
// routing prefix such as "openai/" is ignored.
func usesMaxCompletionTokens(model string) bool {
	m := strings.ToLower(model)
	if i := strings.LastIndexByte(m, '/'); i >= 0 {
		m = m[i+1:]
	}
	if strings.HasPrefix(m, "gpt-5") {
		return true
	}
	return len(m) >= 2 && m[0] == 'o' && m[1] >= '1' && m[1] <= '9'
}

func truncateForError(b []byte) string {
	const max = 200
	if len(b) > max {
		return string(b[:max]) + "..."
	}
	return string(b)
}
