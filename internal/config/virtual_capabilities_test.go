package config

import (
	"reflect"
	"strings"
	"testing"
)

func baseVirtualCapsConfig() string {
	return `
version: 1
server:
  allow_anonymous: true
providers:
  p1:
    type: openai-compatible
    dialect: openai
    base_url: http://127.0.0.1:9001
  p2:
    type: openai-compatible
    dialect: openai
    base_url: http://127.0.0.1:9002
`
}

func TestVirtualModelCapabilitiesFromValidation(t *testing.T) {
	validCases := []struct {
		name       string
		yaml       string
		wantTarget map[string]string
	}{
		{
			name: "simple default and explicit real target",
			yaml: baseVirtualCapsConfig() + `
virtual_providers:
  virtual:
    models:
      simple_default:
        type: simple
        route:
          target: p1/m1
      simple_explicit:
        type: simple
        capabilities_from: p2/m2
        route:
          target: p1/m1
      simple_from_vm:
        type: simple
        capabilities_from: virtual/simple_default
        route:
          target: p2/m2
`,
			wantTarget: map[string]string{
				"simple_default":  "p1/m1",
				"simple_explicit": "p2/m2",
				"simple_from_vm":  "virtual/simple_default",
			},
		},
		{
			name: "complex default, class name, catch_all, canonical model",
			yaml: baseVirtualCapsConfig() + `
virtual_providers:
  virtual:
    models:
      coder_default:
        type: complex
        classifier: { target: p1/clf }
        catch_all: { target: p2/fallback }
        classes:
          - name: small
            signals: ["short"]
            examples: ["hi"]
            route: { target: p1/small }
          - name: large
            signals: ["deep"]
            examples: ["design"]
            route: { target: p2/large }
      coder_class:
        type: complex
        capabilities_from: large
        classifier: { target: p1/clf }
        catch_all: { target: p2/fallback }
        classes:
          - name: small
            signals: ["short"]
            examples: ["hi"]
            route: { target: p1/small }
          - name: large
            signals: ["deep"]
            examples: ["design"]
            route: { target: p2/large }
      coder_catch_all:
        type: complex
        capabilities_from: catch_all
        classifier: { target: p1/clf }
        catch_all: { target: p2/fallback }
        classes:
          - name: small
            signals: ["short"]
            examples: ["hi"]
            route: { target: p1/small }
          - name: large
            signals: ["deep"]
            examples: ["design"]
            route: { target: p2/large }
      coder_canonical:
        type: complex
        capabilities_from: p2/external-ref
        classifier: { target: p1/clf }
        catch_all: { target: p2/fallback }
        classes:
          - name: small
            signals: ["short"]
            examples: ["hi"]
            route: { target: p1/small }
          - name: large
            signals: ["deep"]
            examples: ["design"]
            route: { target: p2/large }
`,
			wantTarget: map[string]string{
				"coder_default":   "",
				"coder_class":     "p2/large",
				"coder_catch_all": "p2/fallback",
				"coder_canonical": "p2/external-ref",
			},
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load([]byte(tc.yaml), LoadOptions{})
			if err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
			for mName, want := range tc.wantTarget {
				vm := cfg.VirtualProviders["virtual"].Models[mName]
				if got := vm.ResolveCapabilitiesTarget(); got != want {
					t.Errorf("%s: ResolveCapabilitiesTarget() = %q, want %q", mName, got, want)
				}
			}
		})
	}

	invalidCases := []struct {
		name    string
		yaml    string
		wantSub string
	}{
		{
			name: "simple with class-like non-ref",
			yaml: baseVirtualCapsConfig() + `
virtual_providers:
  virtual:
    models:
      s:
        type: simple
        capabilities_from: catch_all
        route: { target: p1/m1 }
`,
			wantSub: "valid <provider>/<model>",
		},
		{
			name: "simple self reference",
			yaml: baseVirtualCapsConfig() + `
virtual_providers:
  virtual:
    models:
      s:
        type: simple
        capabilities_from: virtual/s
        route: { target: p1/m1 }
`,
			wantSub: "cannot reference itself",
		},
		{
			name: "simple unknown target",
			yaml: baseVirtualCapsConfig() + `
virtual_providers:
  virtual:
    models:
      s:
        type: simple
        capabilities_from: unknown/m1
        route: { target: p1/m1 }
`,
			wantSub: "unknown provider or virtual model",
		},
		{
			name: "complex unknown class name",
			yaml: baseVirtualCapsConfig() + `
virtual_providers:
  virtual:
    models:
      c:
        type: complex
        capabilities_from: nonexistent
        classifier: { target: p1/clf }
        catch_all: { target: p2/fb }
        classes:
          - name: small
            signals: ["a"]
            examples: ["b"]
            route: { target: p1/s }
          - name: large
            signals: ["c"]
            examples: ["d"]
            route: { target: p2/l }
`,
			wantSub: `must be a class name, "catch_all", or a valid <provider>/<model>`,
		},
		{
			name: "whitespace capabilities_from",
			yaml: baseVirtualCapsConfig() + `
virtual_providers:
  virtual:
    models:
      s:
        type: simple
        capabilities_from: "   "
        route: { target: p1/m1 }
`,
			wantSub: "must not be whitespace",
		},
		{
			name: "complex class name containing slash",
			yaml: baseVirtualCapsConfig() + `
virtual_providers:
  virtual:
    models:
      c:
        type: complex
        classifier: { target: p1/clf }
        catch_all: { target: p2/fb }
        classes:
          - name: p1/small
            signals: ["a"]
            examples: ["b"]
            route: { target: p1/s }
          - name: large
            signals: ["c"]
            examples: ["d"]
            route: { target: p2/l }
`,
			wantSub: "must not contain '/'",
		},
		{
			name: "complex class name reserved catch_all",
			yaml: baseVirtualCapsConfig() + `
virtual_providers:
  virtual:
    models:
      c:
        type: complex
        classifier: { target: p1/clf }
        catch_all: { target: p2/fb }
        classes:
          - name: catch_all
            signals: ["a"]
            examples: ["b"]
            route: { target: p1/s }
          - name: large
            signals: ["c"]
            examples: ["d"]
            route: { target: p2/l }
`,
			wantSub: `class name "catch_all" is reserved`,
		},
		{
			name: "indirect capability inheritance cycle",
			yaml: baseVirtualCapsConfig() + `
virtual_providers:
  virtual:
    models:
      a:
        type: simple
        capabilities_from: virtual/b
        route: { target: p1/m1 }
      b:
        type: simple
        capabilities_from: virtual/a
        route: { target: p2/m2 }
`,
			wantSub: `virtual model "virtual/a": capability inheritance cycle detected: virtual/a -> virtual/b -> virtual/a`,
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load([]byte(tc.yaml), LoadOptions{})
			if err == nil {
				t.Fatalf("expected validation error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestVirtualModelCapabilitiesValidationAndNormalization(t *testing.T) {
	// Valid thinking_levels on a virtual model are normalized to canonical order.
	validYAML := baseVirtualCapsConfig() + `
virtual_providers:
  virtual:
    models:
      s:
        type: simple
        capabilities:
          context_window: 131072
          thinking_levels: ["HIGH", "low", "high"]
        route: { target: p1/m1 }
`
	cfg, err := Load([]byte(validYAML), LoadOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	vm := cfg.VirtualProviders["virtual"].Models["s"]
	if got := vm.Capabilities.ThinkingLevels; !reflect.DeepEqual(got, []string{"low", "high"}) {
		t.Fatalf("ThinkingLevels = %v, want [low high]", got)
	}

	// Invalid thinking_levels (none-only) fail idempotently without mutating the slice.
	badCfg := cfg.Clone()
	badCfg.VirtualProviders["virtual"].Models["s"].Capabilities.ThinkingLevels = []string{"NONE"}
	if err := Validate(badCfg); err == nil {
		t.Fatalf("expected error for none-only thinking_levels")
	}
	if got := badCfg.VirtualProviders["virtual"].Models["s"].Capabilities.ThinkingLevels; !reflect.DeepEqual(got, []string{"NONE"}) {
		t.Fatalf("failed validation mutated slice to %v", got)
	}
	if err := Validate(badCfg); err == nil {
		t.Fatalf("re-validating failed config must still fail")
	}
}

func TestCapabilityInheritanceCyclesAccumulatedDeterministically(t *testing.T) {
	raw := baseVirtualCapsConfig() + `
virtual_providers:
  virtual:
    models:
      a:
        type: simple
        capabilities_from: virtual/b
        route: { target: p1/m1 }
      b:
        type: simple
        capabilities_from: virtual/a
        route: { target: p2/m2 }
      c:
        type: simple
        capabilities_from: virtual/d
        route: { target: p1/m1 }
      d:
        type: simple
        capabilities_from: virtual/c
        route: { target: p2/m2 }
`
	want1 := `virtual model "virtual/a": capability inheritance cycle detected: virtual/a -> virtual/b -> virtual/a`
	want2 := `virtual model "virtual/c": capability inheritance cycle detected: virtual/c -> virtual/d -> virtual/c`
	for i := 0; i < 10; i++ {
		_, err := Load([]byte(raw), LoadOptions{})
		if err == nil {
			t.Fatalf("run %d: expected cycle error, got nil", i)
		}
		msg := err.Error()
		if !strings.Contains(msg, want1) || !strings.Contains(msg, want2) {
			t.Fatalf("run %d: error must deterministically report both cycles:\ngot:  %s\nwant: %s\nand:  %s", i, msg, want1, want2)
		}
	}
}

func TestReferencedRealModelsExcludesCapsOnlyTarget(t *testing.T) {
	raw := baseVirtualCapsConfig() + `
virtual_providers:
  virtual:
    models:
      s:
        type: simple
        capabilities_from: p2/caps-only-model
        route: { target: p1/m1 }
`
	cfg, err := Load([]byte(raw), LoadOptions{})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	refs := make(map[string]bool)
	for _, r := range cfg.ReferencedRealModels() {
		refs[r.String()] = true
	}
	if !refs["p1/m1"] {
		t.Fatalf("ReferencedRealModels = %v, want routed target p1/m1", refs)
	}
	if refs["p2/caps-only-model"] {
		t.Fatalf("ReferencedRealModels must not auto-enroll caps-only target p2/caps-only-model: %v", refs)
	}
}

func TestCloneDeepCopiesVirtualModelCapabilities(t *testing.T) {
	raw := baseVirtualCapsConfig() + `
virtual_providers:
  virtual:
    models:
      s:
        type: simple
        capabilities_from: p2/m2
        capabilities:
          context_window: 65536
          thinking_levels: ["low", "high"]
        route: { target: p1/m1 }
`
	cfg, err := Load([]byte(raw), LoadOptions{})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cloned := cfg.Clone()
	origVM := cfg.VirtualProviders["virtual"].Models["s"]
	cloneVM := cloned.VirtualProviders["virtual"].Models["s"]
	if cloneVM.CapabilitiesFrom != "p2/m2" {
		t.Fatalf("CapabilitiesFrom not cloned: %q", cloneVM.CapabilitiesFrom)
	}
	*cloneVM.Capabilities.ContextWindow = 999
	cloneVM.Capabilities.ThinkingLevels[0] = "medium"
	if *origVM.Capabilities.ContextWindow != 65536 {
		t.Fatalf("mutating cloned ContextWindow mutated original: %d", *origVM.Capabilities.ContextWindow)
	}
	if origVM.Capabilities.ThinkingLevels[0] != "low" {
		t.Fatalf("mutating cloned ThinkingLevels mutated original: %v", origVM.Capabilities.ThinkingLevels)
	}
}
