package config

import (
	"path/filepath"
	"strings"
	"testing"
)

const envEscapeYAML = `
version: 1
server:
  allow_anonymous: true
providers:
  p:
    type: openai
    base_url: http://127.0.0.1:1
    keys: ["%s"]
    passthrough: ["m"]
`

// `$${env.NAME}` is the escape: it yields the literal `${env.NAME}` and NAME is never
// looked up, so prose that mentions the syntax does not fail startup.
func TestEnvEscapeKeepsLiteralWithoutLookup(t *testing.T) {
	looked := map[string]int{}
	lookup := func(name string) (string, bool) {
		looked[name]++
		if name == "REAL" {
			return "secret", true
		}
		return "", false
	}
	raw := strings.Replace(envEscapeYAML, "%s", "${env.REAL} then $${env.VAR} and $${env.REAL}", 1)
	cfg, err := Load([]byte(raw), LoadOptions{LookupEnv: lookup})
	if err != nil {
		t.Fatalf("escaped reference must not require the variable: %v", err)
	}
	if got, want := cfg.Providers["p"].Keys[0], "secret then ${env.VAR} and ${env.REAL}"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if looked["VAR"] != 0 || looked["REAL"] != 1 {
		t.Fatalf("lookups = %v, want REAL once and VAR never", looked)
	}
	if cfg.HasPlaceholderEnv {
		t.Fatal("an escape is not a placeholder")
	}

	// Unescaped and unset still fails, with the escape present elsewhere in the value.
	raw = strings.Replace(envEscapeYAML, "%s", "$${env.VAR} ${env.VAR}", 1)
	if _, err := Load([]byte(raw), LoadOptions{LookupEnv: lookup}); err == nil || !strings.Contains(err.Error(), "VAR") {
		t.Fatalf("expected a missing-variable error for the unescaped reference, got %v", err)
	}
}

// The shipped reference config must start with exactly the variables it asks for: nothing
// in its prose may be read as a reference. (-allow-missing-env hides this, so CI's config
// check alone does not catch it.)
func TestRealWorldConfigNeedsOnlyItsDeclaredEnv(t *testing.T) {
	lookup := func(name string) (string, bool) {
		if name == "VAR" {
			return "", false
		}
		return "value-of-" + name, true
	}
	if _, err := LoadFile(filepath.Join("..", "..", "configs", "real-world.yaml"), LoadOptions{LookupEnv: lookup}); err != nil {
		t.Fatalf("configs/real-world.yaml must load without a VAR variable: %v", err)
	}
}
