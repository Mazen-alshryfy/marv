package catalog

import (
	"encoding/json"
	"slices"

	"github.com/mwpastore/marv/internal/config"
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
// code_execution, context_management, effort, pdf_input, server_tools);
// effort levels could seed ThinkingLevels later, but only thinking.supported /
// image_input / structured_outputs line up with current Capabilities fields
// (issue #34).
type anthropicModelCapabilities struct {
	ImageInput        *capabilitySupport `json:"image_input"`
	StructuredOutputs *capabilitySupport `json:"structured_outputs"`
	Thinking          *struct {
		Supported bool `json:"supported"`
	} `json:"thinking"`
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
			SupportedParameters []string `json:"supported_parameters"`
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
		var discovered *config.Capabilities
		if caps.ContextWindow != nil || caps.MaxInputTokens != nil || caps.MaxOutputTokens != nil ||
			caps.Vision != nil || caps.Tools != nil || caps.StructuredOutputs != nil || caps.Reasoning != nil {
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
