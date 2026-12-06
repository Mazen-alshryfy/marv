package config

import (
	"reflect"
	"testing"
)

func TestCapabilitiesSetFields(t *testing.T) {
	b, n := true, 1
	if got := (*Capabilities)(nil).SetFields(); got != nil {
		t.Fatalf("nil caps: want no fields, got %v", got)
	}
	all := &Capabilities{
		Vision: &b, Tools: &b, StructuredOutputs: &b, Reasoning: &b, ThinkingLevels: []string{"low"},
		ContextWindow: &n, MaxInputTokens: &n, MaxOutputTokens: &n,
		ThinkingForm: ThinkingFormAdaptive, SamplingParams: &b, OutputLimitField: OutputLimitMaxTokens,
		ResponsesAPI: &b, HostedTools: &[]string{},
	}
	if got := all.SetFields(); !reflect.DeepEqual(got, CapabilityFields) {
		t.Fatalf("all set: want %v, got %v", CapabilityFields, got)
	}
	if got := (&Capabilities{Tools: &b, MaxOutputTokens: &n}).SetFields(); !reflect.DeepEqual(got, []string{"tools", "max_output_tokens"}) {
		t.Fatalf("partial: got %v", got)
	}
}

// MergeTraced must merge exactly like Merge and attribute each field the
// override sets (and only those) to the override's source.
func TestMergeTracedAttributesOverrideFields(t *testing.T) {
	yes, no, big, small := true, false, 200000, 4096
	table := CapabilitySource{Kind: SourceEmbeddedTable, Rule: "gpt-x", URL: "https://example.test/gpt-x"}
	cfgSrc := CapabilitySource{Kind: SourceModelConfig}

	base, prov := (*Capabilities)(nil).MergeTraced(nil, &Capabilities{Vision: &yes, Tools: &yes, MaxOutputTokens: &big}, table)
	want := CapabilityProvenance{"vision": table, "tools": table, "max_output_tokens": table}
	if !reflect.DeepEqual(prov, want) {
		t.Fatalf("table layer provenance: got %+v", prov)
	}

	override := &Capabilities{Vision: &no, MaxOutputTokens: &small}
	merged, prov2 := base.MergeTraced(prov, override, cfgSrc)
	if !reflect.DeepEqual(merged, base.Merge(override)) {
		t.Fatalf("MergeTraced caps differ from Merge: %+v vs %+v", merged, base.Merge(override))
	}
	want2 := CapabilityProvenance{"vision": cfgSrc, "tools": table, "max_output_tokens": cfgSrc}
	if !reflect.DeepEqual(prov2, want2) {
		t.Fatalf("override provenance: got %+v", prov2)
	}
	// The input map is not modified.
	if !reflect.DeepEqual(prov, want) {
		t.Fatalf("MergeTraced mutated its input provenance: %+v", prov)
	}
	// A nil override keeps provenance as is.
	if _, p := merged.MergeTraced(prov2, nil, CapabilitySource{Kind: SourceDiscovery}); !reflect.DeepEqual(p, want2) {
		t.Fatalf("nil override changed provenance: %+v", p)
	}
	if prov2.Source("reasoning") != nil {
		t.Fatalf("unset field must have no source")
	}
	if s := prov2.Source("tools"); s == nil || s.Rule != "gpt-x" {
		t.Fatalf("Source(tools) = %+v", s)
	}
}
