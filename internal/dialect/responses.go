package dialect

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/mwpastore/marv/internal/thinking"
)

// The OpenAI Responses API (POST /v1/responses) is a different request and response
// shape from Chat Completions, served by the same "openai" provider dialect. marv
// translates a Responses request by way of Chat Completions:
//
//	Responses request -> Chat Completions request [-> Anthropic Messages request]
//	Responses answer  <- Chat Completions answer  [<- Anthropic Messages answer]
//
// so one translator serves both an OpenAI-compatible server that implements only
// /v1/chat/completions and, composed with the Chat Completions <-> Anthropic
// translators, an Anthropic provider.
//
// What cannot be translated is refused as ErrUntranslatable rather than dropped: state
// held by the upstream that created it (previous_response_id, conversation,
// item_reference), background mode, stored prompt templates, an explicit store: true,
// built-in tools (every tool type but "function"), and files and images passed by ID.
// A translated response is never stored: it reports store: false and its ID cannot be
// used as a later previous_response_id. A request that leaves `store` out is still
// translated, since clients that never use stored state leave it out too.

// CanTranslateResponses reports whether a Responses API request can be translated
// for an upstream speaking upstreamDialect (as Chat Completions for OpenAI).
func CanTranslateResponses(upstreamDialect string) bool {
	return upstreamDialect == OpenAI || upstreamDialect == Anthropic
}

// ResponsesTranslation carries what one translated Responses API request needs to turn
// the upstream's answer back into Responses API form: the upstream dialect and the
// request fields a Response object echoes.
type ResponsesTranslation struct {
	upstreamDialect string
	echo            responsesEcho
}

// responsesEcho holds the request fields a Response object repeats back.
type responsesEcho struct {
	Instructions      json.RawMessage
	MaxOutputTokens   json.RawMessage
	Temperature       *float64
	TopP              *float64
	Tools             json.RawMessage
	ToolChoice        json.RawMessage
	ParallelToolCalls *bool
	Text              json.RawMessage
	ReasoningEffort   string
	Metadata          json.RawMessage
	User              string
}

type responsesRequest struct {
	Input              json.RawMessage   `json:"input"`
	Instructions       json.RawMessage   `json:"instructions"`
	MaxOutputTokens    json.RawMessage   `json:"max_output_tokens"`
	Temperature        *float64          `json:"temperature"`
	TopP               *float64          `json:"top_p"`
	Stream             bool              `json:"stream"`
	Tools              []json.RawMessage `json:"tools"`
	ToolChoice         json.RawMessage   `json:"tool_choice"`
	ParallelToolCalls  *bool             `json:"parallel_tool_calls"`
	Text               json.RawMessage   `json:"text"`
	Reasoning          json.RawMessage   `json:"reasoning"`
	Metadata           json.RawMessage   `json:"metadata"`
	User               string            `json:"user"`
	PromptCacheKey     string            `json:"prompt_cache_key"`
	PreviousResponseID json.RawMessage   `json:"previous_response_id"`
	Conversation       json.RawMessage   `json:"conversation"`
	Prompt             json.RawMessage   `json:"prompt"`
	Background         json.RawMessage   `json:"background"`
	Store              json.RawMessage   `json:"store"`
}

type responsesInputItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

type responsesContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Refusal  string `json:"refusal"`
	ImageURL string `json:"image_url"`
	Detail   string `json:"detail"`
	FileID   string `json:"file_id"`
}

type responsesTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      *bool           `json:"strict"`
}

