package dialect

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestCanTranslateAndEndpointPath(t *testing.T) {
	if !CanTranslate(OpenAI, Anthropic) || !CanTranslate(Anthropic, OpenAI) {
		t.Fatalf("expected openai <-> anthropic translation to be supported")
	}
	if !CanTranslate(OpenAI, OpenAI) || !CanTranslate(Anthropic, Anthropic) {
		t.Fatalf("expected same-dialect pairs to be supported")
	}
	if CanTranslate(OpenAI, "unknown") || CanTranslate("", Anthropic) {
		t.Fatalf("expected unknown dialects to be unsupported")
	}
	if got := EndpointPath(OpenAI); got != "/v1/chat/completions" {
		t.Fatalf("openai endpoint = %q", got)
	}
	if got := EndpointPath(Anthropic); got != "/v1/messages" {
		t.Fatalf("anthropic endpoint = %q", got)
	}
}

func TestOpenAIToAnthropicRequestFullFeatures(t *testing.T) {
	reqBody := `{
		"model": "anthropic/claude-opus-5-5",
		"max_completion_tokens": 2048.0,
		"temperature": 0.3,
		"stop": ["END", "STOP"],
		"stream": true,
		"user": "user-42",
		"parallel_tool_calls": false,
		"tools": [{
			"type": "function",
			"function": {
				"name": "lookup",
				"description": "Look up a <key> & value",
				"parameters": {"type": "object", "properties": {"q": {"type": "string"}}},
				"strict": true
			}
		}],
		"tool_choice": {"type": "function", "function": {"name": "lookup"}},
		"response_format": {
			"type": "json_schema",
			"json_schema": {
				"name": "answer",
				"schema": {"type": "object", "properties": {"ok": {"type": "boolean"}}}
			}
		},
		"messages": [
			{"role": "system", "content": "System A"},
			{"role": "developer", "content": "System B"},
			{"role": "user", "content": [
				{"type": "text", "text": "Inspect this"},
				{"type": "image_url", "image_url": {"url": "data:image/jpeg;base64,QUJDRA=="}},
				{"type": "image_url", "image_url": {"url": "https://example.com/pic.png"}}
			]},
			{"role": "assistant", "reasoning_content": "unsigned thought should not break anthropic", "content": "Calling tools", "tool_calls": [
				{"id": "call_1", "type": "function", "function": {"name": "lookup", "arguments": "{\"q\":\"a\"}"}},
				{"id": "call_2", "type": "function", "function": {"name": "lookup", "arguments": "not-json"}}
			]},
			{"role": "tool", "tool_call_id": "call_1", "content": "result 1"},
			{"role": "tool", "tool_call_id": "call_2", "content": "result 2"},
			{"role": "user", "content": "Now summarize."}
		]
	}`

	// claude-sonnet-4-6 still accepts temperature (Opus 4.7+ reject it; see
	// TestOpenAIToAnthropicSamplingParams).
	outBytes, err := TranslateRequest(OpenAI, Anthropic, []byte(reqBody), "claude-sonnet-4-6", nil)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	if strings.Contains(string(outBytes), `\u003c`) || strings.Contains(string(outBytes), `\u0026`) {
		t.Fatalf("expected HTML characters not to be escaped: %s", outBytes)
	}

	var got struct {
		Model         string                  `json:"model"`
		MaxTokens     int                     `json:"max_tokens"`
		Temperature   *float64                `json:"temperature"`
		StopSequences []string                `json:"stop_sequences"`
		Stream        bool                    `json:"stream"`
		System        []anthropicContentBlock `json:"system"`
		Messages      []struct {
			Role    string                  `json:"role"`
			Content []anthropicContentBlock `json:"content"`
		} `json:"messages"`
		Tools        []anthropicTool        `json:"tools"`
		ToolChoice   *anthropicToolChoice   `json:"tool_choice"`
		OutputConfig *anthropicOutputConfig `json:"output_config"`
		Metadata     *anthropicMetadata     `json:"metadata"`
	}
	if err := json.Unmarshal(outBytes, &got); err != nil {
		t.Fatalf("unmarshal translated request: %v", err)
	}

	if got.Model != "claude-sonnet-4-6" || got.MaxTokens != 2048 || !got.Stream {
		t.Fatalf("unexpected header fields: model=%q max_tokens=%d stream=%v", got.Model, got.MaxTokens, got.Stream)
	}
	if got.Temperature == nil || *got.Temperature != 0.3 {
		t.Fatalf("expected temperature 0.3, got %v", got.Temperature)
	}
	if len(got.StopSequences) != 2 || got.StopSequences[0] != "END" || got.StopSequences[1] != "STOP" {
		t.Fatalf("unexpected stop_sequences: %v", got.StopSequences)
	}
	if got.Metadata == nil || got.Metadata.UserID != "user-42" {
		t.Fatalf("unexpected metadata: %+v", got.Metadata)
	}
	if len(got.System) != 2 || got.System[0].Text != "System A" || got.System[1].Text != "System B" {
		t.Fatalf("unexpected system blocks: %+v", got.System)
	}
	// Expect strictly alternating user -> assistant -> user (with two tool_results + text merged!).
	if len(got.Messages) != 3 {
		t.Fatalf("expected 3 merged alternating messages, got %d: %s", len(got.Messages), outBytes)
	}
	if got.Messages[0].Role != "user" || len(got.Messages[0].Content) != 3 {
		t.Fatalf("unexpected msg[0]: %+v", got.Messages[0])
	}
	if got.Messages[0].Content[1].Type != "image" || got.Messages[0].Content[1].Source.Type != "base64" || got.Messages[0].Content[1].Source.MediaType != "image/jpeg" {
		t.Fatalf("unexpected base64 image block: %+v", got.Messages[0].Content[1])
	}
	if got.Messages[0].Content[2].Type != "image" || got.Messages[0].Content[2].Source.Type != "url" || got.Messages[0].Content[2].Source.URL != "https://example.com/pic.png" {
		t.Fatalf("unexpected url image block: %+v", got.Messages[0].Content[2])
	}

	// Assistant turn: text + 2 tool_uses; unsigned reasoning_content omitted.
	if got.Messages[1].Role != "assistant" || len(got.Messages[1].Content) != 3 {
		t.Fatalf("unexpected assistant turn: %+v", got.Messages[1])
	}
	if got.Messages[1].Content[1].Type != "tool_use" || string(got.Messages[1].Content[1].Input) != `{"q":"a"}` {
		t.Fatalf("unexpected tool_use[0]: %+v", got.Messages[1].Content[1])
	}
	if got.Messages[1].Content[2].Type != "tool_use" || string(got.Messages[1].Content[2].Input) != `{"_raw":"not-json"}` {
		t.Fatalf("expected invalid tool args wrapped as JSON object, got %s", got.Messages[1].Content[2].Input)
	}

	// Merged tool_result + user turn.
	if got.Messages[2].Role != "user" || len(got.Messages[2].Content) != 3 {
		t.Fatalf("expected 2 tool_results + 1 user text merged, got %+v", got.Messages[2])
	}
	if got.Messages[2].Content[0].Type != "tool_result" || got.Messages[2].Content[0].ToolUseID != "call_1" ||
		got.Messages[2].Content[1].Type != "tool_result" || got.Messages[2].Content[1].ToolUseID != "call_2" ||
		got.Messages[2].Content[2].Type != "text" || got.Messages[2].Content[2].Text != "Now summarize." {
		t.Fatalf("unexpected merged user turn: %+v", got.Messages[2].Content)
	}

	if len(got.Tools) != 1 || got.Tools[0].Name != "lookup" || got.Tools[0].Strict == nil || !*got.Tools[0].Strict {
		t.Fatalf("unexpected tools: %+v", got.Tools)
	}
	if got.ToolChoice == nil || got.ToolChoice.Type != "tool" || got.ToolChoice.Name != "lookup" ||
		got.ToolChoice.DisableParallelToolUse == nil || !*got.ToolChoice.DisableParallelToolUse {
		t.Fatalf("unexpected tool_choice: %+v", got.ToolChoice)
	}
	if got.OutputConfig == nil || got.OutputConfig.Format == nil || got.OutputConfig.Format.Type != "json_schema" {
		t.Fatalf("unexpected output_config: %+v", got.OutputConfig)
	}
}

