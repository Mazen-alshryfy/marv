package tokenest

import (
	"bytes"
	"crypto/sha256"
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
	// SessionHint is extracted from prompt_cache_key, metadata.session_id, or a hash of the first user turn.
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

// InspectBody parses minimal structural metadata from an OpenAI or Anthropic JSON request body.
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
	if maxComp := parseTolerantInt(top["max_completion_tokens"]); maxComp > 0 {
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

	if rf, ok := top["response_format"]; ok && isNonNullJSON(rf) {
		if strings.Contains(string(rf), "json_schema") {
			ins.Capabilities.HasStructuredOutput = true
		}
	}

	imageCount := 0
	estTokens := 0
	var userTurns []string
	var systemParts []string

	if rawSystem, ok := top["system"]; ok && isNonNullJSON(rawSystem) {
		estTokens += e.estimateRawWithoutBase64(rawSystem)
		systemParts = append(systemParts, string(bytes.TrimSpace(rawSystem)))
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
		var msgMap map[string]json.RawMessage
		if err := json.Unmarshal(msgRaw, &msgMap); err != nil {
			estTokens += e.estimateRawWithoutBase64(msgRaw)
			continue
		}
		// Small per-message framing overhead.
		estTokens += 4

		var role string
		if rawRole, ok := msgMap["role"]; ok {
			_ = json.Unmarshal(rawRole, &role)
		}

		// Inspect content (string or array of blocks).
		if rawContent, ok := msgMap["content"]; ok && isNonNullJSON(rawContent) {
			collectText := role == "user" || role == "system" || role == "developer"
			toks, imgs, turnText := e.inspectContent(rawContent, collectText)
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

		// Inspect all other non-content message fields (OpenAI tool_calls, function_call,
		// reasoning_content, name, tool_call_id, etc.) conservatively so agentic payloads
		// are never undercounted.
		for k, v := range msgMap {
			if k == "role" || k == "content" || !isNonNullJSON(v) {
				continue
			}
			estTokens += e.estimateRawWithoutBase64(v)
		}
	}

	if imageCount > 0 {
		ins.Capabilities.HasImages = true
	}
	ins.Capabilities.EstimatedInputTokens = estTokens + imageCount*defaultImageTokenBudget
	ins.ClassifierExcerpt = buildClassifierExcerpt(userTurns, imageCount, len(tools)+len(functions), ins.Capabilities.EstimatedInputTokens)
	ins.UserTurns = len(userTurns)

	// Session hint hierarchy: hashed prompt_cache_key -> hashed metadata.session_id ->
	// multi-turn prefix hash (requires >=2 user turns and mixes in system prompt to avoid
	// accidental pin sharing across unrelated single-turn or generic opening prompts).
	var promptCacheKey string
	if rawPCK, ok := top["prompt_cache_key"]; ok && isNonNullJSON(rawPCK) {
		_ = json.Unmarshal(rawPCK, &promptCacheKey)
	}
	var metaSessionID string
	if rawMeta, ok := top["metadata"]; ok && isNonNullJSON(rawMeta) {
		var meta map[string]any
		if json.Unmarshal(rawMeta, &meta) == nil {
			if sid, ok := meta["session_id"].(string); ok {
				metaSessionID = sid
			}
		}
	}
	if promptCacheKey != "" {
		h := sha256.Sum256([]byte(promptCacheKey))
		ins.SessionHint = "pck:" + hex.EncodeToString(h[:16])
	} else if metaSessionID != "" {
		h := sha256.Sum256([]byte(metaSessionID))
		ins.SessionHint = "meta:" + hex.EncodeToString(h[:16])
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

// inspectContent recursively inspects an OpenAI/Anthropic message content payload
// (string or array of content blocks, including nested tool_result content arrays).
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
		case "image_url", "image", "input_image":
			images++
		case "text", "input_text":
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
