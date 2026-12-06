package tokenest

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/infinigence/tokenestimate"
	"github.com/mwpastore/marv/internal/catalog"
)

const (
	defaultImageTokenBudget = 1200
	maxClassifierExcerptLen = 4000 // runes sent to small classifier models
)

var (
	dataURIBase64Re   = regexp.MustCompile(`data:[^;,\s"]+?;base64,[A-Za-z0-9+/=]+`)
	jsonBase64FieldRe = regexp.MustCompile(`"data"\s*:\s*"[A-Za-z0-9+/=]{128,}"`)
)

// Inspection holds lightweight request metadata extracted prior to routing.
type Inspection struct {
	Model        string
	Stream       bool
	Capabilities catalog.RequestCapabilities
	// ClassifierExcerpt is a bounded, text-only projection safe to feed to small classifiers.
	ClassifierExcerpt string
	// SessionHint is a hashed, source-prefixed sticky-session hint. First match wins:
	// prompt_cache_key ("pck:"), metadata.session_id ("meta:"), the session component Claude Code
	// embeds in metadata.user_id ("ccsess:"), metadata.user_id + first user turn ("uturn0:"),
	// then system prompt + first user turn once there are >= 2 user turns ("turn0:").
	// Raw identifiers are never stored.
	SessionHint string
	UserTurns   int
	// Responses holds OpenAI Responses API request properties that routing must act on
	// (state held by one upstream, background mode, network-reaching hosted tools).
	Responses ResponsesFeatures
}

// ResponsesFeatures describes OpenAI Responses API request properties that change how the
// request may be routed. All are detected by request shape, so they are also set (and
// ignored) for bodies sent to other endpoints.
type ResponsesFeatures struct {
	// Stateful is set when the request refers to conversation state held by the upstream
	// that created it: `previous_response_id`, `conversation`, or an `item_reference` input
	// item. Such state lives with one provider (and one account/project), and its size is
	// invisible here, so EstimatedInputTokens is a lower bound only.
	Stateful bool
	// PreviousResponseID and ConversationID are the stored response and conversation
	// the request continues, "" when it names none. (`conversation` may be the ID
	// itself or an object carrying it.)
	PreviousResponseID string
	ConversationID     string
	// Background is set for `background: true`, which needs GET/cancel endpoints marv does not serve.
	Background bool
	// NetworkTools lists hosted tool types that make the upstream itself contact the network
	// (web search, remote MCP servers).
	NetworkTools []string
	// HostedTools lists the distinct built-in tool types the request uses: every tool
	// `type` other than "function" and "custom", which the client executes itself. The
	// upstream model has to support each one.
	HostedTools []string
	// CustomTools is set when the request declares a `custom` tool. The client runs
	// those itself, so they are not hosted tools, but only the Responses API has them.
	CustomTools bool
	// StoreRequested is set for an explicit `store: true`: the client asked for the
	// response to be kept by the server, which only a Responses API server can do.
	// Leaving `store` out (the API then defaults to storing) does not set it.
	StoreRequested bool
}

// Estimator wraps infinigence/tokenestimate (zero-alloc linear regression over character classes,
// with sampling for very long texts) plus multimodal/tool budget estimation.
type Estimator struct {
	est *tokenestimate.Estimator
}

func New() *Estimator {
	return &Estimator{
		est: tokenestimate.NewEstimator().WithSampling(64000, 4096),
	}
}

// EstimateText estimates token count for a text string using infinigence/tokenestimate.
func (e *Estimator) EstimateText(text string) int {
	if text == "" {
		return 0
	}
	return e.est.Estimate(text)
}