// chatMessage is one Chat Completions request message being built.
type chatMessage struct {
	Role       string           `json:"role"`
	Content    any              `json:"content,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
}

// TranslateResponsesRequest translates a Responses API request body into a request
// for upstreamDialect: a Chat Completions request for OpenAI, an Anthropic Messages
// request for Anthropic. opts supplies the target model's declared thinking levels and
// request forms; nil uses defaults. The returned ResponsesTranslation turns the
// upstream's answer back into Responses API form.
func TranslateResponsesRequest(body []byte, upstreamDialect, upstreamModel string, opts *RequestOptions) (*ResponsesTranslation, []byte, error) {
	if !CanTranslateResponses(upstreamDialect) {
		return nil, nil, fmt.Errorf("unsupported request translation %q -> %q", Responses, upstreamDialect)
	}
	opts = opts.orEmpty()
	var in responsesRequest
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, nil, fmt.Errorf("decode responses request: %w", err)
	}

	for _, f := range []struct {
		name string
		raw  json.RawMessage
	}{
		{"previous_response_id", in.PreviousResponseID},
		{"conversation", in.Conversation},
		{"prompt", in.Prompt},
	} {
		if isSetJSON(f.raw) {
			return nil, nil, untranslatable("%s refers to state or a template held by an OpenAI Responses API server", f.name)
		}
	}
	if jsonIsTrue(in.Background) {
		return nil, nil, untranslatable("background mode needs an OpenAI Responses API server")
	}
	if jsonIsTrue(in.Store) {
		return nil, nil, untranslatable("store: true needs an OpenAI Responses API server to keep the response")
	}

	var msgs []chatMessage
	if isSetJSON(in.Instructions) {
		var instructions string
		if err := json.Unmarshal(in.Instructions, &instructions); err != nil {
			return nil, nil, untranslatable("instructions must be a string")
		}
		if instructions != "" {
			msgs = append(msgs, chatMessage{Role: "system", Content: instructions})
		}
	}
	inputMsgs, err := responsesInputToChatMessages(in.Input)
	if err != nil {
		return nil, nil, err
	}
	if len(inputMsgs) == 0 {
		// Instructions alone are not a conversation: a chat upstream needs a turn to answer.
		return nil, nil, untranslatable("no input to send")
	}
	msgs = append(msgs, inputMsgs...)

	out := map[string]any{
		"model":    upstreamModel,
		"messages": msgs,
	}
	if maxOut := parseTolerantPositiveInt(in.MaxOutputTokens); maxOut > 0 {
		// The Anthropic translator reads either field; an OpenAI upstream takes the one
		// its model declares or is known by name to need.
		if upstreamDialect == Anthropic || opts.takesMaxCompletionTokens(upstreamModel) {
			out["max_completion_tokens"] = maxOut
		} else {
			out["max_tokens"] = maxOut
		}
	}
	// Toward Anthropic the Chat Completions translator applies the sampling rule.
	if upstreamDialect == Anthropic || opts.SamplingParams == nil || *opts.SamplingParams {
		if in.Temperature != nil {
			out["temperature"] = *in.Temperature
		}
		if in.TopP != nil {
			out["top_p"] = *in.TopP
		}
	}
	if in.Stream {
		out["stream"] = true
		out["stream_options"] = map[string]any{"include_usage": true}
	}
	if in.User != "" {
		out["user"] = in.User
	}
	if in.PromptCacheKey != "" && upstreamDialect == OpenAI {
		out["prompt_cache_key"] = in.PromptCacheKey
	}

	toolNames := map[string]bool{}
	var tools []openAITool
	for _, raw := range in.Tools {
		var t responsesTool
		if err := json.Unmarshal(raw, &t); err != nil {
			return nil, nil, fmt.Errorf("decode responses tool: %w", err)
		}
		if t.Type != "function" {
			return nil, nil, untranslatable("tool type %s needs an OpenAI Responses API server", featureName(t.Type))
		}
		tools = append(tools, openAITool{Type: "function", Function: openAIFunction{
			Name:        t.Name,
			Description: t.Description,
			Parameters:  t.Parameters,
			Strict:      t.Strict,
		}})
		toolNames[t.Name] = true
	}
	choice, allowed, err := responsesToolChoiceToChat(in.ToolChoice, toolNames)
	if err != nil {
		return nil, nil, err
	}
	if allowed != nil {
		// tool_choice allowed_tools limits this turn to a subset of the declared tools.
		// Chat Completions has no such choice, so only the allowed tools are sent.
		kept := tools[:0:0]
		for _, t := range tools {
			if allowed[t.Function.Name] {
				kept = append(kept, t)
			}
		}
		tools = kept
	}
	if len(tools) > 0 {
		out["tools"] = tools
		if in.ParallelToolCalls != nil {
			out["parallel_tool_calls"] = *in.ParallelToolCalls
		}
		if choice != nil {
			out["tool_choice"] = choice
		}
	}

	format, err := responsesTextFormatToChat(in.Text)
	if err != nil {
		return nil, nil, err
	}
	if format != nil {
		out["response_format"] = format
	}

	effort := responsesReasoningEffort(in.Reasoning)
	if effort != "" {
		sent := effort
		// Toward Anthropic the Chat Completions translator maps the level. An OpenAI
		// upstream takes the same vocabulary, so the level is only mapped when the model
		// declares the set it accepts; "none" is never a mapping source.
		if upstreamDialect == OpenAI && len(opts.ThinkingLevels) > 0 && effort != "none" && thinking.IsValid(effort) {
			sent = mapThinkingLevel(opts, effort, opts.ThinkingLevels)
		}
		out["reasoning_effort"] = sent
	}

	chatBody, err := marshalNoEscapeHTML(out)
	if err != nil {
		return nil, nil, err
	}
	upstreamBody := chatBody
	if upstreamDialect == Anthropic {
		upstreamBody, err = openAIToAnthropicRequest(chatBody, upstreamModel, opts)
		if err != nil {
			return nil, nil, err
		}
	}

	tr := &ResponsesTranslation{
		upstreamDialect: upstreamDialect,
		echo: responsesEcho{
			Instructions:      in.Instructions,
			MaxOutputTokens:   in.MaxOutputTokens,
			Temperature:       in.Temperature,
			TopP:              in.TopP,
			ToolChoice:        in.ToolChoice,
			ParallelToolCalls: in.ParallelToolCalls,
			Text:              in.Text,
			ReasoningEffort:   effort,
			Metadata:          in.Metadata,
			User:              in.User,
		},
	}
	if len(in.Tools) > 0 {
		tr.echo.Tools, _ = json.Marshal(in.Tools)
	}
	return tr, upstreamBody, nil
}

// responsesInputToChatMessages turns `input` (a string or a list of input items) into
// Chat Completions messages. Function calls attach to the assistant message they
// follow, so one assistant turn carries its text and all of its tool calls.
func responsesInputToChatMessages(raw json.RawMessage) ([]chatMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, fmt.Errorf("decode responses input: %w", err)
		}
		if s == "" {
			return nil, nil
		}
		return []chatMessage{{Role: "user", Content: s}}, nil
	}
	var items []responsesInputItem
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, fmt.Errorf("decode responses input: %w", err)
	}

	var msgs []chatMessage
	synthCalls := 0
	for _, item := range items {
		typ := item.Type
		if typ == "" && item.Role != "" {
			typ = "message"
		}
		switch typ {
		case "message":
			msg, ok, err := responsesMessageToChat(item)
			if err != nil {
				return nil, err
			}
			if ok {
				msgs = append(msgs, msg)
			}
		case "function_call":
			id := item.CallID
			if id == "" {
				synthCalls++
				id = fmt.Sprintf("call_marv_%d", synthCalls)
			}
			call := openAIToolCall{ID: id, Type: "function", Function: openAIFunctionCall{Name: item.Name, Arguments: item.Arguments}}
			if n := len(msgs); n > 0 && msgs[n-1].Role == "assistant" {
				msgs[n-1].ToolCalls = append(msgs[n-1].ToolCalls, call)
			} else {
				msgs = append(msgs, chatMessage{Role: "assistant", ToolCalls: []openAIToolCall{call}})
			}
		case "function_call_output":
			text, err := responsesToolOutputText(item.Output)
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, chatMessage{Role: "tool", ToolCallID: item.CallID, Content: text})
		case "reasoning":
			// Reasoning items belong to the model that wrote them (their content is
			// encrypted to it), so they cannot be replayed to a different upstream.
		case "item_reference":
			return nil, untranslatable("item_reference refers to state held by an OpenAI Responses API server")
		default:
			return nil, untranslatable("input item type %s needs an OpenAI Responses API server", featureName(typ))
		}
	}
	return msgs, nil
}

// responsesMessageToChat translates one message input item. ok is false for a message
// with nothing in it.
func responsesMessageToChat(item responsesInputItem) (chatMessage, bool, error) {
	role := item.Role
	switch role {
	case "user", "assistant", "system":
	case "developer":
		// The same instruction channel under the name OpenAI's newer models use; "system"
		// is the spelling every Chat Completions server and the Anthropic translator know.
		role = "system"
	default:
		return chatMessage{}, false, untranslatable("message role %s is not supported", featureName(role))
	}

	trimmed := bytes.TrimSpace(item.Content)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return chatMessage{}, false, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return chatMessage{}, false, fmt.Errorf("decode responses message content: %w", err)
		}
		return chatMessage{Role: role, Content: s}, s != "", nil
	}
	var parts []responsesContentPart
	if err := json.Unmarshal(trimmed, &parts); err != nil {
		return chatMessage{}, false, fmt.Errorf("decode responses message content: %w", err)
	}

	var texts []string
	var chatParts []openAIContentPart
	hasImage := false
	for _, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text":
			if p.Text == "" {
				continue
			}
			texts = append(texts, p.Text)
			chatParts = append(chatParts, openAIContentPart{Type: "text", Text: p.Text})
		case "refusal":
			if p.Refusal == "" {
				continue
			}
			texts = append(texts, p.Refusal)
			chatParts = append(chatParts, openAIContentPart{Type: "text", Text: p.Refusal})
		case "input_image":
			if p.ImageURL == "" {
				return chatMessage{}, false, untranslatable("an image passed by file_id needs an OpenAI Responses API server")
			}
			if role != "user" {
				return chatMessage{}, false, untranslatable("images are only supported in user messages")
			}
			hasImage = true
			chatParts = append(chatParts, openAIContentPart{Type: "image_url", ImageURL: &openAIImageURL{URL: p.ImageURL, Detail: p.Detail}})
		default:
			return chatMessage{}, false, untranslatable("content part type %s needs an OpenAI Responses API server", featureName(p.Type))
		}
	}
	if len(chatParts) == 0 {
		return chatMessage{}, false, nil
	}
	// Text-only content goes out as a plain string, the form every server accepts for
	// every role; parts are only needed to carry an image.
	if !hasImage {
		return chatMessage{Role: role, Content: strings.Join(texts, "\n")}, true, nil
	}
	return chatMessage{Role: role, Content: chatParts}, true, nil
}

// responsesToolOutputText returns a function_call_output's output as text: the string
// itself, or the text parts of a content list.
func responsesToolOutputText(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", fmt.Errorf("decode function_call_output: %w", err)
		}
		return s, nil
	}
	var parts []responsesContentPart
	if err := json.Unmarshal(trimmed, &parts); err != nil {
		return "", fmt.Errorf("decode function_call_output: %w", err)
	}
	var texts []string
	for _, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text":
			texts = append(texts, p.Text)
		default:
			return "", untranslatable("function_call_output part type %s needs an OpenAI Responses API server", featureName(p.Type))
		}
	}
	return strings.Join(texts, "\n"), nil
}

// responsesToolChoiceToChat translates tool_choice. A nil choice means "leave it out".
// allowed is non-nil only for an allowed_tools choice: the names of the tools the model
// may use this turn, to which the caller must cut the tools it sends.
func responsesToolChoiceToChat(raw json.RawMessage, toolNames map[string]bool) (choice any, allowed map[string]bool, err error) {
	if !isSetJSON(raw) {
		return nil, nil, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, nil, fmt.Errorf("decode tool_choice: %w", err)
		}
		switch s {
		case "auto", "none", "required":
			return s, nil, nil
		}
		return nil, nil, untranslatable("tool_choice %s is not supported", featureName(s))
	}
	var tc struct {
		Type  string `json:"type"`
		Name  string `json:"name"`
		Mode  string `json:"mode"`
		Tools []struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(trimmed, &tc); err != nil {
		return nil, nil, fmt.Errorf("decode tool_choice: %w", err)
	}
	switch tc.Type {
	case "function":
		if !toolNames[tc.Name] {
			return nil, nil, untranslatable("tool_choice names a function that is not among the tools")
		}
		return map[string]any{"type": "function", "function": map[string]any{"name": tc.Name}}, nil, nil
	case "allowed_tools":
		switch tc.Mode {
		case "auto", "required", "none":
		default:
			return nil, nil, untranslatable("tool_choice allowed_tools mode %s is not supported", featureName(tc.Mode))
		}
		allowed = map[string]bool{}
		for _, t := range tc.Tools {
			if t.Type != "function" {
				return nil, nil, untranslatable("tool_choice allows tool type %s, which needs an OpenAI Responses API server", featureName(t.Type))
			}
			if !toolNames[t.Name] {
				return nil, nil, untranslatable("tool_choice allows a function that is not among the tools")
			}
			allowed[t.Name] = true
		}
		if tc.Mode == "required" && len(allowed) == 0 {
			return nil, nil, untranslatable("tool_choice requires a tool call but allows no tools")
		}
		return tc.Mode, allowed, nil
	}
	return nil, nil, untranslatable("tool_choice type %s needs an OpenAI Responses API server", featureName(tc.Type))
}

// responsesTextFormatToChat translates text.format into a Chat Completions
// response_format; nil means plain text.
func responsesTextFormatToChat(raw json.RawMessage) (any, error) {
	if !isSetJSON(raw) {
		return nil, nil
	}
	var text struct {
		Format *struct {
			Type        string          `json:"type"`
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Schema      json.RawMessage `json:"schema"`
			Strict      *bool           `json:"strict"`
		} `json:"format"`
	}
	if err := json.Unmarshal(raw, &text); err != nil {
		return nil, fmt.Errorf("decode text: %w", err)
	}
	if text.Format == nil {
		return nil, nil
	}
	switch text.Format.Type {
	case "", "text":
		return nil, nil
	case "json_object":
		return map[string]any{"type": "json_object"}, nil
	case "json_schema":
		schema := map[string]any{"name": text.Format.Name}
		if text.Format.Description != "" {
			schema["description"] = text.Format.Description
		}
		if isSetJSON(text.Format.Schema) {
			schema["schema"] = text.Format.Schema
		}
		if text.Format.Strict != nil {
			schema["strict"] = *text.Format.Strict
		}
		return map[string]any{"type": "json_schema", "json_schema": schema}, nil
	}
	return nil, untranslatable("text.format type %s is not supported", featureName(text.Format.Type))
}

func responsesReasoningEffort(raw json.RawMessage) string {
	if !isSetJSON(raw) {
		return ""
	}
	var r struct {
		Effort string `json:"effort"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(r.Effort))
}

