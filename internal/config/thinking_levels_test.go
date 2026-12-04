package config

import (
	"encoding/json"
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
	// A nil override leaves the base set untouched.
	if got := base.Merge(&Capabilities{}); len(got.ThinkingLevels) != 2 {
		t.Fatalf("unset override must keep the base levels: %v", got.ThinkingLevels)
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