// InspectBody parses minimal structural metadata from an OpenAI (Chat Completions or Responses)
// or Anthropic JSON request body.
// Inspection is intentionally tolerant on optional fields (e.g. float max_tokens like 4096.0)
// so valid upstream payloads are never rejected prematurely by marv.
func (e *Estimator) InspectBody(body []byte) (Inspection, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return Inspection{}, fmt.Errorf("parse request json: %w", err)
	}
	if top == nil {
		return Inspection{}, fmt.Errorf("parse request json: expected JSON object")
	}

	var ins Inspection
	if rawModel, ok := top["model"]; ok {
		var m string
		if json.Unmarshal(rawModel, &m) == nil {
			ins.Model = m
		}
	}
	if rawStream, ok := top["stream"]; ok {
		var s bool
		if json.Unmarshal(rawStream, &s) == nil {
			ins.Stream = s
		}
	}
	if maxOut := parseTolerantInt(top["max_output_tokens"]); maxOut > 0 {
		ins.Capabilities.RequestedMaxOutput = maxOut
	} else if maxComp := parseTolerantInt(top["max_completion_tokens"]); maxComp > 0 {
		ins.Capabilities.RequestedMaxOutput = maxComp
	} else if maxTok := parseTolerantInt(top["max_tokens"]); maxTok > 0 {
		ins.Capabilities.RequestedMaxOutput = maxTok
	}

	var tools []json.RawMessage
	if rawTools, ok := top["tools"]; ok && isNonNullJSON(rawTools) {
		_ = json.Unmarshal(rawTools, &tools)
	}
	var functions []json.RawMessage
	if rawFuncs, ok := top["functions"]; ok && isNonNullJSON(rawFuncs) {
		_ = json.Unmarshal(rawFuncs, &functions)
	}
	ins.Capabilities.HasTools = len(tools) > 0 || len(functions) > 0

	ins.Capabilities.HasStructuredOutput = needsStructuredOutput(top, tools)
	ins.Responses.Background = jsonTrue(top["background"])
	ins.Responses.NetworkTools = networkHostedTools(tools)
	ins.Responses.HostedTools = hostedToolTypes(tools)
	ins.Responses.CustomTools = hasToolType(tools, "custom")
	ins.Responses.StoreRequested = jsonTrue(top["store"])
	ins.Responses.Stateful = nonEmptyJSONValue(top["previous_response_id"]) || nonEmptyJSONValue(top["conversation"])
	ins.Responses.PreviousResponseID = jsonStringOrID(top["previous_response_id"])
	ins.Responses.ConversationID = jsonStringOrID(top["conversation"])

	imageCount := 0
	estTokens := 0
	var userTurns []string
	var systemParts []string

	if rawSystem, ok := top["system"]; ok && isNonNullJSON(rawSystem) {
		estTokens += e.estimateRawWithoutBase64(rawSystem)
		systemParts = append(systemParts, string(bytes.TrimSpace(rawSystem)))
	}
	if rawInstr, ok := top["instructions"]; ok && isNonNullJSON(rawInstr) {
		var instr string
		if json.Unmarshal(rawInstr, &instr) == nil {
			estTokens += e.EstimateText(instr)
			if instr != "" {
				systemParts = append(systemParts, instr)
			}
		} else {
			estTokens += e.estimateRawWithoutBase64(rawInstr)
			systemParts = append(systemParts, string(bytes.TrimSpace(rawInstr)))
		}
	}
	for _, t := range tools {
		estTokens += e.estimateRawWithoutBase64(t)
	}
	for _, f := range functions {
		estTokens += e.estimateRawWithoutBase64(f)
	}

	// TypeSafe's /v1/systemone carries its input as `state` (the content, a string) and
	// `questions` (what to answer about it). Only a body with `questions` is read this
	// way, so a chat body that happens to have a `state` field is not counted twice.
	if rawQuestions, ok := top["questions"]; ok && isNonNullJSON(rawQuestions) {
		estTokens += e.estimateRawWithoutBase64(rawQuestions)
		if rawState, ok := top["state"]; ok && isNonNullJSON(rawState) {
			var state string
			if json.Unmarshal(rawState, &state) == nil {
				estTokens += e.EstimateText(state)
			} else {
				estTokens += e.estimateRawWithoutBase64(rawState)
			}
		}
	}

	var messages []json.RawMessage
	if rawMsgs, ok := top["messages"]; ok && isNonNullJSON(rawMsgs) {
		_ = json.Unmarshal(rawMsgs, &messages)
	}

	for _, msgRaw := range messages {
		toks, imgs, role, turnText := e.inspectMessageOrItem(msgRaw)
		estTokens += toks
		imageCount += imgs
		if turnText != "" {
			if role == "user" {
				userTurns = append(userTurns, turnText)
			} else {
				systemParts = append(systemParts, turnText)
			}
		}
	}

	// OpenAI Responses API uses top-level `input` (a string or an array of input items).
	if rawInput, ok := top["input"]; ok && isNonNullJSON(rawInput) {
		var strInput string
		if json.Unmarshal(rawInput, &strInput) == nil {
			estTokens += 4 + e.EstimateText(strInput)
			if strInput != "" {
				userTurns = append(userTurns, strInput)
			}
		} else {
			var items []json.RawMessage
			if json.Unmarshal(rawInput, &items) == nil {
				for _, itemRaw := range items {
					if isItemReference(itemRaw) {
						ins.Responses.Stateful = true
					}
					toks, imgs, role, turnText := e.inspectMessageOrItem(itemRaw)
					estTokens += toks
					imageCount += imgs
					if turnText != "" {
						if role == "user" || role == "" {
							userTurns = append(userTurns, turnText)
						} else {
							systemParts = append(systemParts, turnText)
						}
					}
				}
			} else {
				estTokens += e.estimateRawWithoutBase64(rawInput)
			}
		}
	}

	if imageCount > 0 {
		ins.Capabilities.HasImages = true
	}
	ins.Capabilities.EstimatedInputTokens = estTokens + imageCount*defaultImageTokenBudget
	ins.ClassifierExcerpt = buildClassifierExcerpt(userTurns, imageCount, len(tools)+len(functions), ins.Capabilities.EstimatedInputTokens)
	ins.UserTurns = len(userTurns)

	// Session hint hierarchy: hashed prompt_cache_key -> hashed metadata.session_id ->
	// hashed session component embedded in metadata.user_id (Claude Code) ->
	// hash of metadata.user_id + first user turn (from turn one; system prompt deliberately
	// excluded so volatile system prompts do not break the pin) -> multi-turn prefix hash
	// (requires >=2 user turns and mixes in system prompt to avoid accidental pin sharing
	// across unrelated single-turn or generic opening prompts).
	var promptCacheKey string
	if rawPCK, ok := top["prompt_cache_key"]; ok && isNonNullJSON(rawPCK) {
		_ = json.Unmarshal(rawPCK, &promptCacheKey)
	}
	var metaSessionID, metaUserID string
	if rawMeta, ok := top["metadata"]; ok && isNonNullJSON(rawMeta) {
		var meta map[string]any
		if json.Unmarshal(rawMeta, &meta) == nil {
			if sid, ok := meta["session_id"].(string); ok {
				metaSessionID = sid
			}
			// Non-string user_id values are not valid Anthropic metadata; ignore them.
			if uid, ok := meta["user_id"].(string); ok && strings.TrimSpace(uid) != "" {
				metaUserID = uid
			}
		}
	}
	if promptCacheKey != "" {
		h := sha256.Sum256([]byte(promptCacheKey))
		ins.SessionHint = "pck:" + hex.EncodeToString(h[:16])
	} else if metaSessionID != "" {
		h := sha256.Sum256([]byte(metaSessionID))
		ins.SessionHint = "meta:" + hex.EncodeToString(h[:16])
	} else if sid := userIDSessionComponent(metaUserID); sid != "" {
		h := sha256.Sum256([]byte(sid))
		ins.SessionHint = "ccsess:" + hex.EncodeToString(h[:16])
	} else if metaUserID != "" && len(userTurns) >= 1 {
		// Length-prefix the user ID so (user_id, first turn) pairs cannot collide by
		// shifting bytes across the boundary.
		hasher := sha256.New()
		hasher.Write(binary.BigEndian.AppendUint64(nil, uint64(len(metaUserID))))
		hasher.Write([]byte(metaUserID))
		hasher.Write([]byte(userTurns[0]))
		sum := hasher.Sum(nil)
		ins.SessionHint = "uturn0:" + hex.EncodeToString(sum[:16])
	} else if len(userTurns) >= 2 {
		hasher := sha256.New()
		for _, sp := range systemParts {
			hasher.Write([]byte(sp))
			hasher.Write([]byte{0})
		}
		hasher.Write([]byte{1})
		hasher.Write([]byte(userTurns[0]))
		sum := hasher.Sum(nil)
		ins.SessionHint = "turn0:" + hex.EncodeToString(sum[:16])
	}

	return ins, nil
}

