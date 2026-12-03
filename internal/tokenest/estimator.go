package tokenest

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/infinigence/tokenestimate"
	"github.com/mwpastore/marv/internal/catalog"
)

const (
	defaultImageTokenBudget = 1200
	maxClassifierExcerptLen = 4000 // chars sent to small classifier models
)

// Inspection holds lightweight request metadata extracted prior to routing.
type Inspection struct {
	Model        string
	Stream       bool
	Capabilities catalog.RequestCapabilities
	// ClassifierExcerpt is a bounded, text-only projection safe to feed to small classifiers.
	ClassifierExcerpt string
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
func (e *Estimator) InspectBody(body []byte) (Inspection, error) {
	var raw struct {
		Model               string            `json:"model"`
		Stream              bool              `json:"stream"`
		MaxTokens           int               `json:"max_tokens"`
		MaxCompletionTokens int               `json:"max_completion_tokens"`
		System              json.RawMessage   `json:"system"`
		Messages            []json.RawMessage `json:"messages"`
		Tools               []json.RawMessage `json:"tools"`
		ResponseFormat      json.RawMessage   `json:"response_format"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return Inspection{}, fmt.Errorf("parse request json: %w", err)
	}

	var ins Inspection
	ins.Model = raw.Model
	ins.Stream = raw.Stream
	if raw.MaxCompletionTokens > 0 {
		ins.Capabilities.RequestedMaxOutput = raw.MaxCompletionTokens
	} else if raw.MaxTokens > 0 {
		ins.Capabilities.RequestedMaxOutput = raw.MaxTokens
	}
	ins.Capabilities.HasTools = len(raw.Tools) > 0
	if len(raw.ResponseFormat) > 0 && string(raw.ResponseFormat) != "null" {
		if strings.Contains(string(raw.ResponseFormat), "json_schema") {
			ins.Capabilities.HasStructuredOutput = true
		}
	}

	imageCount := 0
	estTokens := 0
	var userTurns []string

	if len(raw.System) > 0 && string(raw.System) != "null" {
		estTokens += e.EstimateText(string(raw.System))
	}
	for _, t := range raw.Tools {
		estTokens += e.EstimateText(string(t))
	}

	for _, msgRaw := range raw.Messages {
		var msg struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(msgRaw, &msg); err != nil {
			estTokens += e.EstimateText(string(msgRaw))
			continue
		}
		// Small per-message framing overhead.
		estTokens += 4

		var strContent string
		if err := json.Unmarshal(msg.Content, &strContent); err == nil {
			estTokens += e.EstimateText(strContent)
			if msg.Role == "user" && strContent != "" {
				userTurns = append(userTurns, strContent)
			}
			continue
		}
		// Array of content blocks (OpenAI multimodal or Anthropic blocks).
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(msg.Content, &blocks); err == nil {
			var turnBuf strings.Builder
			for _, b := range blocks {
				switch b.Type {
				case "image_url", "image", "input_image":
					imageCount++
					ins.Capabilities.HasImages = true
				default:
					if b.Text != "" {
						estTokens += e.EstimateText(b.Text)
						if msg.Role == "user" {
							if turnBuf.Len() > 0 {
								turnBuf.WriteByte('\n')
							}
							turnBuf.WriteString(b.Text)
						}
					}
				}
			}
			if turnBuf.Len() > 0 {
				userTurns = append(userTurns, turnBuf.String())
			}
		} else {
			estTokens += e.EstimateText(string(msg.Content))
		}
	}

	ins.Capabilities.EstimatedInputTokens = estTokens + imageCount*defaultImageTokenBudget
	ins.ClassifierExcerpt = buildClassifierExcerpt(userTurns, imageCount, len(raw.Tools), ins.Capabilities.EstimatedInputTokens)
	return ins, nil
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

func truncateMiddle(s string, maxChars int) string {
	if len(s) <= maxChars {
		return s
	}
	head := maxChars * 2 / 3
	tail := maxChars - head
	return s[:head] + "\n...[truncated]...\n" + s[len(s)-tail:]
}
