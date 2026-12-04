package catalog

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mwpastore/marv/internal/config"
)

func boolPtr(b bool) *bool { return &b }

// resolveCaps records, per field, the layer that set the final value; table
// values name the rule and its source URL, and token limits the table loses as
// a set carry no table provenance.
func TestResolveCapsProvenance(t *testing.T) {
	const rule = "{claude-haiku-4-5,claude-haiku-4-5-????????,claude-haiku-4-5@????????}"
	const url = "https://platform.claude.com/docs/en/about-claude/models/overview"
	table := config.CapabilitySource{Kind: config.SourceEmbeddedTable, Rule: rule, URL: url}

	// Table only.
	_, prov := resolveCaps(&config.ProviderConfig{}, "claude-haiku-4-5", "claude-haiku-4-5-20251001", nil)
	for _, f := range []string{"vision", "tools", "structured_outputs", "reasoning", "context_window", "max_output_tokens"} {
		if got := prov[f]; got != table {
			t.Errorf("table only: %s source = %+v, want %+v", f, got, table)
		}
	}
	if _, ok := prov["max_input_tokens"]; ok {
		t.Errorf("table only: max_input_tokens is unset, so it must have no source")
	}

	// Each layer above the table takes the fields it sets.
	p := &config.ProviderConfig{
		DefaultCapabilities: &config.Capabilities{Tools: boolPtr(false)},
		Models: map[string]*config.ModelOverrideCfg{
			"claude-haiku-4-5": {Capabilities: &config.Capabilities{MaxOutputTokens: intp(8192), Tools: boolPtr(true)}},
		},
	}
	discovered := &config.Capabilities{ContextWindow: intp(100000)}
	caps, prov := resolveCaps(p, "claude-haiku-4-5", "claude-haiku-4-5", discovered)
	want := map[string]config.CapabilitySourceKind{
		"vision":             config.SourceEmbeddedTable,
		"structured_outputs": config.SourceEmbeddedTable,
		"reasoning":          config.SourceEmbeddedTable,
		"tools":              config.SourceModelConfig,
		"context_window":     config.SourceDiscovery,
		"max_output_tokens":  config.SourceModelConfig,
	}
	if len(prov) != len(want) {
		t.Errorf("layered: got %d sources %+v, want %d", len(prov), prov, len(want))
	}
	for f, k := range want {
		if prov[f].Kind != k {
			t.Errorf("layered: %s source = %q, want %q", f, prov[f].Kind, k)
		}
	}
	if prov["vision"].Rule != rule || prov["vision"].URL != url {
		t.Errorf("layered: table field lost its rule/url: %+v", prov["vision"])
	}
	// Every known field has a source and every source a known field.
	for _, f := range caps.SetFields() {
		if _, ok := prov[f]; !ok {
			t.Errorf("layered: %s is set but has no source", f)
		}
	}

	// Provider default only.
	_, prov = resolveCaps(&config.ProviderConfig{DefaultCapabilities: &config.Capabilities{Vision: boolPtr(false)}}, "x", "custom-model", nil)
	if len(prov) != 1 || prov["vision"].Kind != config.SourceProviderDefault {
		t.Errorf("provider default: got %+v", prov)
	}

	// Table off: nothing from the table.
	off := false
	_, prov = resolveCaps(&config.ProviderConfig{EmbeddedCapabilities: &off}, "gpt-4.1", "gpt-4.1", nil)
	if len(prov) != 0 {
		t.Errorf("embedded_capabilities: false: want no sources, got %+v", prov)
	}
}

// The client-facing text names the kind of source and, for the table, how an
// operator overrides it, but never the rule (which reveals the upstream ID of an
// aliased model). Provenance never changes the outcome.
func TestCheckCapabilitiesWithSourcesErrorText(t *testing.T) {
	caps, prov := resolveCaps(&config.ProviderConfig{}, "my-alias", "claude-haiku-4-5", nil)
	req := RequestCapabilities{RequestedMaxOutput: 100000}

	plain := CheckCapabilities(caps, req)
	err := CheckCapabilitiesWithSources(caps, prov, req)
	if plain == nil || err == nil {
		t.Fatalf("over-limit request must fail: plain=%v traced=%v", plain, err)
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, plain.Error()) {
		t.Errorf("traced message must extend the plain one: %q vs %q", msg, plain.Error())
	}
	for _, s := range []string{"max_output_tokens comes from marv's built-in capability table", "embedded_capabilities: false"} {
		if !strings.Contains(msg, s) {
			t.Errorf("message %q missing %q", msg, s)
		}
	}
	for _, s := range []string{"haiku", "claude", "http", "my-alias"} {
		if strings.Contains(strings.ToLower(msg), s) {
			t.Errorf("client-facing message %q leaks %q", msg, s)
		}
	}
	var ce *CapabilityError
	if !errors.As(err, &ce) || ce.Field != "max_output_tokens" || ce.Source == nil || ce.Source.Kind != config.SourceEmbeddedTable || ce.Source.URL == "" {
		t.Fatalf("want *CapabilityError with table source, got %#v", err)
	}

	// Other sources get their own short note.
	for _, tc := range []struct {
		kind config.CapabilitySourceKind
		want string
	}{
		{config.SourceProviderDefault, "(vision is set in marv's config)"},
		{config.SourceModelConfig, "(vision is set in marv's config)"},
		{config.SourceDiscovery, "(vision was discovered from the upstream server)"},
	} {
		c := &config.Capabilities{Vision: boolPtr(false)}
		err := CheckCapabilitiesWithSources(c, config.CapabilityProvenance{"vision": {Kind: tc.kind}}, RequestCapabilities{HasImages: true})
		if err == nil || err.Error() != "model does not support vision "+tc.want {
			t.Errorf("%s: got %v", tc.kind, err)
		}
	}

	// Same outcome with and without provenance across every check.
	cases := []RequestCapabilities{
		{}, {HasImages: true}, {HasTools: true}, {HasStructuredOutput: true},
		{RequestedMaxOutput: 64000}, {RequestedMaxOutput: 64001},
		{EstimatedInputTokens: 136000, RequestedMaxOutput: 64000}, {EstimatedInputTokens: 136001, RequestedMaxOutput: 64000},
	}
	for _, rc := range cases {
		a, b := CheckCapabilities(caps, rc), CheckCapabilitiesWithSources(caps, prov, rc)
		if (a == nil) != (b == nil) {
			t.Errorf("%+v: outcome changed with provenance: %v vs %v", rc, a, b)
		}
	}
	// Unknown provenance: the message is unchanged.
	if err := CheckCapabilitiesWithSources(caps, nil, req); err == nil || err.Error() != plain.Error() {
		t.Errorf("nil provenance must keep the plain message, got %v", err)
	}
}

