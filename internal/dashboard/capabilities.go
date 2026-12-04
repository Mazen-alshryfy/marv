package dashboard

import "github.com/mwpastore/marv/internal/config"

// missingCapabilities lists the nil (unknown) capability attributes for a model
// with each attribute classified as auto-discoverable for the provider type or
// manual-config-only. A nil caps pointer reports all 8 attributes as missing.
func missingCapabilities(providerType string, caps *config.Capabilities) []AttrGap {
	// A model known to have no reasoning support cannot declare thinking levels,
	// so a gap there would be un-clearable noise: only flag it when reasoning is
	// unknown or true.
	reasoningOff := caps != nil && caps.Reasoning != nil && !*caps.Reasoning
	checks := []struct {
		name    string
		missing bool
	}{
		{"vision", caps == nil || caps.Vision == nil},
		{"tools", caps == nil || caps.Tools == nil},
		{"structured_outputs", caps == nil || caps.StructuredOutputs == nil},
		{"reasoning", caps == nil || caps.Reasoning == nil},
		{"thinking_levels", !reasoningOff && (caps == nil || len(caps.ThinkingLevels) == 0)},
		{"context_window", caps == nil || caps.ContextWindow == nil},
		{"max_input_tokens", caps == nil || caps.MaxInputTokens == nil},
		{"max_output_tokens", caps == nil || caps.MaxOutputTokens == nil},
	}

	var out []AttrGap
	for _, c := range checks {
		if c.missing {
			out = append(out, AttrGap{
				Name:         c.name,
				Discoverable: isCapabilityDiscoverable(providerType, c.name),
			})
		}
	}
	return out
}

func isCapabilityDiscoverable(providerType, name string) bool {
	switch providerType {
	case "llamacpp", "strata":
		return name == "vision" || name == "context_window" || name == "max_input_tokens"
	case "vllm":
		return name == "context_window" || name == "max_input_tokens"
	default:
		return false
	}
}

// tableFilledCapabilities lists the attributes whose value came from the
// embedded capability table, in config.CapabilityFields order.
func tableFilledCapabilities(src config.CapabilityProvenance) []TableAttr {
	var out []TableAttr
	for _, name := range config.CapabilityFields {
		if s, ok := src[name]; ok && s.Kind == config.SourceEmbeddedTable {
			out = append(out, TableAttr{Name: name, Rule: s.Rule, URL: s.URL})
		}
	}
	return out
}