// needsStructuredOutput reports whether the request asks for schema-constrained decoding,
// which is what the structured_outputs capability describes. Detection is by request shape,
// so one pass covers both dialects:
//
//   - OpenAI Chat Completions: response_format.type == "json_schema".
//   - OpenAI Responses: text.format.type == "json_schema".
//   - Anthropic Messages: output_config.format.type == "json_schema", or the deprecated beta
//     form, top-level output_format.type == "json_schema".
//   - Either dialect: a tool definition with strict: true (Anthropic and flat function tools
//     carry it on the tool; OpenAI Chat Completions carries it on tools[].function).
//
// Deliberately not signals:
//   - Forced tool use (Anthropic tool_choice type "tool"/"any", OpenAI tool_choice "required"
//     or a named function). That is a tools requirement, already covered by HasTools; treating
//     it as structured output would over-prune models that call tools well without
//     schema-constrained decoding.
//   - OpenAI response_format / text.format type "json_object" (JSON mode). It promises
//     syntactically valid JSON only, not schema adherence, and is far more widely supported.
//
// Every field is client-controlled, so values of the wrong JSON type are ignored.
func needsStructuredOutput(top map[string]json.RawMessage, tools []json.RawMessage) bool {
	if isJSONSchemaFormat(top["response_format"]) || isJSONSchemaFormat(top["output_format"]) {
		return true
	}
	if textCfg := jsonObject(top["text"]); textCfg != nil && isJSONSchemaFormat(textCfg["format"]) {
		return true
	}
	if outCfg := jsonObject(top["output_config"]); outCfg != nil && isJSONSchemaFormat(outCfg["format"]) {
		return true
	}
	for _, t := range tools {
		tool := jsonObject(t)
		if tool == nil {
			continue
		}
		if jsonTrue(tool["strict"]) {
			return true
		}
		if fn := jsonObject(tool["function"]); fn != nil && jsonTrue(fn["strict"]) {
			return true
		}
	}
	return false
}

