package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func thinkingLevelsCfg(levels string) []byte {
	return []byte(`
version: 1
server:
  allow_anonymous: true
providers:
  p:
    type: openai
    base_url: http://127.0.0.1:1
    keys: ["k"]
    passthrough: ["m"]
    default_capabilities:
      thinking_levels: [` + levels + `]
    models:
      m:
        capabilities:
          thinking_levels: [` + levels + `]
`)
}

func TestThinkingLevelsValidation(t *testing.T) {
	t.Run("valid levels load and are preserved", func(t *testing.T) {
		cfg, err := Load(thinkingLevelsCfg("low, medium, xhigh"), LoadOptions{})
		if err != nil {
			t.Fatalf("valid thinking_levels rejected: %v", err)
		}
		got := cfg.Providers["p"].Models["m"].Capabilities.ThinkingLevels
		if len(got) != 3 || got[0] != "low" || got[2] != "xhigh" {
			t.Fatalf("thinking_levels not preserved: %v", got)
		}
	})

	t.Run("unknown level name is rejected", func(t *testing.T) {
		_, err := Load(thinkingLevelsCfg("low, ultra"), LoadOptions{})
		if err == nil || !strings.Contains(err.Error(), "unknown thinking level") ||
			!strings.Contains(err.Error(), "models.m.capabilities") {
			t.Fatalf("want unknown-thinking-level error naming the field, got: %v", err)
		}
	})

	t.Run("empty list is rejected", func(t *testing.T) {
		_, err := Load(thinkingLevelsCfg(""), LoadOptions{})
		if err == nil || !strings.Contains(err.Error(), "thinking_levels must not be empty") {
			t.Fatalf("want empty-list rejection, got: %v", err)
		}
	})

	t.Run("none-only set is rejected", func(t *testing.T) {
		_, err := Load(thinkingLevelsCfg("none"), LoadOptions{})
		if err == nil || !strings.Contains(err.Error(), "at least one level other than") {
			t.Fatalf("want none-only rejection, got: %v", err)
		}
	})

	t.Run("valid sets are normalized in place", func(t *testing.T) {
		cfg, err := Load(thinkingLevelsCfg("XHIGH, ' low ', xhigh, Medium"), LoadOptions{})
		if err != nil {
			t.Fatalf("mixed-case/duplicate levels should load after normalization: %v", err)
		}
		got := cfg.Providers["p"].Models["m"].Capabilities.ThinkingLevels
		if len(got) != 3 || got[0] != "low" || got[1] != "medium" || got[2] != "xhigh" {
			t.Fatalf("loaded levels not normalized/sorted: %q", got)
		}
		def := cfg.Providers["p"].DefaultCapabilities.ThinkingLevels
		if len(def) != 3 || def[0] != "low" || def[2] != "xhigh" {
			t.Fatalf("default_capabilities levels not normalized: %q", def)
		}
	})
}

func TestThinkingLevelsMergeClones(t *testing.T) {
	yes := true
	base := &Capabilities{Reasoning: &yes, ThinkingLevels: []string{"low", "high"}}
	override := &Capabilities{ThinkingLevels: []string{"medium"}}
	merged := base.Merge(override)
	if len(merged.ThinkingLevels) != 1 || merged.ThinkingLevels[0] != "medium" {
		t.Fatalf("override must replace the level set: %v", merged.ThinkingLevels)
	}
	merged.ThinkingLevels[0] = "tampered"
	if override.ThinkingLevels[0] != "medium" || base.ThinkingLevels[0] != "low" {
		t.Fatal("Merge must deep-copy the thinking_levels slice")
	}
	// A nil override keeps the base levels but never aliases their backing array:
	// mutating the result must not corrupt the base.
	got := base.Merge(&Capabilities{})
	if len(got.ThinkingLevels) != 2 {
		t.Fatalf("unset override must keep the base levels: %v", got.ThinkingLevels)
	}
	got.ThinkingLevels[0] = "tampered"
	if base.ThinkingLevels[0] != "low" {
		t.Fatal("Merge aliased the base slice when the override left thinking_levels unset")
	}

	// A non-nil empty slice counts as unset everywhere Merge is concerned: it
	// keeps the base set and records no provenance (config validation rejects
	// explicit empty lists, so this cannot swallow an operator's intent).
	empty := &Capabilities{ThinkingLevels: []string{}}
	kept := base.Merge(empty)
	if len(kept.ThinkingLevels) != 2 || kept.ThinkingLevels[0] != "low" {
		t.Fatalf("empty override must act as unset: %v", kept.ThinkingLevels)
	}
	if _, p := kept.MergeTraced(nil, empty, CapabilitySource{Kind: SourceModelConfig}); len(p) != 0 {
		t.Fatalf("empty override must record no provenance, got %+v", p)
	}
}

// The /v1/models marv_capabilities object is config.Capabilities itself, so the
// JSON key here is the client-facing name of the level set.
func TestThinkingLevelsJSONKey(t *testing.T) {
	yes := true
	b, err := json.Marshal(&Capabilities{Reasoning: &yes, ThinkingLevels: []string{"medium", "xhigh"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); !strings.Contains(got, `"thinking_levels":["medium","xhigh"]`) {
		t.Fatalf("marv_capabilities JSON: %s", got)
	}
	b2, _ := json.Marshal(&Capabilities{Reasoning: &yes})
	if got := string(b2); strings.Contains(got, "thinking_levels") {
		t.Fatalf("unset levels must be omitted, got %s", got)
	}
}

// Validation is side-effect free on failure: an in-memory struct that fails
// keeps its raw slice, so re-validating it reproduces the same errors instead
// of silently passing (Normalize would nil out []string{}).
func TestValidateCapabilityLevelsSideEffectFreeOnFailure(t *testing.T) {
	empty := &Capabilities{ThinkingLevels: []string{}}
	if errs := ValidateCapabilityLevels("p", empty); len(errs) != 1 || len(empty.ThinkingLevels) != 0 {
		t.Fatalf("empty set: errs=%v, caps=%#v", errs, empty.ThinkingLevels)
	}
	if again := ValidateCapabilityLevels("p", empty); len(again) != 1 {
		t.Fatalf("second validation must fail identically, got: %v", again)
	}
	noneOnly := &Capabilities{ThinkingLevels: []string{"NONE"}}
	if errs := ValidateCapabilityLevels("p", noneOnly); len(errs) != 1 ||
		len(noneOnly.ThinkingLevels) != 1 || noneOnly.ThinkingLevels[0] != "NONE" {
		t.Fatalf("none-only set: errs=%v, caps=%q", errs, noneOnly.ThinkingLevels)
	}
	if again := ValidateCapabilityLevels("p", noneOnly); len(again) != 1 {
		t.Fatalf("second validation must fail identically, got: %v", again)
	}
	okCaps := &Capabilities{ThinkingLevels: []string{" XHIGH ", "low", "xhigh"}}
	if errs := ValidateCapabilityLevels("p", okCaps); len(errs) != 0 {
		t.Fatalf("valid set rejected: %v", errs)
	}
	if want := []string{"low", "xhigh"}; !reflect.DeepEqual(okCaps.ThinkingLevels, want) {
		t.Fatalf("accepted set not normalized in place: %q", okCaps.ThinkingLevels)
	}
}
