package config

import (
	"strings"
	"testing"
)

func typeSafeYAML(provider string) string {
	return `
version: 1
server:
  allow_anonymous: true
providers:
  typesafe:
` + provider + `
  openai:
    keys: ["k"]
    passthrough: ["m"]
`
}

func TestTypeSafeProviderDefaults(t *testing.T) {
	cfg, err := Load([]byte(typeSafeYAML("    keys: [\"k\"]\n")), LoadOptions{})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	p := cfg.Providers["typesafe"]
	if p.PrimaryDialect() != DialectTypeSafe || len(p.Endpoint.Dialects) != 1 || p.Endpoint.Dialects[0] != DialectTypeSafe {
		t.Fatalf("provider named typesafe should default dialects to [typesafe], got %v", p.Endpoint.Dialects)
	}
	if p.Endpoint.BaseURL != "https://api.typesafe.ai" {
		t.Fatalf("unexpected default base_url %q", p.Endpoint.BaseURL)
	}
	if p.Speaks("openai") || p.Speaks("anthropic") || !p.Speaks(DialectTypeSafe) {
		t.Fatalf("a TypeSafe provider speaks only its own dialect, got %v", p.Endpoint.Dialects)
	}
	if got := p.AuthStyleFor(DialectTypeSafe); got != AuthStyleBearer {
		t.Fatalf("TypeSafe takes a bearer key, got %q", got)
	}
	// Explicit dialects on another provider selects it too.
	if _, err := Load([]byte(typeSafeYAML("    endpoint:\n      dialects: [typesafe]\n      base_url: https://ts.example.com\n")), LoadOptions{}); err != nil {
		t.Fatalf("explicit dialects [typesafe] should be accepted: %v", err)
	}
}

func TestTypeSafeDialectCannotBeCombined(t *testing.T) {
	for _, provider := range []string{
		"    endpoint:\n      dialects: [typesafe, openai]\n", "    endpoint:\n      base_url: https://x.example.com\n      dialects: [openai, typesafe]\n"} {
		_, err := Load([]byte(typeSafeYAML(provider)), LoadOptions{})

		if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
			t.Fatalf("expected a combined-dialect error for %q, got %v", provider, err)
		}
	}
	if _, err := Load([]byte(typeSafeYAML("    endpoint:\n      base_url: https://x.example.com\n      dialects: [systemone]\n")), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "'typesafe'") {
		t.Fatalf("an unknown dialect's error should list typesafe among the valid ones, got %v", err)
	}
}

func TestProviderEngineValidation(t *testing.T) {
	// Supported engines (including whitespace/case normalisation) and omitted engine.
	for rawEngine, want := range map[string]string{
		"":           "",
		"llamacpp":   EngineLlamaCpp,
		"vllm":       EngineVLLM,
		" LlamaCpp ": EngineLlamaCpp,
		"VLLM":       EngineVLLM,
		"ollaya":     EngineOllaya,
		" Ollaya ":   EngineOllaya,
	} {

		line := ""

		if rawEngine != "" {

			line = "      engine: '" + rawEngine + "'\n"
		}

		raw := "version: 1\nserver:\n  allow_anonymous: true\nproviders:\n  local:\n    endpoint:\n      base_url: http://127.0.0.1:8000\n" + line
		cfg, err := Load([]byte(raw), LoadOptions{})

		if err != nil {
			t.Fatalf("engine %q: unexpected error: %v", rawEngine, err)
		}

		if got := cfg.Providers["local"].Endpoint.Engine; got != want {
			t.Fatalf("engine %q: Engine = %q, want %q", rawEngine, got, want)
		}
	}

	// Unsupported engine values are rejected.
	for _, bad := range []string{"strata", "openai", "openai-compatible", "anthropic-compatible", "ollama"} {

		raw := "version: 1\nserver:\n  allow_anonymous: true\nproviders:\n  p:\n    endpoint:\n      engine: " + bad + "\n      base_url: http://127.0.0.1:8000\n"

		if _, err := Load([]byte(raw), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "unsupported endpoint.engine") {
			t.Fatalf("engine %q: expected unsupported endpoint.engine error, got %v", bad, err)
		}
	}

	// Legacy `type:` key is rejected as an unknown field.
	rawLegacy := "version: 1\nserver:\n  allow_anonymous: true\nproviders:\n  p:\n    type: llamacpp\n    endpoint:\n      base_url: http://127.0.0.1:8000\n"
	if _, err := Load([]byte(rawLegacy), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("legacy type key: expected unknown-field decode error, got %v", err)
	}
}

