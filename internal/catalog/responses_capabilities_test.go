package catalog

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/mwpastore/marv/internal/config"
)

// responses_api and hosted_tools fail open when unknown and reject only on a
// stated mismatch, and only for a request that came in on /v1/responses.
func TestCheckCapabilitiesResponsesAPIAndHostedTools(t *testing.T) {
	yes, no := true, false
	responsesReq := RequestCapabilities{ResponsesAPI: true, HostedTools: []string{"web_search_preview", "mcp"}}

	if err := CheckCapabilities(&config.Capabilities{}, responsesReq); err != nil {
		t.Fatalf("unknown must fail open: %v", err)
	}
	if err := CheckCapabilities(&config.Capabilities{ResponsesAPI: &yes, HostedTools: &[]string{"mcp", "web_search"}}, responsesReq); err != nil {
		t.Fatalf("declared support must pass: %v", err)
	}
	// A model that is not served through the Responses API still takes other requests.
	if err := CheckCapabilities(&config.Capabilities{ResponsesAPI: &no, HostedTools: &[]string{}}, RequestCapabilities{HasTools: true}); err != nil {
		t.Fatalf("a non-Responses request must not be checked: %v", err)
	}

	sources := config.CapabilityProvenance{
		"responses_api": {Kind: config.SourceProviderDefault},
		"hosted_tools":  {Kind: config.SourceModelConfig},
	}
	err := CheckCapabilitiesWithSources(&config.Capabilities{ResponsesAPI: &no}, sources, responsesReq)
	var ce *CapabilityError
	if !errors.As(err, &ce) || ce.Field != "responses_api" || ce.Source == nil || ce.Source.Kind != config.SourceProviderDefault {
		t.Fatalf("responses_api: false must reject with its source, got %v", err)
	}

	err = CheckCapabilitiesWithSources(&config.Capabilities{HostedTools: &[]string{"web_search"}}, sources, responsesReq)
	if !errors.As(err, &ce) || ce.Field != "hosted_tools" || !strings.Contains(ce.Detail, `"mcp"`) {
		t.Fatalf("an undeclared hosted tool must reject naming it, got %v", err)
	}
	if err := CheckCapabilities(&config.Capabilities{HostedTools: &[]string{}}, responsesReq); err == nil {
		t.Fatalf("an empty hosted_tools set supports no hosted tool")
	}
	if err := CheckCapabilities(&config.Capabilities{HostedTools: &[]string{}}, RequestCapabilities{ResponsesAPI: true, HasTools: true}); err != nil {
		t.Fatalf("function tools are not hosted tools: %v", err)
	}

	// The hosted_tools check is scoped to /v1/responses at the check site, not only by callers.
	if err := CheckCapabilities(&config.Capabilities{HostedTools: &[]string{}}, RequestCapabilities{HostedTools: []string{"web_search"}}); err != nil {
		t.Fatalf("hosted tools must not be checked for a non-Responses request: %v", err)
	}
	// Truncation cuts on a character boundary.
	if got := truncateToolType(strings.Repeat("é", 100)); got != strings.Repeat("é", 64)+"..." {
		t.Fatalf("truncateToolType split a character: %q", got)
	}
	if got := truncateToolType(strings.Repeat("é", 64)); got != strings.Repeat("é", 64) {
		t.Fatalf("truncateToolType must leave a 64-character type alone: %q", got)
	}

	long := strings.Repeat("x", 500)
	err = CheckCapabilities(&config.Capabilities{HostedTools: &[]string{}}, RequestCapabilities{ResponsesAPI: true, HostedTools: []string{long}})
	if err == nil || len(err.Error()) > 200 {
		t.Fatalf("a client-supplied tool type must be bounded in the error: %v", err)
	}
}