func TestOpenAIToAnthropicReasoningBudgetAndMaxTokens(t *testing.T) {
	// Default max_tokens should expand above high reasoning budget and strip temperature/top_p.
	out, err := TranslateRequest(OpenAI, Anthropic, []byte(`{
		"model": "m",
		"temperature": 0.2,
		"top_p": 0.9,
		"reasoning_effort": "high",
		"messages": [{"role": "user", "content": "think hard"}]
	}`), "m", nil)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	var got struct {
		MaxTokens   int                `json:"max_tokens"`
		Temperature *float64           `json:"temperature"`
		TopP        *float64           `json:"top_p"`
		Thinking    *anthropicThinking `json:"thinking"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Thinking == nil || got.Thinking.Type != "enabled" || got.Thinking.BudgetTokens != 16384 {
		t.Fatalf("unexpected thinking: %+v", got.Thinking)
	}
	if got.MaxTokens <= got.Thinking.BudgetTokens {
		t.Fatalf("max_tokens (%d) must exceed budget_tokens (%d)", got.MaxTokens, got.Thinking.BudgetTokens)
	}
	if got.Temperature != nil || got.TopP != nil {
		t.Fatalf("expected temperature and top_p dropped when thinking enabled, got temp=%v top_p=%v", got.Temperature, got.TopP)
	}

	// Explicit small max_tokens clamps budget_tokens to max_tokens-1.
	out2, err := TranslateRequest(OpenAI, Anthropic, []byte(`{
		"model": "m",
		"max_tokens": 2000,
		"reasoning_effort": "high",
		"messages": [{"role": "user", "content": "short"}]
	}`), "m", nil)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	var got2 struct {
		MaxTokens int                `json:"max_tokens"`
		Thinking  *anthropicThinking `json:"thinking"`
	}
	_ = json.Unmarshal(out2, &got2)
	if got2.MaxTokens != 2000 || got2.Thinking == nil || got2.Thinking.BudgetTokens != 1999 {
		t.Fatalf("expected clamped budget 1999 for max_tokens 2000, got %+v", got2)
	}
}

func TestAnthropicToOpenAIRequestFullFeatures(t *testing.T) {
	reqBody := `{
		"model": "openai/gpt-5",
		"max_tokens": 1024,
		"temperature": 0.4,
		"stop_sequences": ["DONE"],
		"stream": true,
		"system": [{"type": "text", "text": "Be terse.", "cache_control": {"type": "ephemeral"}}],
		"thinking": {"type": "enabled", "budget_tokens": 10000},
		"metadata": {"user_id": "u-99"},
		"tools": [{
			"name": "read_file",
			"description": "Read a file",
			"input_schema": {"type": "object", "properties": {"path": {"type": "string"}}},
			"strict": true
		}],
		"tool_choice": {"type": "any", "disable_parallel_tool_use": true},
		"output_config": {
			"format": {
				"type": "json_schema",
				"schema": {"type": "object", "properties": {"summary": {"type": "string"}}}
			}
		},
		"messages": [
			{"role": "user", "content": [
				{"type": "text", "text": "Look"},
				{"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": "iVBOR"}}
			]},
			{"role": "assistant", "content": [
				{"type": "thinking", "thinking": "Let me read it.", "signature": "sig123"},
				{"type": "tool_use", "id": "toolu_1", "name": "read_file", "input": {"path": "a.go"}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "toolu_1", "content": [{"type": "text", "text": "package a"}]},
				{"type": "text", "text": "Explain it."}
			]}
		]
	}`

	outBytes, err := TranslateRequest(Anthropic, OpenAI, []byte(reqBody), "gpt-5", nil)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}

	var got struct {
		Model               string            `json:"model"`
		MaxTokens           int               `json:"max_tokens"`
		MaxCompletionTokens int               `json:"max_completion_tokens"`
		Stream              bool              `json:"stream"`
		StreamOptions       *openAIStreamOpts `json:"stream_options"`
		Stop                []string          `json:"stop"`
		ReasoningEffort     string            `json:"reasoning_effort"`
		User                string            `json:"user"`
		ParallelToolCalls   *bool             `json:"parallel_tool_calls"`
		ToolChoice          any               `json:"tool_choice"`
		Tools               []openAITool      `json:"tools"`
		ResponseFormat      map[string]any    `json:"response_format"`
		Messages            []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(outBytes, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// GPT-5 is a reasoning model: max_tokens is a 400 there, max_completion_tokens is required.
	if got.Model != "gpt-5" || got.MaxTokens != 0 || got.MaxCompletionTokens != 1024 || !got.Stream {
		t.Fatalf("unexpected top fields: %+v", got)
	}
	if got.StreamOptions == nil || !got.StreamOptions.IncludeUsage {
		t.Fatalf("expected stream_options.include_usage=true for streaming requests")
	}
	if got.ReasoningEffort != "high" || got.User != "u-99" {
		t.Fatalf("unexpected reasoning_effort=%q user=%q", got.ReasoningEffort, got.User)
	}
	if got.ToolChoice != "required" || got.ParallelToolCalls == nil || *got.ParallelToolCalls != false {
		t.Fatalf("unexpected tool_choice=%v parallel_tool_calls=%v", got.ToolChoice, got.ParallelToolCalls)
	}
	if got.ResponseFormat == nil || got.ResponseFormat["type"] != "json_schema" {
		t.Fatalf("unexpected response_format: %+v", got.ResponseFormat)
	}
	// Expect: system, user(multimodal), assistant(tool_calls, content:null), tool(toolu_1), user("Explain it.")
	if len(got.Messages) != 5 {
		t.Fatalf("expected 5 messages, got %d: %s", len(got.Messages), outBytes)
	}

	var m0, m3, m4 openAIMessage
	_ = json.Unmarshal(got.Messages[0], &m0)
	_ = json.Unmarshal(got.Messages[3], &m3)
	_ = json.Unmarshal(got.Messages[4], &m4)
	if m0.Role != "system" || string(m0.Content) != `"Be terse."` {
		t.Fatalf("unexpected system msg: %+v", m0)
	}
	if m3.Role != "tool" || m3.ToolCallID != "toolu_1" || string(m3.Content) != `"package a"` {
		t.Fatalf("unexpected tool msg: %+v", m3)
	}
	if m4.Role != "user" || string(m4.Content) != `"Explain it."` {
		t.Fatalf("unexpected trailing user msg: %+v", m4)
	}

	// Verify assistant message has content: null, reasoning_content, and tool_calls.
	var m2 map[string]any
	_ = json.Unmarshal(got.Messages[2], &m2)
	if m2["content"] != nil {
		t.Fatalf("expected assistant content: null when only tool_use present, got %v", m2["content"])
	}
	if m2["reasoning_content"] != "Let me read it." {
		t.Fatalf("expected reasoning_content preserved, got %v", m2["reasoning_content"])
	}
}

func TestTranslateResponsesBidirectional(t *testing.T) {
	// 1. Anthropic -> OpenAI
	anthResp := `{
		"id": "msg_123",
		"type": "message",
		"role": "assistant",
		"model": "claude-opus-5-5",
		"content": [
			{"type": "thinking", "thinking": "step 1", "signature": "sig"},
			{"type": "text", "text": "Checking..."},
			{"type": "tool_use", "id": "toolu_1", "name": "ping", "input": {"host": "localhost"}}
		],
		"stop_reason": "tool_use",
		"stop_sequence": null,
		"usage": {
			"input_tokens": 100,
			"cache_creation_input_tokens": 20,
			"cache_read_input_tokens": 50,
			"output_tokens": 30
		}
	}`
	oaiBytes, err := TranslateResponse(Anthropic, OpenAI, []byte(anthResp), "virtual/coder")
	if err != nil {
		t.Fatalf("Anthropic->OpenAI response: %v", err)
	}
	var oai openAIResponse
	if err := json.Unmarshal(oaiBytes, &oai); err != nil {
		t.Fatalf("unmarshal oai: %v", err)
	}
	if oai.ID != "msg_123" || oai.Object != "chat.completion" || oai.Model != "virtual/coder" {
		t.Fatalf("unexpected oai envelope: %+v", oai)
	}
	if len(oai.Choices) != 1 || oai.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("unexpected choices: %+v", oai.Choices)
	}
	msg := oai.Choices[0].Message
	if msg.ReasoningContent != "step 1" || msg.Content == nil || *msg.Content != "Checking..." || len(msg.ToolCalls) != 1 {
		t.Fatalf("unexpected oai message: %+v", msg)
	}
	if msg.ToolCalls[0].ID != "toolu_1" || msg.ToolCalls[0].Function.Name != "ping" || msg.ToolCalls[0].Function.Arguments != `{"host":"localhost"}` {
		t.Fatalf("unexpected tool_call: %+v", msg.ToolCalls[0])
	}
	if oai.Usage == nil || oai.Usage.PromptTokens != 170 || oai.Usage.CompletionTokens != 30 || oai.Usage.TotalTokens != 200 ||
		oai.Usage.PromptTokensDetails == nil || oai.Usage.PromptTokensDetails.CachedTokens != 50 {
		t.Fatalf("unexpected oai usage: %+v", oai.Usage)
	}

	// 2. OpenAI -> Anthropic (including finish_reason "stop" normalized to "tool_use" when tool_calls present)
	oaiResp := `{
		"id": "chatcmpl-9",
		"object": "chat.completion",
		"created": 1700000000,
		"model": "qwen3.8-27b",
		"choices": [{
			"index": 0,
			"message": {
				"role": "assistant",
				"reasoning_content": "pondering",
				"content": "Calling tool",
				"tool_calls": [{
					"id": "call_9",
					"type": "function",
					"function": {"name": "search", "arguments": "{\"q\":\"marv\"}"}
				}]
			},
			"finish_reason": "stop"
		}],
		"usage": {
			"prompt_tokens": 200,
			"completion_tokens": 45,
			"total_tokens": 245,
			"prompt_tokens_details": {"cached_tokens": 80}
		}
	}`
	anthBytes, err := TranslateResponse(OpenAI, Anthropic, []byte(oaiResp), "virtual/coder")
	if err != nil {
		t.Fatalf("OpenAI->Anthropic response: %v", err)
	}
	var anth anthropicResponse
	if err := json.Unmarshal(anthBytes, &anth); err != nil {
		t.Fatalf("unmarshal anth: %v", err)
	}
	if anth.ID != "chatcmpl-9" || anth.Type != "message" || anth.Role != "assistant" || anth.Model != "virtual/coder" {
		t.Fatalf("unexpected anth envelope: %+v", anth)
	}
	if anth.StopReason != "tool_use" {
		t.Fatalf("expected stop_reason tool_use when tool_calls present, got %q", anth.StopReason)
	}
	// reasoning_content is deliberately not returned as an (unsigned) thinking block.
	if len(anth.Content) != 2 ||
		anth.Content[0].Type != "text" || anth.Content[0].Text != "Calling tool" ||
		anth.Content[1].Type != "tool_use" || anth.Content[1].ID != "call_9" || string(anth.Content[1].Input) != `{"q":"marv"}` {
		t.Fatalf("unexpected anth content: %+v", anth.Content)
	}
	if anth.Usage.InputTokens != 120 || anth.Usage.CacheReadInputTokens != 80 || anth.Usage.OutputTokens != 45 {
		t.Fatalf("unexpected anth usage: %+v", anth.Usage)
	}
}

func TestTranslateErrorEnvelopes(t *testing.T) {
	// OpenAI 429 -> Anthropic rate_limit_error
	anthErr := TranslateError(OpenAI, Anthropic, http.StatusTooManyRequests, []byte(`{"error":{"message":"slow down","type":"rate_limit_error"}}`))
	var aEnv struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(anthErr, &aEnv); err != nil {
		t.Fatalf("unmarshal anth error: %v", err)
	}
	if aEnv.Type != "error" || aEnv.Error.Type != "rate_limit_error" || aEnv.Error.Message != "slow down" {
		t.Fatalf("unexpected anthropic error: %+v", aEnv)
	}

	// Anthropic 400 -> OpenAI invalid_request_error
	oaiErr := TranslateError(Anthropic, OpenAI, http.StatusBadRequest, []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad field"}}`))
	var oEnv struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(oaiErr, &oEnv); err != nil {
		t.Fatalf("unmarshal oai error: %v", err)
	}
	if oEnv.Error.Type != "invalid_request_error" || oEnv.Error.Message != "bad field" {
		t.Fatalf("unexpected openai error: %+v", oEnv)
	}

	// Plain-text upstream 502 -> valid JSON in client dialect
	plainErr := TranslateError(OpenAI, Anthropic, http.StatusBadGateway, []byte("502 Bad Gateway"))
	var pEnv map[string]any
	if err := json.Unmarshal(plainErr, &pEnv); err != nil {
		t.Fatalf("expected valid JSON for plain-text upstream error: %v", err)
	}
}