// isJSONSchemaFormat reports whether raw is an object whose "type" is the string "json_schema".
func isJSONSchemaFormat(raw json.RawMessage) bool {
	obj := jsonObject(raw)
	if obj == nil {
		return false
	}
	var typ string
	return json.Unmarshal(obj["type"], &typ) == nil && typ == "json_schema"
}

// jsonObject decodes raw as a JSON object, returning nil for absent, null or non-object values.
func jsonObject(raw json.RawMessage) map[string]json.RawMessage {
	if !isNonNullJSON(raw) {
		return nil
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return nil
	}
	return obj
}

// jsonTrue reports whether raw is the JSON literal true.
func jsonTrue(raw json.RawMessage) bool {
	var b bool
	return isNonNullJSON(raw) && json.Unmarshal(raw, &b) == nil && b
}

// maxParsedUserIDLen bounds how much of a client-controlled metadata.user_id is parsed for an
// embedded session component. Claude Code's values are ~150 bytes; longer values are still
// usable (hashed) as a plain user ID, just never parsed.
const maxParsedUserIDLen = 1024

// userIDSessionComponent extracts the per-conversation session identifier that Claude Code
// embeds in metadata.user_id, or returns "" when none is recognisable. Known formats:
//   - JSON-encoded object (current): {"device_id":"<64 hex>","account_uuid":"...","session_id":"<uuid>"}
//   - legacy string: user_<hash>_account_<uuid or empty>_session_<uuid>
//
// The device and account parts identify the installation or user, not the conversation, so
// only the session part is returned.
func userIDSessionComponent(userID string) string {
	userID = strings.TrimSpace(userID)
	if userID == "" || len(userID) > maxParsedUserIDLen {
		return ""
	}
	if strings.HasPrefix(userID, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(userID), &obj) != nil {
			return ""
		}
		sid, _ := obj["session_id"].(string)
		return strings.TrimSpace(sid)
	}
	if !strings.HasPrefix(userID, "user_") {
		return ""
	}
	i := strings.LastIndex(userID, "_session_")
	if i < 0 || !strings.Contains(userID[:i], "_account_") {
		return ""
	}
	return strings.TrimSpace(userID[i+len("_session_"):])
}

