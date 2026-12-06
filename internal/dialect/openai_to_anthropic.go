package dialect

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mwpastore/marv/internal/thinking"
)

const defaultAnthropicMaxTokens = 4096

// --- Wire types (shared by request, response, and streaming translators) ---

type openAIRequest struct {
	Model               string            `json:"model"`
	Messages            []openAIMessage   `json:"messages"`
	MaxTokens           json.RawMessage   `json:"max_tokens,omitempty"`
	MaxCompletionTokens json.RawMessage   `json:"max_completion_tokens,omitempty"`
	Temperature         *float64          `json:"temperature,omitempty"`
	TopP                *float64          `json:"top_p,omitempty"`
	Stop                json.RawMessage   `json:"stop,omitempty"`
	Stream              bool              `json:"stream,omitempty"`
	StreamOptions       *openAIStreamOpts `json:"stream_options,omitempty"`
	Tools               []openAITool      `json:"tools,omitempty"`
	ToolChoice          json.RawMessage   `json:"tool_choice,omitempty"`
	ParallelToolCalls   *bool             `json:"parallel_tool_calls,omitempty"`
	ResponseFormat      json.RawMessage   `json:"response_format,omitempty"`
	ReasoningEffort     string            `json:"reasoning_effort,omitempty"`
	Reasoning           *openAIReasoning  `json:"reasoning,omitempty"`
	User                string            `json:"user,omitempty"`
	// Legacy (pre-tools) function calling.
	Functions    []openAIFunction `json:"functions,omitempty"`
	FunctionCall json.RawMessage  `json:"function_call,omitempty"`
}

type openAIStreamOpts struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

type openAIReasoning struct {
	Effort    string `json:"effort,omitempty"`
	MaxTokens int    `json:"max_tokens,omitempty"`
}

type openAIMessage struct {
	Role             string              `json:"role"`
	Content          json.RawMessage     `json:"content,omitempty"`
	Name             string              `json:"name,omitempty"`
	ToolCallID       string              `json:"tool_call_id,omitempty"`
	ToolCalls        []openAIToolCall    `json:"tool_calls,omitempty"`
	FunctionCall     *openAIFunctionCall `json:"function_call,omitempty"`
	ReasoningContent string              `json:"reasoning_content,omitempty"`
	Reasoning        string              `json:"reasoning,omitempty"`
}

type openAIContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	Refusal  string          `json:"refusal,omitempty"`
	ImageURL *openAIImageURL `json:"image_url,omitempty"`
}

type openAIImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

type openAITool struct {
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}

type openAIFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

type openAIToolCall struct {
	Index    *int               `json:"index,omitempty"`
	ID       string             `json:"id,omitempty"`
	Type     string             `json:"type,omitempty"`
	Function openAIFunctionCall `json:"function"`
}

type openAIFunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments"`
}

type openAIResponse struct {
	ID      string         `json:"id"`
	Object  string         `json:"object"`
	Created int64          `json:"created"`
	Model   string         `json:"model"`
	Choices []openAIChoice `json:"choices"`
	Usage   *openAIUsage   `json:"usage,omitempty"`
}

type openAIChoice struct {
	Index        int               `json:"index"`
	Message      openAIResponseMsg `json:"message"`
	FinishReason string            `json:"finish_reason"`
}

type openAIResponseMsg struct {
	Role             string              `json:"role"`
	Content          *string             `json:"content"`
	ReasoningContent string              `json:"reasoning_content,omitempty"`
	Reasoning        string              `json:"reasoning,omitempty"`
	ToolCalls        []openAIToolCall    `json:"tool_calls,omitempty"`
	FunctionCall     *openAIFunctionCall `json:"function_call,omitempty"`
}

type openAIUsage struct {
	PromptTokens        int                        `json:"prompt_tokens"`
	CompletionTokens    int                        `json:"completion_tokens"`
	TotalTokens         int                        `json:"total_tokens"`
	PromptTokensDetails *openAIPromptTokensDetails `json:"prompt_tokens_details,omitempty"`
}

type openAIPromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens,omitempty"`
}

// --- Anthropic wire types ---

type anthropicRequest struct {
	Model         string                 `json:"model"`
	MaxTokens     int                    `json:"max_tokens"`
	System        any                    `json:"system,omitempty"`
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

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthropicMessageOut struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type anthropicContentBlock struct {
	Type      string                `json:"type"`
	Text      string                `json:"text,omitempty"`
	Thinking  string                `json:"thinking,omitempty"`
	Signature string                `json:"signature,omitempty"`
	Source    *anthropicImageSource `json:"source,omitempty"`
	ID        string                `json:"id,omitempty"`
	Name      string                `json:"name,omitempty"`
	Input     json.RawMessage       `json:"input,omitempty"`
	ToolUseID string                `json:"tool_use_id,omitempty"`
	Content   any                   `json:"content,omitempty"`
	IsError   bool                  `json:"is_error,omitempty"`
}

type anthropicImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

type anthropicTool struct {
	Type        string          `json:"type,omitempty"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

type anthropicToolChoice struct {
	Type                   string `json:"type"`
	Name                   string `json:"name,omitempty"`
	DisableParallelToolUse *bool  `json:"disable_parallel_tool_use,omitempty"`
}

type anthropicThinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

type anthropicOutputConfig struct {
	Format *anthropicOutputFormat `json:"format,omitempty"`
	Effort string                 `json:"effort,omitempty"`
}

type anthropicOutputFormat struct {
	Type   string          `json:"type"`
	Schema json.RawMessage `json:"schema,omitempty"`
}

type anthropicMetadata struct {
	UserID string `json:"user_id,omitempty"`
}

type anthropicResponse struct {
	ID           string                  `json:"id"`
	Type         string                  `json:"type"`
	Role         string                  `json:"role"`
	Model        string                  `json:"model"`
	Content      []anthropicContentBlock `json:"content"`
	StopReason   string                  `json:"stop_reason"`
	StopSequence *string                 `json:"stop_sequence"`
	Usage        anthropicUsage          `json:"usage"`
}

type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
}

// openAIToAnthropicRequest translates an OpenAI /v1/chat/completions payload into
// an Anthropic /v1/messages payload. opts carries the target model's declared
// thinking levels and the adjustment hook (see RequestOptions); nil uses defaults.
func openAIToAnthropicRequest(body []byte, upstreamModel string, opts *RequestOptions) ([]byte, error) {
	opts = opts.orEmpty()
	var in openAIRequest
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("decode openai request: %w", err)
	}

	maxTokens := parseTolerantPositiveInt(in.MaxCompletionTokens)
	if maxTokens <= 0 {
		maxTokens = parseTolerantPositiveInt(in.MaxTokens)
	}
	explicitMaxTokens := maxTokens > 0
	if !explicitMaxTokens {
		maxTokens = defaultAnthropicMaxTokens
	}

	var systemBlocks []anthropicContentBlock
	outMsgs := make([]anthropicMessageOut, 0, len(in.Messages))

	appendRoleBlocks := func(role string, blocks []anthropicContentBlock) {
		if len(blocks) == 0 {
			return
		}
		if n := len(outMsgs); n > 0 && outMsgs[n-1].Role == role {
			existing := outMsgs[n-1].Content.([]anthropicContentBlock)
			outMsgs[n-1].Content = append(existing, blocks...)
			return
		}
		outMsgs = append(outMsgs, anthropicMessageOut{
			Role:    role,
			Content: blocks,
		})
	}

	synthToolCounter := 0
	// Legacy function_call messages carry no ID; their `function` results refer to them
	// by name. Pair each result with the oldest unanswered call of that name.
	legacyCallIDs := map[string][]string{}
	for _, msg := range in.Messages {
		switch msg.Role {
		case "system", "developer":
			text := extractOpenAITextContent(msg.Content)
			if text != "" {
				systemBlocks = append(systemBlocks, anthropicContentBlock{
					Type: "text",
					Text: text,
				})
			}

		case "user":
			blocks, err := openAIContentToAnthropicBlocks(msg.Content)
			if err != nil {
				return nil, fmt.Errorf("translate user message content: %w", err)
			}
			// Empty messages carry nothing and Anthropic rejects empty text blocks, so
			// they are dropped (appendRoleBlocks ignores an empty block list).
			appendRoleBlocks("user", blocks)

		case "assistant":
			var blocks []anthropicContentBlock
			textBlocks, err := openAIContentToAnthropicBlocks(msg.Content)
			if err != nil {
				return nil, fmt.Errorf("translate assistant message content: %w", err)
			}
			blocks = append(blocks, textBlocks...)
			// Note: unsigned reasoning_content from OpenAI history is intentionally omitted
			// because Anthropic rejects `thinking` blocks that lack a valid cryptographic signature.
			for _, tc := range msg.ToolCalls {
				id := tc.ID
				if id == "" {
					synthToolCounter++
					id = fmt.Sprintf("toolu_marv_%d", synthToolCounter)
				}
				blocks = append(blocks, anthropicContentBlock{
					Type:  "tool_use",
					ID:    SanitizeToolID(id),
					Name:  tc.Function.Name,
					Input: parseJSONObjectOrWrap(tc.Function.Arguments),
				})
			}
			if len(msg.ToolCalls) == 0 && msg.FunctionCall != nil && msg.FunctionCall.Name != "" {
				synthToolCounter++
				id := fmt.Sprintf("toolu_marv_%d", synthToolCounter)
				legacyCallIDs[msg.FunctionCall.Name] = append(legacyCallIDs[msg.FunctionCall.Name], id)
				blocks = append(blocks, anthropicContentBlock{
					Type:  "tool_use",
					ID:    id,
					Name:  msg.FunctionCall.Name,
					Input: parseJSONObjectOrWrap(msg.FunctionCall.Arguments),
				})
			}
			appendRoleBlocks("assistant", blocks)

		case "tool", "function":
			toolID := msg.ToolCallID
			if toolID == "" && msg.Role == "function" {
				if ids := legacyCallIDs[msg.Name]; len(ids) > 0 {
					toolID = ids[0]
					legacyCallIDs[msg.Name] = ids[1:]
				}
			}
			if toolID == "" {
				toolID = msg.Name
			}
			if toolID == "" {
				synthToolCounter++
				toolID = fmt.Sprintf("toolu_marv_%d", synthToolCounter)
			}
			toolID = SanitizeToolID(toolID)
			resultContent, err := openAIToolResultToAnthropicContent(msg.Content)
			if err != nil {
				return nil, fmt.Errorf("translate tool result content: %w", err)
			}
			appendRoleBlocks("user", []anthropicContentBlock{{
				Type:      "tool_result",
				ToolUseID: toolID,
				Content:   resultContent,
			}})
		}
	}

	if len(outMsgs) == 0 {
		// Anthropic rejects an empty messages array; a target that speaks the client's
		// dialect may still accept the request, so let the proxy try the next candidate.
		return nil, untranslatable("no non-empty messages to send")
	}

	// Build output struct using a serializable mirror for Messages.
	out := struct {
		Model         string                 `json:"model"`
		MaxTokens     int                    `json:"max_tokens"`
		System        any                    `json:"system,omitempty"`
		Messages      []anthropicMessageOut  `json:"messages"`
		Temperature   *float64               `json:"temperature,omitempty"`
		TopP          *float64               `json:"top_p,omitempty"`
		StopSequences []string               `json:"stop_sequences,omitempty"`
		Stream        bool                   `json:"stream,omitempty"`
		Tools         []anthropicTool        `json:"tools,omitempty"`
		ToolChoice    *anthropicToolChoice   `json:"tool_choice,omitempty"`
		Thinking      *anthropicThinking     `json:"thinking,omitempty"`
		OutputConfig  *anthropicOutputConfig `json:"output_config,omitempty"`
		Metadata      *anthropicMetadata     `json:"metadata,omitempty"`
	}{
		Model:       upstreamModel,
		MaxTokens:   maxTokens,
		Messages:    outMsgs,
		Temperature: in.Temperature,
		TopP:        in.TopP,
		Stream:      in.Stream,
	}

	// OpenAI's temperature range is 0-2, Anthropic's 0-1.
	if out.Temperature != nil && *out.Temperature > 1 {
		one := 1.0
		out.Temperature = &one
	}
	// Claude Opus 4.7 and later reject any non-default sampling parameter (and
	// temperature together with top_p) on every request. A declared sampling_params
	// overrides the model-name rule.
	if opts.dropsSamplingParams(upstreamModel) {
		out.Temperature = nil
		out.TopP = nil
	}

	// response_format json_object has no Anthropic equivalent (structured outputs need a
	// schema); OpenAI's own contract also relies on the prompt asking for JSON, so say so.
	if isJSONObjectResponseFormat(in.ResponseFormat) {
		systemBlocks = append(systemBlocks, anthropicContentBlock{
			Type: "text",
			Text: "Respond with a single valid JSON object and no other text.",
		})
	}

	if len(systemBlocks) > 0 {
		out.System = systemBlocks
	}
	if stops := parseOpenAIStop(in.Stop); len(stops) > 0 {
		out.StopSequences = stops
	}
	if in.User != "" {
		out.Metadata = &anthropicMetadata{UserID: in.User}
	}

	// Tools (plus legacy `functions` when no `tools` were given).
	toolDefs := make([]openAIFunction, 0, len(in.Tools))
	for _, t := range in.Tools {
		if t.Type != "" && t.Type != "function" {
			continue
		}
		toolDefs = append(toolDefs, t.Function)
	}
	toolChoiceRaw := in.ToolChoice
	if len(in.Tools) == 0 && len(in.Functions) > 0 {
		toolDefs = append(toolDefs, in.Functions...)
		if len(bytes.TrimSpace(toolChoiceRaw)) == 0 {
			toolChoiceRaw = in.FunctionCall
		}
	}
	toolNames := map[string]bool{}
	for _, f := range toolDefs {
		if f.Name == "" {
			continue
		}
		schema := normalizeJSONObject(f.Parameters, `{"type":"object","properties":{}}`)
		out.Tools = append(out.Tools, anthropicTool{
			Name:        f.Name,
			Description: f.Description,
			InputSchema: schema,
			Strict:      f.Strict,
		})
		toolNames[f.Name] = true
	}

	// Tool choice + parallel_tool_calls. A tool_choice without tools is rejected upstream,
	// and a named choice must refer to a tool that survived translation.
	if len(out.Tools) > 0 {
		out.ToolChoice = translateOpenAIToolChoice(toolChoiceRaw, in.ParallelToolCalls, true)
		if out.ToolChoice != nil && out.ToolChoice.Type == "tool" && !toolNames[out.ToolChoice.Name] {
			return nil, untranslatable("tool_choice names a tool that is not among the translatable tools")
		}
	} else if tc := translateOpenAIToolChoice(toolChoiceRaw, nil, false); tc != nil && tc.Type == "tool" {
		return nil, untranslatable("tool_choice names a tool but no translatable tools were given")
	}

	// Reasoning / extended thinking
	effort := strings.ToLower(strings.TrimSpace(in.ReasoningEffort))
	explicitBudget := 0
	if in.Reasoning != nil {
		if effort == "" {
			effort = strings.ToLower(strings.TrimSpace(in.Reasoning.Effort))
		}
		explicitBudget = in.Reasoning.MaxTokens
	}
	// A declared thinking_form overrides the model-name rule; "none" sends no thinking
	// configuration at all.
	thinkingForm := opts.thinkingFormFor(upstreamModel)
	if budget := thinkingBudgetForEffort(effort, explicitBudget); budget > 0 && thinkingForm != thinkingFormNone {
		if thinkingForm == thinkingFormAdaptive {
			// Claude 4.6+ takes adaptive thinking steered by output_config.effort; manual
			// budgets are deprecated on 4.6 and a 400 on 4.7 and later. Adaptive mode allows
			// forced tool use and assistant turns without a leading thinking block.
			if !explicitMaxTokens && out.MaxTokens <= budget {
				out.MaxTokens = budget + defaultAnthropicMaxTokens
			}
			out.Thinking = &anthropicThinking{Type: "adaptive"}
			out.OutputConfig = &anthropicOutputConfig{Effort: adaptiveEffortForBudget(effort, budget, opts)}
			out.Temperature = nil
			out.TopP = nil
		} else if !forcesToolUse(out.ToolChoice) && !continuesAssistantTurn(outMsgs) {
			// Manual mode rejects forced tool use, and requires the final assistant turn of
			// a tool loop (or a prefill) to start with a signed thinking block, which history
			// translated from OpenAI never has. Such requests go out without thinking.
			if !explicitMaxTokens {
				if out.MaxTokens <= budget {
					out.MaxTokens = budget + defaultAnthropicMaxTokens
				}
			} else if out.MaxTokens <= budget {
				// Anthropic requires max_tokens > thinking.budget_tokens and budget_tokens >= 1024.
				if out.MaxTokens > 1024 {
					budget = out.MaxTokens - 1
				} else {
					budget = 0
				}
			}
			if budget >= 1024 {
				out.Thinking = &anthropicThinking{
					Type:         "enabled",
					BudgetTokens: budget,
				}
				// Anthropic rejects temperature != 1 (and certain top_p values) when thinking is enabled.
				out.Temperature = nil
				out.TopP = nil
			}
		}
	}

	// Structured outputs: response_format.type == "json_schema" -> output_config.format
	if len(in.ResponseFormat) > 0 && string(bytes.TrimSpace(in.ResponseFormat)) != "null" {
		var rf struct {
			Type       string `json:"type"`
			JSONSchema *struct {
				Schema json.RawMessage `json:"schema"`
			} `json:"json_schema"`
		}
		if json.Unmarshal(in.ResponseFormat, &rf) == nil && rf.Type == "json_schema" && rf.JSONSchema != nil && len(bytes.TrimSpace(rf.JSONSchema.Schema)) > 0 {
			if out.OutputConfig == nil {
				out.OutputConfig = &anthropicOutputConfig{}
			}
			out.OutputConfig.Format = &anthropicOutputFormat{
				Type:   "json_schema",
				Schema: rf.JSONSchema.Schema,
			}
		}
	}

	return marshalNoEscapeHTML(out)
}

// anthropicToOpenAIResponse translates a non-streaming Anthropic /v1/messages response
// into an OpenAI /v1/chat/completions response.
func anthropicToOpenAIResponse(body []byte, responseModel string) ([]byte, error) {
	var in anthropicResponse
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("decode anthropic response: %w", err)
	}
	if in.Type != "message" {
		return nil, fmt.Errorf("%w: anthropic body has type %q, want \"message\"", ErrMalformedResponse, in.Type)
	}

	id := in.ID
	if id == "" {
		id = "chatcmpl-marv"
	}
	model := responseModel
	if model == "" {
		model = in.Model
	}

	var textParts []string
	var thinkingParts []string
	var toolCalls []openAIToolCall

	for _, b := range in.Content {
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
			if trimmed := bytes.TrimSpace(b.Input); len(trimmed) > 0 && string(trimmed) != "null" {
				var buf bytes.Buffer
				if json.Compact(&buf, trimmed) == nil {
					args = buf.String()
				} else {
					args = string(trimmed)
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

	var contentPtr *string
	joinedText := strings.Join(textParts, "")
	if joinedText != "" || len(toolCalls) == 0 {
		contentPtr = &joinedText
	}

	promptTokens := in.Usage.InputTokens + in.Usage.CacheCreationInputTokens + in.Usage.CacheReadInputTokens
	usage := &openAIUsage{
		PromptTokens:     promptTokens,
		CompletionTokens: in.Usage.OutputTokens,
		TotalTokens:      promptTokens + in.Usage.OutputTokens,
	}
	if in.Usage.CacheReadInputTokens > 0 {
		usage.PromptTokensDetails = &openAIPromptTokensDetails{
			CachedTokens: in.Usage.CacheReadInputTokens,
		}
	}

	out := openAIResponse{
		ID:      id,
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   model,
		Choices: []openAIChoice{{
			Index: 0,
			Message: openAIResponseMsg{
				Role:             "assistant",
				Content:          contentPtr,
				ReasoningContent: strings.Join(thinkingParts, ""),
				ToolCalls:        toolCalls,
			},
			FinishReason: mapAnthropicStopReasonToOpenAI(in.StopReason, len(toolCalls) > 0),
		}},
		Usage: usage,
	}

	return marshalNoEscapeHTML(out)
}

func mapAnthropicStopReasonToOpenAI(stopReason string, hasToolCalls bool) string {
	switch stopReason {
	case "end_turn", "stop_sequence", "pause_turn":
		if hasToolCalls {
			return "tool_calls"
		}
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	default:
		if hasToolCalls {
			return "tool_calls"
		}
		return "stop"
	}
}

func openAIContentToAnthropicBlocks(raw json.RawMessage) ([]anthropicContentBlock, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, err
		}
		if s == "" {
			return nil, nil
		}
		return []anthropicContentBlock{{Type: "text", Text: s}}, nil
	}
	if trimmed[0] == '[' {
		var parts []openAIContentPart
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return nil, err
		}
		var out []anthropicContentBlock
		for _, p := range parts {
			switch p.Type {
			case "text", "input_text", "refusal":
				text := p.Text
				if p.Type == "refusal" {
					text = p.Refusal
				}
				// Anthropic rejects empty text blocks (and `text` is required).
				if text != "" {
					out = append(out, anthropicContentBlock{Type: "text", Text: text})
				}
			case "image_url":
				if p.ImageURL == nil || p.ImageURL.URL == "" {
					continue
				}
				src := parseImageURLToAnthropicSource(p.ImageURL.URL)
				if src == nil {
					return nil, untranslatable("image_url data URL is not base64-encoded")
				}
				out = append(out, anthropicContentBlock{Type: "image", Source: src})
			default:
				return nil, untranslatable("content part type %s has no Anthropic equivalent", featureName(p.Type))
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("unexpected content JSON shape")
}

func openAIToolResultToAnthropicContent(raw json.RawMessage) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s, nil
		}
	}
	if trimmed[0] == '[' {
		blocks, err := openAIContentToAnthropicBlocks(trimmed)
		if errors.Is(err, ErrUntranslatable) {
			return nil, err
		}
		if err == nil {
			if len(blocks) == 0 {
				return "", nil
			}
			return blocks, nil
		}
	}
	return string(trimmed), nil
}

func extractOpenAITextContent(raw json.RawMessage) string {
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
		var parts []openAIContentPart
		if json.Unmarshal(trimmed, &parts) == nil {
			var sb strings.Builder
			for _, p := range parts {
				if p.Text != "" {
					if sb.Len() > 0 {
						sb.WriteString("\n")
					}
					sb.WriteString(p.Text)
				}
			}
			return sb.String()
		}
	}
	return ""
}

func parseImageURLToAnthropicSource(rawURL string) *anthropicImageSource {
	if strings.HasPrefix(rawURL, "data:") {
		// Format: data:<media_type>[;...];base64,<payload>
		comma := strings.IndexByte(rawURL, ',')
		if comma < 0 {
			return nil
		}
		meta := rawURL[len("data:"):comma]
		data := rawURL[comma+1:]
		if !strings.Contains(strings.ToLower(meta), ";base64") {
			return nil
		}
		mediaType := meta
		if semi := strings.IndexByte(meta, ';'); semi >= 0 {
			mediaType = meta[:semi]
		}
		if mediaType == "" {
			mediaType = "image/png"
		}
		return &anthropicImageSource{
			Type:      "base64",
			MediaType: mediaType,
			Data:      data,
		}
	}
	return &anthropicImageSource{
		Type: "url",
		URL:  rawURL,
	}
}

func parseOpenAIStop(raw json.RawMessage) []string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil && s != "" {
			return []string{s}
		}
		return nil
	}
	if trimmed[0] == '[' {
		var ss []string
		if json.Unmarshal(trimmed, &ss) == nil {
			var out []string
			for _, s := range ss {
				if s != "" {
					out = append(out, s)
				}
			}
			return out
		}
	}
	return nil
}

func translateOpenAIToolChoice(raw json.RawMessage, parallel *bool, hasTools bool) *anthropicToolChoice {
	trimmed := bytes.TrimSpace(raw)
	var tc *anthropicToolChoice
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if trimmed[0] == '"' {
			var s string
			if json.Unmarshal(trimmed, &s) == nil {
				switch s {
				case "auto":
					tc = &anthropicToolChoice{Type: "auto"}
				case "required":
					tc = &anthropicToolChoice{Type: "any"}
				case "none":
					tc = &anthropicToolChoice{Type: "none"}
				}
			}
		} else if trimmed[0] == '{' {
			var obj struct {
				Type     string `json:"type"`
				Function *struct {
					Name string `json:"name"`
				} `json:"function"`
				Name string `json:"name"`
			}
			if json.Unmarshal(trimmed, &obj) == nil {
				name := obj.Name
				if obj.Function != nil && obj.Function.Name != "" {
					name = obj.Function.Name
				}
				if name != "" {
					tc = &anthropicToolChoice{Type: "tool", Name: name}
				}
			}
		}
	}

	if parallel != nil && !*parallel && hasTools {
		if tc == nil {
			tc = &anthropicToolChoice{Type: "auto"}
		}
		if tc.Type != "none" {
			disable := true
			tc.DisableParallelToolUse = &disable
		}
	}
	return tc
}

func thinkingBudgetForEffort(effort string, explicitBudget int) int {
	if explicitBudget > 0 {
		if explicitBudget < 1024 {
			return 1024
		}
		return explicitBudget
	}
	switch effort {
	case "minimal", "low":
		return 1024
	case "medium":
		return 4096
	case "high":
		return 16384
	case "xhigh", "max":
		return 32768
	default: // "", "none", unknown
		return 0
	}
}

// adaptiveEffortForBudget picks an Anthropic output_config.effort for an OpenAI
// reasoning effort (or, with only reasoning.max_tokens given, for its budget).
// The candidate level is derived first — the request's explicit effort when it
// names an active thinking level, otherwise the budget ladder — and then always
// runs through the mismatch policy against the target's supported set (its
// thinking_levels, or {low, medium, high} when undeclared): nearest supported,
// ties up. So a budget-only request on a {medium, xhigh} model yields xhigh,
// not an unsupported high, and effort "none" falls back to the budget ladder
// rather than emitting effort "none" beside adaptive thinking.
func adaptiveEffortForBudget(effort string, budget int, opts *RequestOptions) string {
	candidate := ""
	if thinking.IsValid(effort) && effort != "none" {
		candidate = effort
	}
	if candidate == "" {
		switch {
		case budget <= 2048:
			candidate = "low"
		case budget <= 8192:
			candidate = "medium"
		default:
			candidate = "high"
		}
	}
	return mapThinkingLevel(opts, candidate, defaultAdaptiveThinkingLevels)
}

// claudeVersionRe finds a Claude family and version in a model ID across naming schemes
// (claude-opus-4-6, anthropic.claude-sonnet-4-6-v1:0, claude-opus-4-6@20260101, ...).
// Date suffixes such as claude-3-7-sonnet-20250219 do not match.
var claudeVersionRe = regexp.MustCompile(`(?i)(opus|sonnet|haiku)-(\d{1,2})(?:[-.](\d{1,2}))?(?:[^0-9]|$)`)

// claudeVersion returns the family and version found in model, or ok=false.
func claudeVersion(model string) (family string, major, minor int, ok bool) {
	m := claudeVersionRe.FindStringSubmatch(model)
	if m == nil {
		return "", 0, 0, false
	}
	major, _ = strconv.Atoi(m[2])
	if m[3] != "" {
		minor, _ = strconv.Atoi(m[3])
	}
	return strings.ToLower(m[1]), major, minor, true
}

func isFableOrMythos(model string) bool {
	l := strings.ToLower(model)
	return strings.Contains(l, "fable") || strings.Contains(l, "mythos")
}

// usesAdaptiveThinking reports whether model takes thinking {type: adaptive} rather than
// a manual budget: Claude 4.6 and later, and the Fable and Mythos lines. Unrecognised
// models (including non-Claude Anthropic-compatible servers) keep the manual form.
func usesAdaptiveThinking(model string) bool {
	if isFableOrMythos(model) {
		return true
	}
	_, major, minor, ok := claudeVersion(model)
	return ok && (major > 4 || (major == 4 && minor >= 6))
}

// rejectsSamplingParams reports whether model returns 400 for non-default temperature or
// top_p on every request: Claude Opus 4.7 and later, every Claude 5 model, Fable, Mythos.
func rejectsSamplingParams(model string) bool {
	if isFableOrMythos(model) {
		return true
	}
	_, major, minor, ok := claudeVersion(model)
	return ok && (major > 4 || (major == 4 && minor >= 7))
}

func forcesToolUse(tc *anthropicToolChoice) bool {
	return tc != nil && (tc.Type == "any" || tc.Type == "tool")
}

// continuesAssistantTurn reports whether the request continues an assistant turn: the
// last message is an assistant prefill, or a user message carrying tool results.
func continuesAssistantTurn(msgs []anthropicMessageOut) bool {
	if len(msgs) == 0 {
		return false
	}
	last := msgs[len(msgs)-1]
	if last.Role == "assistant" {
		return true
	}
	blocks, _ := last.Content.([]anthropicContentBlock)
	for _, b := range blocks {
		if b.Type == "tool_result" {
			return true
		}
	}
	return false
}

func isJSONObjectResponseFormat(raw json.RawMessage) bool {
	var rf struct {
		Type string `json:"type"`
	}
	return len(bytes.TrimSpace(raw)) > 0 && json.Unmarshal(raw, &rf) == nil && rf.Type == "json_object"
}

// SanitizeToolID maps a tool call ID onto Anthropic's ^[a-zA-Z0-9_-]+$ alphabet.
// Valid IDs are returned unchanged; others have each invalid byte replaced by '_' and a
// hash of the original appended, so the mapping is deterministic (the same on a tool_use
// and on the tool_result that answers it) and distinct inputs stay distinct.
func SanitizeToolID(id string) string {
	valid := id != ""
	for i := 0; i < len(id) && valid; i++ {
		valid = isToolIDByte(id[i])
	}
	if valid || id == "" {
		return id
	}
	var b strings.Builder
	for i := 0; i < len(id); i++ {
		if isToolIDByte(id[i]) {
			b.WriteByte(id[i])
		} else {
			b.WriteByte('_')
		}
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	fmt.Fprintf(&b, "_%08x", h.Sum32())
	return b.String()
}

func isToolIDByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
}

func parseTolerantPositiveInt(raw json.RawMessage) int {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0
	}
	var i int
	if json.Unmarshal(trimmed, &i) == nil && i > 0 {
		return i
	}
	var f float64
	if json.Unmarshal(trimmed, &f) == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 1 {
		return int(f)
	}
	return 0
}

func parseJSONObjectOrWrap(s string) json.RawMessage {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return json.RawMessage(`{}`)
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(trimmed), &obj) == nil && obj != nil {
		// Compact to ensure clean JSON without arbitrary whitespace.
		var buf bytes.Buffer
		if json.Compact(&buf, []byte(trimmed)) == nil {
			return json.RawMessage(buf.Bytes())
		}
		return json.RawMessage(trimmed)
	}
	wrapped, _ := marshalNoEscapeHTML(map[string]string{"_raw": s})
	return json.RawMessage(wrapped)
}

func normalizeJSONObject(raw json.RawMessage, fallback string) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '{' {
		return json.RawMessage(fallback)
	}
	return trimmed
}

func marshalNoEscapeHTML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