// --- Answers ---

// chatCompletion is the subset of a Chat Completions response the Responses API
// translation reads.
type chatCompletion struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content      *string             `json:"content"`
			Refusal      *string             `json:"refusal"`
			ToolCalls    []openAIToolCall    `json:"tool_calls"`
			FunctionCall *openAIFunctionCall `json:"function_call"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *chatUsage `json:"usage"`
}

type chatUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

// responsesUsage maps Chat Completions usage onto the Responses API usage object.
func responsesUsage(u *chatUsage) any {
	if u == nil {
		return nil
	}
	cached, reasoning := 0, 0
	if u.PromptTokensDetails != nil {
		cached = u.PromptTokensDetails.CachedTokens
	}
	if u.CompletionTokensDetails != nil {
		reasoning = u.CompletionTokensDetails.ReasoningTokens
	}
	return map[string]any{
		"input_tokens":          u.PromptTokens,
		"input_tokens_details":  map[string]any{"cached_tokens": cached},
		"output_tokens":         u.CompletionTokens,
		"output_tokens_details": map[string]any{"reasoning_tokens": reasoning},
		"total_tokens":          u.PromptTokens + u.CompletionTokens,
	}
}

// responseObject builds a Response object around output, echoing the request fields
// the API repeats back.
func (t *ResponsesTranslation) responseObject(id string, createdAt int64, model, status string, incompleteReason string, output []any, usage any) map[string]any {
	e := t.echo
	orNull := func(raw json.RawMessage) any {
		if !isSetJSON(raw) {
			return nil
		}
		return raw
	}
	orDefault := func(raw json.RawMessage, def any) any {
		if !isSetJSON(raw) {
			return def
		}
		return raw
	}
	floatOrNull := func(f *float64) any {
		if f == nil {
			return nil
		}
		return *f
	}
	parallel := true
	if e.ParallelToolCalls != nil {
		parallel = *e.ParallelToolCalls
	}
	var effort any
	if e.ReasoningEffort != "" {
		effort = e.ReasoningEffort
	}
	var incomplete any
	if incompleteReason != "" {
		incomplete = map[string]any{"reason": incompleteReason}
	}
	var user any
	if e.User != "" {
		user = e.User
	}
	if output == nil {
		output = []any{}
	}
	return map[string]any{
		"id":                   id,
		"object":               "response",
		"created_at":           createdAt,
		"status":               status,
		"background":           false,
		"error":                nil,
		"incomplete_details":   incomplete,
		"instructions":         orNull(e.Instructions),
		"max_output_tokens":    orNull(e.MaxOutputTokens),
		"model":                model,
		"output":               output,
		"parallel_tool_calls":  parallel,
		"previous_response_id": nil,
		"reasoning":            map[string]any{"effort": effort, "summary": nil},
		// Nothing is stored: this response was produced by a server without the
		// Responses API, so its ID cannot be used as a later previous_response_id.
		"store":       false,
		"temperature": floatOrNull(e.Temperature),
		"text":        orDefault(e.Text, map[string]any{"format": map[string]any{"type": "text"}}),
		"tool_choice": orDefault(e.ToolChoice, "auto"),
		"tools":       orDefault(e.Tools, []any{}),
		"top_p":       floatOrNull(e.TopP),
		"truncation":  "disabled",
		"usage":       usage,
		"user":        user,
		"metadata":    orDefault(e.Metadata, map[string]any{}),
	}
}

// responsesStatusForFinish maps a Chat Completions finish_reason onto a Response
// status and, for an incomplete response, the reason.
func responsesStatusForFinish(finishReason string) (status, incompleteReason string) {
	switch finishReason {
	case "length":
		return "incomplete", "max_output_tokens"
	case "content_filter":
		return "incomplete", "content_filter"
	}
	return "completed", ""
}

func responsesMessageItem(id, status string, parts []any) map[string]any {
	if parts == nil {
		parts = []any{}
	}
	return map[string]any{"id": id, "type": "message", "status": status, "role": "assistant", "content": parts}
}

func responsesTextPart(text string) map[string]any {
	return map[string]any{"type": "output_text", "text": text, "annotations": []any{}, "logprobs": []any{}}
}

func responsesRefusalPart(refusal string) map[string]any {
	return map[string]any{"type": "refusal", "refusal": refusal}
}

func responsesFunctionCallItem(id, status, callID, name, arguments string) map[string]any {
	return map[string]any{"id": id, "type": "function_call", "status": status, "call_id": callID, "name": name, "arguments": arguments}
}

// Response translates a successful non-streaming upstream answer into a Response
// object. If responseModel is non-empty it overrides the response's `model`.
func (t *ResponsesTranslation) Response(body []byte, responseModel string) ([]byte, error) {
	if t.upstreamDialect == Anthropic {
		chatBody, err := anthropicToOpenAIResponse(body, "")
		if err != nil {
			return nil, err
		}
		body = chatBody
	}
	var in chatCompletion
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("decode chat completion: %w", err)
	}
	if len(in.Choices) == 0 {
		return nil, fmt.Errorf("%w: chat completion has no choices", ErrMalformedResponse)
	}
	choice := in.Choices[0]
	msg := choice.Message

	var output []any
	var parts []any
	if msg.Content != nil && *msg.Content != "" {
		parts = append(parts, responsesTextPart(*msg.Content))
	}
	if msg.Refusal != nil && *msg.Refusal != "" {
		parts = append(parts, responsesRefusalPart(*msg.Refusal))
	}
	calls := msg.ToolCalls
	if len(calls) == 0 && msg.FunctionCall != nil && msg.FunctionCall.Name != "" {
		calls = []openAIToolCall{{Function: *msg.FunctionCall}}
	}
	status, incompleteReason := responsesStatusForFinish(choice.FinishReason)
	// Generation is sequential, so when the response was cut short it is the last item
	// that is incomplete (a function call's arguments may stop mid-object); the items
	// before it finished.
	itemStatus := func(last bool) string {
		if last {
			return status
		}
		return "completed"
	}
	if len(parts) > 0 {
		output = append(output, responsesMessageItem(newResponsesID("msg"), itemStatus(len(calls) == 0), parts))
	}
	for i, tc := range calls {
		callID := tc.ID
		if callID == "" {
			callID = fmt.Sprintf("call_marv_%d", i+1)
		}
		output = append(output, responsesFunctionCallItem(newResponsesID("fc"), itemStatus(i == len(calls)-1), callID, tc.Function.Name, tc.Function.Arguments))
	}

	model := responseModel
	if model == "" {
		model = in.Model
	}
	return marshalNoEscapeHTML(t.responseObject(newResponsesID("resp"), time.Now().Unix(), model, status, incompleteReason, output, responsesUsage(in.Usage)))
}

// Error converts an upstream error body into the OpenAI error envelope the Responses
// API uses. A Chat Completions upstream already speaks it, so its body is relayed
// unchanged.
func (t *ResponsesTranslation) Error(statusCode int, body []byte) []byte {
	if t.upstreamDialect == OpenAI {
		return body
	}
	return TranslateError(t.upstreamDialect, OpenAI, statusCode, body)
}

// newResponsesID returns a fresh ID with the given Responses API prefix.
func newResponsesID(prefix string) string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return prefix + "_marv" + hex.EncodeToString(b[:])
}

// isSetJSON reports whether raw carries a value: present, not null and not a blank
// string. Request inspection (tokenest) reads the same fields the same way, so routing
// and translation agree on whether, say, `"previous_response_id": ""` is set.
func isSetJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return strings.TrimSpace(s) != ""
		}
	}
	return true
}

func jsonIsTrue(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("true"))
}
