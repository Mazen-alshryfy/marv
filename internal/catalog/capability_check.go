package catalog

import (
	"fmt"

	"github.com/mwpastore/marv/internal/config"
)

// CapabilityError is a capability check failure: a capability or token limit
// that is known to be insufficient for the request.
//
// Error() is client-facing (it becomes the 400 body when a request names the
// model directly). It says what kind of source the value came from and, for the
// embedded table, how an operator can override it, but never names the
// provider, the upstream model or the matched table rule: for an aliased model
// the rule would reveal the upstream ID. Operator-facing surfaces (decision
// record, dashboard) read Field and Source for the rule and its source URL.
type CapabilityError struct {
	// Field is the capability field that failed, e.g. "max_output_tokens".
	Field string
	// Detail is the check's message without the provenance note.
	Detail string
	// Source is where the failing value came from; nil when not recorded.
	Source *config.CapabilitySource
}

func (e *CapabilityError) Error() string {
	return e.Detail + clientSourceNote(e.Field, e.Source)
}

// clientSourceNote is the client-safe provenance suffix for a rejection.
func clientSourceNote(field string, src *config.CapabilitySource) string {
	if src == nil {
		return ""
	}
	switch src.Kind {
	case config.SourceEmbeddedTable:
		return fmt.Sprintf(" (%s comes from marv's built-in capability table; an operator can override it in the model's capabilities config or turn the table off with embedded_capabilities: false)", field)
	case config.SourceProviderDefault, config.SourceModelConfig:
		return fmt.Sprintf(" (%s is set in marv's config)", field)
	case config.SourceDiscovery:
		return fmt.Sprintf(" (%s was discovered from the upstream server)", field)
	default:
		return ""
	}
}

// CheckCapabilities evaluates fail-open capability compatibility per spec v0.3:
// returns an error ONLY when a capability or token limit is KNOWN (non-nil) to be insufficient.
func CheckCapabilities(caps *config.Capabilities, reqNeeds RequestCapabilities) error {
	return CheckCapabilitiesWithSources(caps, nil, reqNeeds)
}

// CheckCapabilitiesWithSources is CheckCapabilities with the provenance of caps
// (ModelEntry.CapabilitySources): a failure is a *CapabilityError naming the
// source of the failing value. Provenance never changes the outcome.
func CheckCapabilitiesWithSources(caps *config.Capabilities, sources config.CapabilityProvenance, reqNeeds RequestCapabilities) error {
	if caps == nil {
		return nil // fail-open when completely unknown
	}
	fail := func(field, detail string) error {
		return &CapabilityError{Field: field, Detail: detail, Source: sources.Source(field)}
	}
	if reqNeeds.HasImages && caps.Vision != nil && !*caps.Vision {
		return fail("vision", "model does not support vision")
	}
	if reqNeeds.HasTools && caps.Tools != nil && !*caps.Tools {
		return fail("tools", "model does not support tool calling")
	}
	if reqNeeds.HasStructuredOutput && caps.StructuredOutputs != nil && !*caps.StructuredOutputs {
		return fail("structured_outputs", "model does not support structured outputs")
	}
	if reqNeeds.ResponsesAPI && caps.ResponsesAPI != nil && !*caps.ResponsesAPI {
		return fail("responses_api", "model is not served through the OpenAI Responses API")
	}
	if reqNeeds.ResponsesAPI && caps.HostedTools != nil {
		for _, t := range reqNeeds.HostedTools {
			if !config.SupportsHostedTool(*caps.HostedTools, t) {
				return fail("hosted_tools", fmt.Sprintf("model does not support the hosted tool %q", truncateToolType(t)))
			}
		}
	}
	if reqNeeds.RequestedMaxOutput > 0 && caps.MaxOutputTokens != nil && reqNeeds.RequestedMaxOutput > *caps.MaxOutputTokens {
		return fail("max_output_tokens", fmt.Sprintf("requested max_tokens (%d) exceed max_output_tokens (%d)", reqNeeds.RequestedMaxOutput, *caps.MaxOutputTokens))
	}
	if reqNeeds.EstimatedInputTokens > 0 {
		if caps.MaxInputTokens != nil && reqNeeds.EstimatedInputTokens > *caps.MaxInputTokens {
			return fail("max_input_tokens", fmt.Sprintf("estimated input tokens (%d) exceed max_input_tokens (%d)", reqNeeds.EstimatedInputTokens, *caps.MaxInputTokens))
		}
		if caps.ContextWindow != nil {
			total := reqNeeds.EstimatedInputTokens + reqNeeds.RequestedMaxOutput
			if total > *caps.ContextWindow {
				return fail("context_window", fmt.Sprintf("estimated total tokens (%d) exceed context_window (%d)", total, *caps.ContextWindow))
			}
		}
	}
	return nil
}

// truncateToolType bounds a client-supplied tool type echoed in an error to 64
// characters, cutting on a character boundary.
func truncateToolType(t string) string {
	const max = 64
	n := 0
	for i := range t {
		if n == max {
			return t[:i] + "..."
		}
		n++
	}
	return t
}