// Anthropic's Models API states which thinking types a model accepts; that
// becomes the discovered thinking_form, and only when it is fully stated.
func TestVendorEntryCapsAnthropicThinkingForm(t *testing.T) {
	entry := func(thinking string) *config.Capabilities {
		var item modelListEntry
		raw := `{"id":"m","capabilities":{"thinking":` + thinking + `}}`
		if err := json.Unmarshal([]byte(raw), &item); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		return vendorEntryCaps(item)
	}
	for thinking, want := range map[string]string{
		`{"supported":true,"types":{"adaptive":{"supported":true},"enabled":{"supported":true}}}`:    config.ThinkingFormAdaptive,
		`{"supported":true,"types":{"adaptive":{"supported":true}}}`:                                 config.ThinkingFormAdaptive,
		`{"supported":true,"types":{"adaptive":{"supported":false},"enabled":{"supported":true}}}`:   config.ThinkingFormManual,
		`{"supported":false,"types":{"adaptive":{"supported":false},"enabled":{"supported":false}}}`: config.ThinkingFormNone,
		// Not fully stated: the model-name rule stays in charge.
		`{"supported":true}`: "",
		`{"supported":true,"types":{"enabled":{"supported":true}}}`:    "",
		`{"supported":true,"types":{"adaptive":{"supported":false}}}`:  "",
		`{"supported":true,"types":{"adaptive":"yes","enabled":null}}`: "",
		`{"supported":true,"types":"all"}`:                             "",
		// A foreign sibling does not sink the member that is stated.
		`{"supported":true,"types":{"adaptive":{"supported":true},"enabled":"yes"}}`: config.ThinkingFormAdaptive,
		`{"supported":"yes","types":{"adaptive":{"supported":true}}}`:                config.ThinkingFormAdaptive,
		// The overall gate comes first: unsupported is "none" whatever the types say.
		`{"supported":false}`: config.ThinkingFormNone,
		`{"supported":false,"types":{"adaptive":{"supported":true}}}`: config.ThinkingFormNone,
		`{"supported":false,"types":"all"}`:                           config.ThinkingFormNone,
	} {
		caps := entry(thinking)
		got := ""
		if caps != nil {
			got = caps.ThinkingForm
		}
		if got != want {
			t.Errorf("thinking %s: thinking_form = %q, want %q", thinking, got, want)
		}
	}
	// A discovered form is a valid configured one.
	caps := entry(`{"supported":true,"types":{"adaptive":{"supported":true},"enabled":{"supported":true}}}`)
	if errs := config.ValidateCapabilities("discovered", caps); len(errs) != 0 {
		t.Fatalf("discovered capabilities must validate: %v", errs)
	}
	if caps.Reasoning == nil || !*caps.Reasoning {
		t.Fatalf("thinking.supported must still map to reasoning")
	}

	// A foreign value under types degrades thinking_form only: reasoning, stated by
	// the sibling `supported`, survives.
	for _, thinking := range []string{
		`{"supported":true,"types":{"adaptive":"yes","enabled":null}}`,
		`{"supported":true,"types":{"adaptive":{"supported":"yes"}}}`,
		`{"supported":true,"types":["adaptive"]}`,
	} {
		caps := entry(thinking)
		if caps == nil || caps.Reasoning == nil || !*caps.Reasoning || caps.ThinkingForm != "" {
			t.Errorf("thinking %s: want reasoning true and no thinking_form, got %+v", thinking, caps)
		}
	}
	// And the reverse: a foreign `supported` leaves reasoning unknown without
	// sinking the types.
	caps = entry(`{"supported":"yes","types":{"adaptive":{"supported":false},"enabled":{"supported":true}}}`)
	if caps == nil || caps.Reasoning != nil || caps.ThinkingForm != config.ThinkingFormManual {
		t.Errorf("foreign supported: want reasoning unknown and thinking_form manual, got %+v", caps)
	}
	// Unsupported never leaves reasoning false next to a thinking form that sends one.
	caps = entry(`{"supported":false,"types":{"adaptive":{"supported":true}}}`)
	if caps == nil || caps.Reasoning == nil || *caps.Reasoning || caps.ThinkingForm != config.ThinkingFormNone {
		t.Errorf("unsupported thinking: want reasoning false and thinking_form none, got %+v", caps)
	}
}
