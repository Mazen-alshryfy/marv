package config

// CapabilitySourceKind names the layer a capability value came from. The
// values are stable strings: they appear in the dashboard state document and
// in decision records.
type CapabilitySourceKind string

const (
	// SourceEmbeddedTable is marv's offline capability table
	// (internal/catalog/capabilities_table.yaml). Rule and URL are set.
	SourceEmbeddedTable CapabilitySourceKind = "embedded_table"
	// SourceProviderDefault is providers.<id>.default_capabilities.
	SourceProviderDefault CapabilitySourceKind = "provider_default"
	// SourceDiscovery is runtime metadata read from the upstream server
	// (llama.cpp /props, vLLM max_model_len).
	SourceDiscovery CapabilitySourceKind = "discovery"
	// SourceModelConfig is providers.<id>.models.<model>.capabilities.
	SourceModelConfig CapabilitySourceKind = "model_config"
)

// CapabilitySource records where one capability value came from. A later
// source (for example a vendor model-metadata API) is a new Kind; Rule and URL
// are free for any source that can cite one.
type CapabilitySource struct {
	Kind CapabilitySourceKind `json:"source"`
	// Rule is the embedded-table rule that matched (its `match` pattern).
	Rule string `json:"rule,omitempty"`
	// URL is the citation for the value (the table rule's `source:`).
	URL string `json:"url,omitempty"`
}

// CapabilityProvenance maps a capability field name (its YAML key, e.g.
// "max_output_tokens") to the source of its current value. Fields that are
// unknown (nil) have no entry. Treat a provenance map as immutable once built.
type CapabilityProvenance map[string]CapabilitySource

// Source returns the source of field, or nil when none is recorded.
func (p CapabilityProvenance) Source(field string) *CapabilitySource {
	if s, ok := p[field]; ok {
		return &s
	}
	return nil
}

// CapabilityFields lists the capability field names in declaration order.
var CapabilityFields = []string{
	"vision",
	"tools",
	"structured_outputs",
	"reasoning",
	"thinking_levels",
	"context_window",
	"max_input_tokens",
	"max_output_tokens",
	"thinking_form",
	"sampling_params",
	"output_limit_field",
	"responses_api",
	"hosted_tools",
}

// SetFields returns the names of the fields c sets (non-nil), in
// CapabilityFields order.
func (c *Capabilities) SetFields() []string {
	if c == nil {
		return nil
	}
	set := [...]bool{
		c.Vision != nil,
		c.Tools != nil,
		c.StructuredOutputs != nil,
		c.Reasoning != nil,
		len(c.ThinkingLevels) > 0,
		c.ContextWindow != nil,
		c.MaxInputTokens != nil,
		c.MaxOutputTokens != nil,
		c.ThinkingForm != "",
		c.SamplingParams != nil,
		c.OutputLimitField != "",
		c.ResponsesAPI != nil,
		c.HostedTools != nil,
	}
	var out []string
	for i, ok := range set {
		if ok {
			out = append(out, CapabilityFields[i])
		}
	}
	return out
}

// MergeTraced is Merge that also carries provenance: every field override sets
// is attributed to src in the returned map, and the other fields keep their
// entry from prov. prov is not modified.
func (c *Capabilities) MergeTraced(prov CapabilityProvenance, override *Capabilities, src CapabilitySource) (*Capabilities, CapabilityProvenance) {
	out := c.Merge(override)
	fields := override.SetFields()
	if len(fields) == 0 {
		return out, prov
	}
	next := make(CapabilityProvenance, len(prov)+len(fields))
	for k, v := range prov {
		next[k] = v
	}
	for _, f := range fields {
		next[f] = src
	}
	return out, next
}
