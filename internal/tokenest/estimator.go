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
			estTokens += 4 + e.estimateTextWithoutBase64(strInput)
			if strInput != "" {
				userTurns = append(userTurns, strInput)
			}
		} else {
			var items []json.RawMessage
			if json.Unmarshal(rawInput, &items) == nil {
				for _, itemRaw := range items {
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
		return 4 + e.estimateTextWithoutBase64(strItem), 0, "user", strItem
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
	// (string, content-part array, or screenshot object).
	if rawOutput, ok := itemMap["output"]; ok && isNonNullJSON(rawOutput) {
		toks, imgs, _ := e.inspectContent(rawOutput, false)
		tokens += toks
		images += imgs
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
					tokens += e.estimateTextWithoutBase64(txt)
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
	// are never undercounted.
	for k, v := range itemMap {
		if k == "role" || k == "content" || k == "output" || !isNonNullJSON(v) {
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
// (string, single content object, or array of content blocks, including nested tool_result
// or Responses function_call_output content arrays).
func (e *Estimator) inspectContent(raw json.RawMessage, collectUserText bool) (tokens int, images int, userText string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, 0, ""
	}
	var strContent string
	if err := json.Unmarshal(trimmed, &strContent); err == nil {
		if collectUserText {
			return e.estimateTextWithoutBase64(strContent), 0, strContent
		}
		return e.estimateTextWithoutBase64(strContent), 0, ""
	}

	var blocks []json.RawMessage
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		// Handle single-object content payloads (e.g. Responses computer_call_output
		// `output: {"type": "computer_screenshot", "image_url": "..."}`).
		if len(trimmed) > 0 && trimmed[0] == '{' {
			blocks = []json.RawMessage{trimmed}
		} else {
			return e.estimateRawWithoutBase64(trimmed), 0, ""
		}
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
				tokens += e.estimateTextWithoutBase64(hdr.Text)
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

func (e *Estimator) estimateTextWithoutBase64(s string) int {
	if s == "" {
		return 0
	}
	if strings.Contains(s, ";base64,") {
		s = dataURIBase64Re.ReplaceAllString(s, "data:stripped;base64,")
	}
	return e.EstimateText(s)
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

func buildClassifierExcerpt(userTurns []string, imageCount, toolCount, estTokens int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[metadata: est_input_tokens=%d, images=%d, tools=%d, user_turns=%d]\n", estTokens, imageCount, toolCount, len(userTurns))
	if len(userTurns) == 0 {
		return b.String()
	}
	last := userTurns[len(userTurns)-1]
	if len(userTurns) > 1 {
		first := truncateMiddle(userTurns[0], maxClassifierExcerptLen/3)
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
