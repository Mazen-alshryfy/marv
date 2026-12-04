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
  ts:
` + provider + `
  chat:
    type: openai
    keys: ["k"]
    passthrough: ["m"]
`
}

func TestTypeSafeProviderDefaults(t *testing.T) {
	cfg, err := Load([]byte(typeSafeYAML("    type: typesafe\n    keys: [\"k\"]\n")), LoadOptions{})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	p := cfg.Providers["ts"]
	if p.Dialect != DialectTypeSafe || len(p.Dialects) != 1 || p.Dialects[0] != DialectTypeSafe {
		t.Fatalf("type typesafe should default dialect and dialects to typesafe, got %q %v", p.Dialect, p.Dialects)
	}
	if p.BaseURL != "https://api.typesafe.ai" {
		t.Fatalf("unexpected default base_url %q", p.BaseURL)
	}
	if p.Speaks("openai") || p.Speaks("anthropic") || !p.Speaks(DialectTypeSafe) {
		t.Fatalf("a TypeSafe provider speaks only its own dialect, got %v", p.Dialects)
	}
	if got := p.AuthStyleFor(DialectTypeSafe); got != AuthStyleBearer {
		t.Fatalf("TypeSafe takes a bearer key, got %q", got)
	}
	// An explicit dialect on another type selects it too.
	if _, err := Load([]byte(typeSafeYAML("    type: custom\n    dialect: typesafe\n    base_url: https://ts.example.com\n")), LoadOptions{}); err != nil {
		t.Fatalf("explicit dialect typesafe should be accepted: %v", err)
	}
}

func TestTypeSafeDialectCannotBeCombined(t *testing.T) {
	for _, provider := range []string{
		"    type: typesafe\n    dialects: [typesafe, openai]\n",
		"    type: custom\n    base_url: https://x.example.com\n    dialects: [openai, typesafe]\n",
	} {
		_, err := Load([]byte(typeSafeYAML(provider)), LoadOptions{})
		if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
			t.Fatalf("expected a combined-dialect error for %q, got %v", provider, err)
		}
	}
	if _, err := Load([]byte(typeSafeYAML("    type: custom\n    base_url: https://x.example.com\n    dialect: systemone\n")), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "'typesafe'") {
		t.Fatalf("an unknown dialect's error should list typesafe among the valid ones, got %v", err)
	}
}