// inspectMessageOrItem inspects a single message object (OpenAI Chat / Anthropic) or
// Responses API input item (message, function_call, function_call_output, reasoning, etc.).
func (e *Estimator) inspectMessageOrItem(itemRaw json.RawMessage) (tokens int, images int, role string, turnText string) {
	var strItem string
	if json.Unmarshal(itemRaw, &strItem) == nil {
		return 4 + e.EstimateText(strItem), 0, "user", strItem
	}

	var itemMap map[string]json.RawMessage
	if err := json.Unmarshal(itemRaw, &itemMap); err != nil {
		return e.estimateRawWithoutBase64(itemRaw), 0, "", ""
	}
	// Small per-message/item framing overhead.
	tokens += 4

	if rawRole, ok := itemMap["role"]; ok {
		_ = json.Unmarshal(rawRole, &role)
	}
	var itemType string
	if rawType, ok := itemMap["type"]; ok {
		_ = json.Unmarshal(rawType, &itemType)
	}

	handledContent := false
	if rawContent, ok := itemMap["content"]; ok && isNonNullJSON(rawContent) {
		handledContent = true
		collectText := role == "user" || role == "system" || role == "developer"
		toks, imgs, txt := e.inspectContent(rawContent, collectText)
		tokens += toks
		images += imgs
		turnText = txt
	}

	// Responses API function_call_output / computer_call_output carry tool results in `output`
	// (string, content-part array, or a single screenshot object). The single-object form is
	// specific to `output`; object-valued `content` keeps the raw-JSON estimate.
	if rawOutput, ok := itemMap["output"]; ok && isNonNullJSON(rawOutput) {
		if trimmed := bytes.TrimSpace(rawOutput); trimmed[0] == '{' {
			rawOutput = json.RawMessage("[" + string(trimmed) + "]")
		}
		toks, imgs, _ := e.inspectContent(rawOutput, false)
		tokens += toks
		images += imgs
	}

	// A replayed image_generation_call carries the generated image as bare base64 in
	// `result`: it is an image in context, not prompt text.
	skipResult := false
	if itemType == "image_generation_call" {
		if rawResult, ok := itemMap["result"]; ok && isNonNullJSON(rawResult) {
			images++
			skipResult = true
		}
	}

	// Bare typed content items inside Responses `input` arrays (without a wrapping `content`).
	skipImageURL := false
	skipText := false
	if !handledContent && itemType != "" {
		switch itemType {
		case "image_url", "image", "input_image", "computer_screenshot":
			images++
			skipImageURL = true
		case "text", "input_text":
			if rawText, ok := itemMap["text"]; ok && isNonNullJSON(rawText) {
				var txt string
				if json.Unmarshal(rawText, &txt) == nil {
					tokens += e.EstimateText(txt)
					if role == "" || role == "user" || role == "system" || role == "developer" {
						turnText = txt
					}
					skipText = true
				}
			}
		}
	}

	// Inspect all other non-content fields (OpenAI tool_calls, function_call, arguments,
	// reasoning_content, summary, name, call_id, etc.) conservatively so agentic payloads
	// are never undercounted. Item bookkeeping (`id`, `status`, `type`) is not prompt text,
	// and `encrypted_content` (replayed reasoning) is an opaque blob whose size says nothing
	// about its token cost.
	for k, v := range itemMap {
		if k == "role" || k == "content" || k == "output" || !isNonNullJSON(v) {
			continue
		}
		switch k {
		case "id", "status", "type", "encrypted_content":
			continue
		}
		if skipResult && k == "result" {
			continue
		}
		if skipImageURL && k == "image_url" {
			continue
		}
		if skipText && k == "text" {
			continue
		}
		tokens += e.estimateRawWithoutBase64(v)
	}
	return tokens, images, role, turnText
}