func TestDefaultBaseURLAndDialectsFollowProviderName(t *testing.T) {
	cases := map[string]struct {
		wantURL      string
		wantDialects []string
	}{
		"anthropic":  {"https://api.anthropic.com", []string{"anthropic"}},
		"openai":     {"https://api.openai.com", []string{"openai"}},
		"openrouter": {"https://openrouter.ai/api", []string{"openai"}},
		"typesafe":   {"https://api.typesafe.ai", []string{DialectTypeSafe}},
	}
	for name, tc := range cases {

		raw := "version: 1\nserver:\n  allow_anonymous: true\nproviders:\n  " + name + ":\n    keys: [\"k\"]\n"

		cfg, err := Load([]byte(raw), LoadOptions{})

		if err != nil {
			t.Fatalf("provider %q: unexpected load error: %v", name, err)
		}
		p := cfg.Providers[name]

		if p.Endpoint.BaseURL != tc.wantURL {
			t.Fatalf("provider %q: BaseURL = %q, want %q", name, p.Endpoint.BaseURL, tc.wantURL)
		}

		if len(p.Endpoint.Dialects) != len(tc.wantDialects) || p.Endpoint.Dialects[0] != tc.wantDialects[0] {
			t.Fatalf("provider %q: Dialects = %v, want %v", name, p.Endpoint.Dialects, tc.wantDialects)
		}
	}

	// Explicit dialects and base_url override provider-name defaults.
	cfg, err := Load([]byte(typeSafeYAML("    endpoint:\n      dialects: [anthropic]\n      base_url: https://anth.example.com\n    keys: [\"k\"]\n")), LoadOptions{})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if p := cfg.Providers["typesafe"]; p.PrimaryDialect() != "anthropic" || p.Endpoint.BaseURL != "https://anth.example.com" {
		t.Fatalf("explicit dialects and base_url should override provider-name defaults, got %v %q", p.Endpoint.Dialects, p.Endpoint.BaseURL)
	}

	// Custom provider name requires explicit base_url and defaults dialects to [openai].
	rawNoURL := "version: 1\nserver:\n  allow_anonymous: true\nproviders:\n  custom-prov:\n    keys: [\"k\"]\n"
	if _, err := Load([]byte(rawNoURL), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "base_url is required") {
		t.Fatalf("custom name without base_url: expected base_url is required, got %v", err)
	}
	cfg, err = Load([]byte(rawNoURL+"    endpoint:\n      base_url: https://custom.example.com\n"), LoadOptions{})
	if err != nil {
		t.Fatalf("custom name with base_url: unexpected error: %v", err)
	}
	if p := cfg.Providers["custom-prov"]; len(p.Endpoint.Dialects) != 1 || p.Endpoint.Dialects[0] != "openai" {
		t.Fatalf("custom name: expected default dialects [openai], got %v", p.Endpoint.Dialects)
	}
}

// Ollaya serves the TypeSafe wire only: the engine implies that dialect and rejects any other.
func TestOllayaEngineImpliesTypeSafeDialect(t *testing.T) {
	load := func(extra string) (*Config, error) {
		return Load([]byte("version: 1\nserver:\n  allow_anonymous: true\nproviders:\n  \"ollaya[yoshi]\":\n    endpoint:\n      engine: ollaya\n      base_url: http://127.0.0.1:11435\n"+extra), LoadOptions{})
	}
	for _, extra := range []string{"", "      dialects: [typesafe]\n"} {
		cfg, err := load(extra)
		if err != nil {
			t.Fatalf("dialects %q: unexpected error: %v", extra, err)
		}
		if got := cfg.Providers["ollaya[yoshi]"].Endpoint.Dialects; len(got) != 1 || got[0] != DialectTypeSafe {
			t.Fatalf("dialects %q: got %v, want [typesafe]", extra, got)
		}
	}
	for _, extra := range []string{"      dialects: [openai]\n", "      dialects: [anthropic, openai]\n"} {
		if _, err := load(extra); err == nil || !strings.Contains(err.Error(), "serves only the 'typesafe' dialect") {
			t.Fatalf("dialects %q: expected a dialect error, got %v", extra, err)
		}
	}
}
