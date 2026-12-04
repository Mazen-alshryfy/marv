package catalog

import (
	"encoding/json"
	"slices"

	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/thinking"
)

// Vendor model-list metadata discovered from /v1/models-family endpoints
// (issue #34). Some hosted vendors publish per-model limits and capability
// flags on their own model list; marv reads them at discovery time instead of
// relying on the embedded table alone. Discovered values rank above the table
// in resolveCaps, so a vendor row can only ever be overridden here, never the
// reverse.

// capabilitySupport is Anthropic's wrapper object around each boolean support
// flag ("keys are always present for all known capabilities" per the Models
// API reference); pointers distinguish "not stated" from "stated false".
type capabilitySupport struct {
	Supported bool `json:"supported"`
}

// anthropicModelCapabilities is the subset of Anthropic's ModelCapabilities
// object marv maps today. The API states more (batch, citations,
// code_execution, context_management, pdf_input, server_tools); nothing else
// lines up with current Capabilities fields (issue #34).
type anthropicModelCapabilities struct {
	ImageInput        *capabilitySupport     `json:"image_input"`
	StructuredOutputs *capabilitySupport     `json:"structured_outputs"`
	Effort            *anthropicEffortStates `json:"effort"`
	Thinking          *struct {
		Supported bool `json:"supported"`
	} `json:"thinking"`
}

// anthropicEffortStates mirrors the effort (reasoning_effort) capability:
// per-level flags under an overall support gate. There is no "minimal" on
// Anthropic's scale.
type anthropicEffortStates struct {
	Supported bool               `json:"supported"`
	Low       *capabilitySupport `json:"low"`
	Medium    *capabilitySupport `json:"medium"`
	High      *capabilitySupport `json:"high"`
	XHigh     *capabilitySupport `json:"xhigh"`
	Max       *capabilitySupport `json:"max"`
}

// canonicalThinkingLevels filters candidate level names down to the canonical
// scale, emitted in scale order. "none" is dropped even when upstream lists
// it: asking for no thinking stays an explicit request-level decision, so a
// discovered set must never carry it (spec §Thinking Levels).
func canonicalThinkingLevels(candidates []string) []string {
	if len(candidates) == 0 {
		return nil
	}
	allowed := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		allowed[c] = true
	}
	var out []string
	for _, level := range thinking.Scale {
		if level != "none" && allowed[level] {
			out = append(out, level)
		}
	}
	return out
}

// openRouterReasoning is the reasoning object OpenRouter attaches to each
// model: mandatory/default flags plus the effort levels it accepts.
type openRouterReasoning struct {
	SupportedEfforts []string `json:"supported_efforts"`
}

// looksLikeOpenRouterModelsList reports whether body is an OpenRouter-style
// model list. Recognition is by response shape, not base URL: any provider
// pointed at openrouter.ai (or a mirror) answers with entries carrying
// top_provider / architecture / canonical_slug objects no other served
// upstream emits. An empty or non-envelope body is not OpenRouter; the generic
// parser handles it.
func looksLikeOpenRouterModelsList(body []byte) bool {
	var envelope struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || len(envelope.Data) == 0 {
		return false
	}
	for _, key := range [...]string{"top_provider", "architecture", "canonical_slug"} {
		if _, ok := envelope.Data[0][key]; ok {
			return true
		}
	}
	return false
}

// parseOpenRouterModelsResponse maps OpenRouter's GET /api/v1/models entries:
//
//   - context_length -> ContextWindow (falling back to top_provider.context_length)
//   - top_provider.max_completion_tokens -> MaxOutputTokens
//   - architecture.input_modalities containing "image" -> Vision (and false when
//     the entry enumerates modalities without image: that enumeration is
//     exhaustive for input, unlike supported_parameters)
//   - supported_parameters presence -> Tools / StructuredOutputs / Reasoning
//
// Map-only rules elsewhere stand: max_input_tokens is never derived (OpenRouter
// publishes the total window and max completion, not a separate input maximum),
// and the boolean parameter flags are set true ONLY when positively listed —
// absence stays unknown (nil) rather than false, because marv's checks are
// fail-open on nil and an under-reported parameter must not reject traffic.
// The table (or per-model config) may still state a false the list omits.
func parseOpenRouterModelsResponse(body []byte) (models map[string]*discoveredModel, hasMore bool, lastID string, err error) {
	var envelope struct {
		Data []struct {
			ID           string `json:"id"` // OpenRouter uses both "id" and "canonical_slug"; id is the routing ID
			ContextLen   int    `json:"context_length"`
			Architecture *struct {
				InputModalities []string `json:"input_modalities"`
			} `json:"architecture"`
			TopProvider *struct {
				ContextLength       int `json:"context_length"`
				MaxCompletionTokens int `json:"max_completion_tokens"`
			} `json:"top_provider"`
			SupportedParameters []string             `json:"supported_parameters"`
			Reasoning           *openRouterReasoning `json:"reasoning"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, false, "", err
	}
	out := make(map[string]*discoveredModel, len(envelope.Data))
	for _, item := range envelope.Data {
		if item.ID == "" {
			continue
		}
		caps := &config.Capabilities{}
		ctxWindow := item.ContextLen
		if ctxWindow == 0 && item.TopProvider != nil {
			ctxWindow = item.TopProvider.ContextLength
		}
		if ctxWindow > 0 {
			n := ctxWindow
			caps.ContextWindow = &n
		}
		if item.TopProvider != nil && item.TopProvider.MaxCompletionTokens > 0 {
			n := item.TopProvider.MaxCompletionTokens
			caps.MaxOutputTokens = &n
		}
		if item.Architecture != nil && len(item.Architecture.InputModalities) > 0 {
			vision := slices.Contains(item.Architecture.InputModalities, "image")
			caps.Vision = &vision
		}
		if slices.Contains(item.SupportedParameters, "tools") {
			v := true
			caps.Tools = &v
		}
		if slices.Contains(item.SupportedParameters, "structured_outputs") {
			v := true
			caps.StructuredOutputs = &v
		}
		if slices.Contains(item.SupportedParameters, "reasoning") ||
			slices.Contains(item.SupportedParameters, "reasoning_effort") ||
			slices.Contains(item.SupportedParameters, "include_reasoning") {
			v := true
			caps.Reasoning = &v
		}
		if item.Reasoning != nil {
			if levels := canonicalThinkingLevels(item.Reasoning.SupportedEfforts); len(levels) > 0 {
				caps.ThinkingLevels = levels
			}
		}
		var discovered *config.Capabilities
		if caps.ContextWindow != nil || caps.MaxInputTokens != nil || caps.MaxOutputTokens != nil ||
			caps.Vision != nil || caps.Tools != nil || caps.StructuredOutputs != nil || caps.Reasoning != nil ||
			len(caps.ThinkingLevels) > 0 {
			discovered = caps
		}
		out[item.ID] = &discoveredModel{
			upstreamID:   item.ID,
			capabilities: discovered,
		}
		lastID = item.ID
	}
	// OpenRouter returns the full list in one response (no cursor pagination).
	return out, false, lastID, nil
}