// inspectContent recursively inspects an OpenAI/Anthropic message content payload
// (string or array of content blocks, including nested tool_result or Responses
// function_call_output content arrays).
func (e *Estimator) inspectContent(raw json.RawMessage, collectUserText bool) (tokens int, images int, userText string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, 0, ""
	}
	var strContent string
	if err := json.Unmarshal(trimmed, &strContent); err == nil {
		if collectUserText {
			return e.EstimateText(strContent), 0, strContent
		}
		return e.EstimateText(strContent), 0, ""
	}

	var blocks []json.RawMessage
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return e.estimateRawWithoutBase64(trimmed), 0, ""
	}

	var turnBuf strings.Builder
	for _, blockRaw := range blocks {
		var hdr struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Thinking string          `json:"thinking"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
			Content  json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(blockRaw, &hdr); err != nil {
			tokens += e.estimateRawWithoutBase64(blockRaw)
			continue
		}
		switch hdr.Type {
		case "image_url", "image", "input_image", "computer_screenshot":
			images++
		case "text", "input_text", "output_text", "summary_text":
			if hdr.Text != "" {
				tokens += e.EstimateText(hdr.Text)
				if collectUserText {
					if turnBuf.Len() > 0 {
						turnBuf.WriteByte('\n')
					}
					turnBuf.WriteString(hdr.Text)
				}
			} else {
				tokens += e.estimateRawWithoutBase64(blockRaw)
			}
		case "thinking":
			if hdr.Thinking != "" {
				tokens += e.EstimateText(hdr.Thinking)
			} else {
				tokens += e.estimateRawWithoutBase64(blockRaw)
			}
		case "tool_use":
			// Estimate function name + JSON input arguments.
			tokens += e.EstimateText(hdr.Name) + e.estimateRawWithoutBase64(hdr.Input) + 4
		case "tool_result":
			// tool_result.content can be a string or a nested array of content blocks
			// (which may contain text AND nested image screenshots).
			if isNonNullJSON(hdr.Content) {
				subToks, subImgs, _ := e.inspectContent(hdr.Content, false)
				tokens += subToks + 4
				images += subImgs
			} else {
				tokens += e.estimateRawWithoutBase64(blockRaw)
			}
		default:
			// Conservative fallback for unknown/document/other block types:
			// estimate over raw JSON minus any embedded base64 payloads.
			tokens += e.estimateRawWithoutBase64(blockRaw)
		}
	}
	return tokens, images, turnBuf.String()
}

// nonEmptyJSONValue reports whether raw is present, non-null, and not an empty string.
func nonEmptyJSONValue(raw json.RawMessage) bool {
	if !isNonNullJSON(raw) {
		return false
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s) != ""
	}
	return true
}

// jsonStringOrID returns raw when it is a JSON string, or its `id` member when it is an
// object with a string `id`; "" otherwise. Surrounding whitespace is dropped.
func jsonStringOrID(raw json.RawMessage) string {
	if !isNonNullJSON(raw) {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return strings.TrimSpace(obj.ID)
	}
	return ""
}

// isItemReference reports whether a Responses input item is an `item_reference`, which
// points at an item stored by the upstream.
func isItemReference(raw json.RawMessage) bool {
	item := jsonObject(raw)
	if item == nil {
		return false
	}
	var typ string
	return json.Unmarshal(item["type"], &typ) == nil && typ == "item_reference"
}

// networkHostedTools returns the hosted tool types in tools that make the upstream itself
// reach the network: OpenAI web search (all versions) and remote MCP servers.
func networkHostedTools(tools []json.RawMessage) []string {
	var out []string
	for _, t := range tools {
		tool := jsonObject(t)
		if tool == nil {
			continue
		}
		var typ string
		if json.Unmarshal(tool["type"], &typ) != nil {
			continue
		}
		if typ == "mcp" || strings.HasPrefix(typ, "web_search") {
			out = append(out, typ)
		}
	}
	return out
}

// hasToolType reports whether tools has an entry of the given type.
func hasToolType(tools []json.RawMessage, want string) bool {
	for _, t := range tools {
		tool := jsonObject(t)
		if tool == nil {
			continue
		}
		var typ string
		if json.Unmarshal(tool["type"], &typ) == nil && typ == want {
			return true
		}
	}
	return false
}

// hostedToolTypes returns the distinct built-in tool types in tools, in first-use order:
// every non-empty `type` other than "function" and "custom".
func hostedToolTypes(tools []json.RawMessage) []string {
	var out []string
	for _, t := range tools {
		tool := jsonObject(t)
		if tool == nil {
			continue
		}
		var typ string
		if json.Unmarshal(tool["type"], &typ) != nil || typ == "" || typ == "function" || typ == "custom" {
			continue
		}
		if !slices.Contains(out, typ) {
			out = append(out, typ)
		}
	}
	return out
}

func (e *Estimator) estimateRawWithoutBase64(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	s := string(raw)
	if strings.Contains(s, ";base64,") {
		s = dataURIBase64Re.ReplaceAllString(s, "data:stripped;base64,")
	}
	if strings.Contains(s, `"data"`) {
		s = jsonBase64FieldRe.ReplaceAllString(s, `"data":""`)
	}
	return e.EstimateText(s)
}

func parseTolerantInt(raw json.RawMessage) int {
	if !isNonNullJSON(raw) {
		return 0
	}
	var i int
	if err := json.Unmarshal(raw, &i); err == nil {
		return i
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 && f <= math.MaxInt32 {
		return int(f)
	}
	return 0
}

func isNonNullJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// stripDataURIs replaces the payload of every base64 data URI in s, so excerpts sent to a
// classifier never carry embedded files.
func stripDataURIs(s string) string {
	if !strings.Contains(s, ";base64,") {
		return s
	}
	return dataURIBase64Re.ReplaceAllString(s, "data:stripped;base64,")
}

func buildClassifierExcerpt(userTurns []string, imageCount, toolCount, estTokens int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[metadata: est_input_tokens=%d, images=%d, tools=%d, user_turns=%d]\n", estTokens, imageCount, toolCount, len(userTurns))
	if len(userTurns) == 0 {
		return b.String()
	}
	// Strip before truncating, so a cut cannot leave half a payload behind.
	last := stripDataURIs(userTurns[len(userTurns)-1])
	if len(userTurns) > 1 {
		first := truncateMiddle(stripDataURIs(userTurns[0]), maxClassifierExcerptLen/3)
		b.WriteString("First user turn:\n")
		b.WriteString(first)
		b.WriteString("\n\nLatest user turn:\n")
		b.WriteString(truncateMiddle(last, (maxClassifierExcerptLen*2)/3))
	} else {
		b.WriteString("User prompt:\n")
		b.WriteString(truncateMiddle(last, maxClassifierExcerptLen))
	}
	return b.String()
}

// truncateMiddle truncates s on valid UTF-8 rune boundaries so multibyte
// sequences are never split mid-character.
func truncateMiddle(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	head := maxRunes * 2 / 3
	tail := maxRunes - head
	return string(runes[:head]) + "\n...[truncated]...\n" + string(runes[len(runes)-tail:])
}