// A table row that carries the vendor's separate maximum input rejects a larger
// estimated input on max_input_tokens, attributed to the table; a row without
// that figure is held only to its context window.
func TestTableMaxInputTokensRejectionAndFallthrough(t *testing.T) {
	check := func(id string, in int) error {
		caps, prov := resolveCaps(&config.ProviderConfig{}, id, id, nil)
		return CheckCapabilitiesWithSources(caps, prov, RequestCapabilities{EstimatedInputTokens: in, RequestedMaxOutput: 1000})
	}

	// gpt-5.4-mini: "Maximum input tokens: 272,000" on a 400,000 window.
	if err := check("gpt-5.4-mini", 272000); err != nil {
		t.Fatalf("gpt-5.4-mini at its maximum input: %v", err)
	}
	err := check("gpt-5.4-mini", 272001)
	var ce *CapabilityError
	if !errors.As(err, &ce) || ce.Field != "max_input_tokens" || ce.Source == nil ||
		ce.Source.Kind != config.SourceEmbeddedTable || ce.Source.Rule != "{gpt-5.4-mini,gpt-5.4-mini-2026-03-17}" ||
		ce.Source.URL != "https://developers.openai.com/api/docs/models/gpt-5.4-mini" {
		t.Fatalf("gpt-5.4-mini over its maximum input: want max_input_tokens from the table, got %#v", err)
	}
	if !strings.Contains(err.Error(), "exceed max_input_tokens (272000)") || !strings.Contains(err.Error(), "built-in capability table") {
		t.Fatalf("gpt-5.4-mini message: %q", err.Error())
	}

	// gpt-5.2: same 400,000 window, no separate maximum input on its page.
	if err := check("gpt-5.2", 272001); err != nil {
		t.Fatalf("gpt-5.2 has no maximum input, 272001 + 1000 fits its window: %v", err)
	}
	err = check("gpt-5.2", 399001)
	if !errors.As(err, &ce) || ce.Field != "context_window" || ce.Source == nil || ce.Source.Kind != config.SourceEmbeddedTable {
		t.Fatalf("gpt-5.2 over its window: want context_window from the table, got %#v", err)
	}
}

func TestVirtualModelCapabilitiesProvenance(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]*config.ProviderConfig{
			"cloud": {
				Type:    "openai",
				Dialect: "openai",
				BaseURL: "https://api.example.com",
				Keys:    []string{"k"},
			},
		},
		VirtualProviders: map[string]*config.VirtualProvider{
			"virtual": {
				Models: map[string]*config.VirtualModel{
					"coder": {
						Type:  "simple",
						Route: &config.RouteSpec{Target: "cloud/gpt-5.4-mini"},
						Capabilities: &config.Capabilities{
							Vision:          boolPtr(true),
							ContextWindow:   intp(128000),
							MaxInputTokens:  intp(100000),
							MaxOutputTokens: intp(8192),
						},
					},
					"plain": {
						Type:  "simple",
						Route: &config.RouteSpec{Target: "cloud/gpt-5.4-mini"},
					},
					"empty": {
						Type:         "simple",
						Route:        &config.RouteSpec{Target: "cloud/gpt-5.4-mini"},
						Capabilities: &config.Capabilities{},
					},
				},
			},
		},
	}

	cat, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("New catalog: %v", err)
	}
	cat.RefreshAll(context.Background())

	coder, ok := cat.Get("virtual/coder")
	if !ok || coder.Capabilities == nil {
		t.Fatalf("virtual/coder missing capabilities: %+v (ok=%v)", coder, ok)
	}
	for _, f := range []string{"vision", "context_window", "max_input_tokens", "max_output_tokens"} {
		if src, ok := coder.CapSources[f]; !ok || src.Kind != config.SourceModelConfig {
			t.Errorf("virtual/coder CapSources[%q] = %+v (ok=%v), want %q", f, src, ok, config.SourceModelConfig)
		}
	}
	if len(coder.CapSources) != 4 {
		t.Errorf("virtual/coder CapSources len = %d (%+v), want 4", len(coder.CapSources), coder.CapSources)
	}

	for _, id := range []string{"virtual/plain", "virtual/empty"} {
		m, ok := cat.Get(id)
		if !ok {
			t.Fatalf("%s missing from catalog", id)
		}
		if m.Capabilities != nil || len(m.CapSources) != 0 {
			t.Errorf("%s should keep nil capabilities and empty sources, got caps=%+v sources=%+v", id, m.Capabilities, m.CapSources)
		}
	}
}
