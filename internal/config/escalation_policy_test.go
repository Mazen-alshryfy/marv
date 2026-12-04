package config

import (
	"strings"
	"testing"
)

// Both escalation policies are implemented in internal/router, so both load
// without an "unimplemented" startup warning; unset defaults to
// high_water_mark and anything else is still rejected.
func TestEscalationPolicyValidation(t *testing.T) {
	load := func(sessions string) (*Config, error) {
		return Load([]byte(dashboardTestBase+sessions), LoadOptions{})
	}

	for name, tc := range map[string]struct {
		sessions string
		want     string
	}{
		"high_water_mark":       {"sessions:\n  enabled: true\n  escalation_policy: high_water_mark\n", "high_water_mark"},
		"reclassify_on_trigger": {"sessions:\n  enabled: true\n  escalation_policy: reclassify_on_trigger\n", "reclassify_on_trigger"},
		"unset":                 {"sessions:\n  enabled: true\n", "high_water_mark"},
		"absent":                {"", "high_water_mark"},
	} {
		cfg, err := load(tc.sessions)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", name, err)
		}
		if got := cfg.Sessions.EscalationPolicy; got != tc.want {
			t.Errorf("%s: escalation_policy = %q, want %q", name, got, tc.want)
		}
		for _, w := range cfg.UnimplementedWarnings() {
			if strings.Contains(w, "escalation_policy") {
				t.Errorf("%s: unexpected startup warning %q", name, w)
			}
		}
	}

	if _, err := load("sessions:\n  enabled: true\n  escalation_policy: bogus\n"); err == nil ||
		!strings.Contains(err.Error(), "sessions.escalation_policy must be") {
		t.Fatalf("expected unknown escalation_policy to be rejected, got %v", err)
	}
}
