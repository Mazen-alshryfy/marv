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
		})
	}
}

func TestRealWorldConfigDetails(t *testing.T) {
	path := filepath.Join("..", "..", "configs", "real-world.yaml")
	cfg, err := LoadFile(path, LoadOptions{AllowMissingEnv: true})
	if err != nil {
		t.Fatalf("load real-world.yaml: %v", err)
	}

	// Verify YAML anchor splatting on virtual/coder.classifier.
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

	// Verify openrouter/moonshotai/kimi-k3.1-pro is auto-enrolled in referenced real models.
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

	// Verify keyless provider llamacpp[iapetus].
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
		{
			file:    "invalid-cycle-direct.yaml",
			wantErr: "routing cycle detected",
		},
		{
			file:    "invalid-weights-sum.yaml",
			wantErr: "weights must sum to 100",
		},
		{
			file:    "invalid-nonlocal-local-fallback.yaml",
			wantErr: "local=false",
		},
		{
			file:    "invalid-nesting-depth.yaml",
			wantErr: "max_nesting_depth",
		},
		{
			file:    "invalid-missing-catchall.yaml",
			wantErr: "catch_all",
		},
		{
			file:    "invalid-simple-as-target.yaml",
			wantErr: "simple virtual model",
		},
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

func TestMissingEnvFailsStrictLoad(t *testing.T) {
	path := filepath.Join("..", "..", "configs", "real-world.yaml")
	_, err := LoadFile(path, LoadOptions{
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if err == nil || !strings.Contains(err.Error(), "missing required environment variable") {
		t.Fatalf("expected missing env error, got: %v", err)
	}
}

func TestParseModelRefAndModifiers(t *testing.T) {
	ref, err := ParseModelRef("openrouter/qwen/qwen3.8-27b")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ref.Provider != "openrouter" || ref.Model != "qwen/qwen3.8-27b" {
		t.Fatalf("unexpected ref: %+v", ref)
	}

	ref2, err := ParseModelRef("llamacpp[iapetus]/ternary-bonsai-2.5-27b")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ref2.Provider != "llamacpp[iapetus]" || ref2.Model != "ternary-bonsai-2.5-27b" {
		t.Fatalf("unexpected ref2: %+v", ref2)
	}

	base, localOnly, err := ParseRequestedModel("virtual/coder:local-only")
	if err != nil || base != "virtual/coder" || !localOnly {
		t.Fatalf("expected virtual/coder + localOnly=true, got %q %v %v", base, localOnly, err)
	}

	// Real model tags with colons must remain intact.
	base, localOnly, err = ParseRequestedModel("ollama/llama3.1:8b-instruct")
	if err != nil || base != "ollama/llama3.1:8b-instruct" || localOnly {
		t.Fatalf("expected tag preserved, got %q %v %v", base, localOnly, err)
	}

	// Privacy modifier typos must fail closed loudly!
	if _, _, err := ParseRequestedModel("anthropic/claude-opus-5-5:local_only"); err == nil {
		t.Fatalf("expected error for typoed modifier :local_only")
	}
}
