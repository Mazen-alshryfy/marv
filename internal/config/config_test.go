package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadRealWorldAndValidFixtures(t *testing.T) {
	validFiles := []string{
		filepath.Join("..", "..", "configs", "real-world.yaml"),
		filepath.Join("..", "..", "configs", "testdata", "valid-full-dsl.yaml"),
		filepath.Join("..", "..", "configs", "testdata", "valid-local-only-privacy.yaml"),
		filepath.Join("..", "..", "configs", "testdata", "valid-pruning-and-fallback.yaml"),
	}

	for _, path := range validFiles {
		t.Run(filepath.Base(path), func(t *testing.T) {
			cfg, err := LoadFile(path, LoadOptions{AllowMissingEnv: true})
			if err != nil {
				t.Fatalf("expected valid config %s, got error: %v", path, err)
			}
			if cfg.Version != 1 {
				t.Fatalf("expected version 1, got %d", cfg.Version)
			}
			if !cfg.HasPlaceholderEnv {
				t.Fatalf("expected HasPlaceholderEnv=true when AllowMissingEnv substituted env vars")
			}
		})
	}
}

func TestRealWorldConfigDetails(t *testing.T) {
	path := filepath.Join("..", "..", "configs", "real-world.yaml")
	cfg, err := LoadFile(path, LoadOptions{AllowMissingEnv: true})
	if err != nil {
		t.Fatalf("load real-world.yaml: %v", err)
	}

	coder := cfg.VirtualProviders["virtual"].Models["coder"]
	if coder == nil || coder.Classifier == nil {
		t.Fatalf("expected virtual/coder classifier")
	}
	if coder.Classifier.Target != "typesafe/jev-latest" {
		t.Fatalf("unexpected classifier target: %q", coder.Classifier.Target)
	}
	if coder.Classifier.LocalFallback != "llamacpp[iapetus]/ternary-bonsai-2.5-27b" {
		t.Fatalf("unexpected classifier local_fallback: %q", coder.Classifier.LocalFallback)
	}

	refs := cfg.ReferencedRealModels()
	foundKimi := false
	for _, r := range refs {
		if r.String() == "openrouter/moonshotai/kimi-k3.1-pro" {
			foundKimi = true
			break
		}
	}
	if !foundKimi {
		t.Fatalf("expected openrouter/moonshotai/kimi-k3.1-pro in ReferencedRealModels(), got %v", refs)
	}

	iapetus := cfg.Providers["llamacpp[iapetus]"]
	if iapetus == nil || !iapetus.Local || len(iapetus.Keys) != 0 {
		t.Fatalf("expected keyless local provider llamacpp[iapetus], got %+v", iapetus)
	}
}

func TestInvalidFixturesRejected(t *testing.T) {
	cases := []struct {
		file    string
		wantErr string
	}{
		{file: "invalid-cycle-direct.yaml", wantErr: "routing cycle detected"},
		{file: "invalid-weights-sum.yaml", wantErr: "weights must sum to 100"},
		{file: "invalid-nonlocal-local-fallback.yaml", wantErr: "local=false"},
		{file: "invalid-nesting-depth.yaml", wantErr: "max_nesting_depth"},
		{file: "invalid-missing-catchall.yaml", wantErr: "catch_all"},
		{file: "invalid-simple-as-target.yaml", wantErr: "simple virtual model"},
		{file: "invalid-unknown-field.yaml", wantErr: "force_local_onyl"},
	}

	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			path := filepath.Join("..", "..", "configs", "testdata", tc.file)
			_, err := LoadFile(path, LoadOptions{AllowMissingEnv: true})
			if err == nil {
				t.Fatalf("expected error containing %q for %s, got nil", tc.wantErr, tc.file)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q for %s, got: %v", tc.wantErr, tc.file, err)
			}
		})
	}
}

func TestMissingAndEmptyEnvRejected(t *testing.T) {
	raw := `
version: 1
providers:
  openai:
    type: openai
    dialect: openai
    keys: ["${env.OPENAI_KEY}"]
virtual_keys:
  k1: { name: test, key: "${env.VK_KEY}" }
`
	// Missing env var fails.
	_, err := Load([]byte(raw), LoadOptions{
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if err == nil || !strings.Contains(err.Error(), "missing or empty") {
		t.Fatalf("expected missing env error, got: %v", err)
	}

	// Present-but-empty env var ALSO fails (cannot silently turn provider keyless or disable admin auth).
	_, err = Load([]byte(raw), LoadOptions{
		LookupEnv: func(k string) (string, bool) {
			if k == "OPENAI_KEY" {
				return "", true
			}
			return "vk-secret", true
		},
	})
	if err == nil || !strings.Contains(err.Error(), "OPENAI_KEY") {
		t.Fatalf("expected empty env var error for OPENAI_KEY, got: %v", err)
	}
}

func TestSecurityValidationGuards(t *testing.T) {
	t.Run("no virtual_keys requires allow_anonymous", func(t *testing.T) {
		raw := `
version: 1
providers:
  local:
    type: llamacpp
    local: true
    base_url: http://127.0.0.1:8081
`
		if _, err := Load([]byte(raw), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "allow_anonymous") {
			t.Fatalf("expected allow_anonymous error, got: %v", err)
		}
		rawOptIn := raw + "server:\n  allow_anonymous: true\n"
		if _, err := Load([]byte(rawOptIn), LoadOptions{}); err != nil {
			t.Fatalf("expected allow_anonymous opt-in to validate, got: %v", err)
		}
	})

	t.Run("non-loopback admin_listen requires admin_key", func(t *testing.T) {
		raw := `
version: 1
server:
  admin_listen: ":9090"
  allow_anonymous: true
providers:
  local:
    type: llamacpp
    local: true
    base_url: http://127.0.0.1:8081
`
		if _, err := Load([]byte(raw), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "admin_key") {
			t.Fatalf("expected admin_key required for :9090, got: %v", err)
		}
		rawWithKey := strings.Replace(raw, `admin_listen: ":9090"`, "admin_listen: \":9090\"\n  admin_key: \"super-secret\"", 1)
		if _, err := Load([]byte(rawWithKey), LoadOptions{}); err != nil {
			t.Fatalf("expected :9090 with admin_key to validate, got: %v", err)
		}
	})

	t.Run("custom provider requires base_url and normalizes trailing /v1", func(t *testing.T) {
		rawNoURL := `
version: 1
server:
  allow_anonymous: true
providers:
  custom:
    type: openai-compatible
    dialect: openai
`
		if _, err := Load([]byte(rawNoURL), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "base_url is required") {
			t.Fatalf("expected missing base_url error, got: %v", err)
		}

		rawWithV1 := rawNoURL + "    base_url: https://api.example.com/v1/\n"
		cfg, err := Load([]byte(rawWithV1), LoadOptions{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := cfg.Providers["custom"].BaseURL; got != "https://api.example.com" {
			t.Fatalf("expected normalized base_url https://api.example.com, got %q", got)
		}
	})

	t.Run("scope empty list matches no keys and key named all is rejected", func(t *testing.T) {
		raw := `
version: 1
providers:
  local:
    type: llamacpp
    local: true
    base_url: http://127.0.0.1:8081
virtual_keys:
  k1: { name: k1, key: s1 }
routing:
  rules:
    - name: r-empty
      scope: []
      when: 'model == "x"'
      target: local/m1
    - name: r-omitted
      when: 'model == "y"'
      target: local/m1
`
		cfg, err := Load([]byte(raw), LoadOptions{})
		if err != nil {
			t.Fatalf("load scope test: %v", err)
		}
		if cfg.Routing.Rules[0].Scope.Matches("k1") {
			t.Fatalf("expected explicit empty scope: [] to match no keys")
		}
		if !cfg.Routing.Rules[1].Scope.Matches("k1") {
			t.Fatalf("expected omitted scope to default to matching all keys")
		}
		// Verify Clone() preserves unexported Scope.explicit as well as All/Keys!
		cloned := cfg.Clone()
		if !cloned.Routing.Rules[0].Scope.explicit || cloned.Routing.Rules[0].Scope.Matches("k1") {
			t.Fatalf("Clone() must preserve Scope.explicit and empty-scope semantics")
		}
		if cloned.Routing.Rules[1].Scope.explicit || !cloned.Routing.Rules[1].Scope.Matches("k1") {
			t.Fatalf("Clone() must preserve omitted-scope defaults")
		}

		rawReserved := strings.Replace(raw, "k1: { name: k1, key: s1 }", "all: { name: all, key: s1 }", 1)
		if _, err := Load([]byte(rawReserved), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("expected virtual key ID 'all' to be rejected, got: %v", err)
		}
	})
}

func TestParseModelRefAndModifiers(t *testing.T) {
	ref, err := ParseModelRef("openrouter/qwen/qwen3.8-27b")
	if err != nil || ref.Provider != "openrouter" || ref.Model != "qwen/qwen3.8-27b" {
		t.Fatalf("unexpected ref: %+v err=%v", ref, err)
	}
	ref2, err := ParseModelRef("llamacpp[iapetus]/ternary-bonsai-2.5-27b")
	if err != nil || ref2.Provider != "llamacpp[iapetus]" || ref2.Model != "ternary-bonsai-2.5-27b" {
		t.Fatalf("unexpected ref2: %+v err=%v", ref2, err)
	}

	cases := []struct {
		raw          string
		wantBase     string
		wantLocal    bool
		wantHasColon bool
		wantSuffix   string
	}{
		{"virtual/coder:local-only", "virtual/coder", true, false, ""},
		{"ollama/llama3.1:8b-instruct", "ollama/llama3.1:8b-instruct", false, true, ":8b-instruct"},
		{"ollama/llama3.1:8b:local-only", "ollama/llama3.1:8b", true, true, ":8b"},
		{"virtual/coder:local-onyl", "virtual/coder:local-onyl", false, true, ":local-onyl"},
		{"virtual/coder:lcoal-only", "virtual/coder:lcoal-only", false, true, ":lcoal-only"},
		{"virtual/coder:local-only:", "virtual/coder:local-only:", false, true, ":"},
		{"prov/model:local", "prov/model:local", false, true, ":local"},
		{"plain-model", "plain-model", false, false, ""},
	}
	for _, tc := range cases {
		base, localOnly, err := ParseRequestedModel(tc.raw)
		if err != nil {
			t.Fatalf("ParseRequestedModel(%q) unexpected error: %v", tc.raw, err)
		}
		if base != tc.wantBase || localOnly != tc.wantLocal {
			t.Fatalf("ParseRequestedModel(%q) = (%q, %v), want (%q, %v)", tc.raw, base, localOnly, tc.wantBase, tc.wantLocal)
		}
		suffix, hasColon := HasTrailingColonSuffix(base)
		if hasColon != tc.wantHasColon || suffix != tc.wantSuffix {
			t.Fatalf("HasTrailingColonSuffix(%q) = (%q, %v), want (%q, %v)", base, suffix, hasColon, tc.wantSuffix, tc.wantHasColon)
		}
	}
}
