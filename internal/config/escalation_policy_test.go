package config

import (
	"strings"
	"testing"
)

// reclassify_on_trigger is not implemented (#23), so it must be refused at load
// with a message that tells the operator what to set instead, rather than being
// accepted and quietly routing without the high-water-mark floor.
func TestEscalationPolicyValidation(t *testing.T) {
	load := func(t *testing.T, sessions string) (*Config, error) {
		t.Helper()
		return Load([]byte(dashboardTestBase+sessions), LoadOptions{})
	}

	t.Run("reclassify_on_trigger is rejected with guidance", func(t *testing.T) {
		for _, enabled := range []string{"true", "false"} {
			_, err := load(t, "sessions:\n  enabled: "+enabled+"\n  escalation_policy: reclassify_on_trigger\n")
			if err == nil {
				t.Fatalf("enabled=%s: expected reclassify_on_trigger to be rejected", enabled)
			}
			for _, want := range []string{
				"sessions.escalation_policy 'reclassify_on_trigger' is not implemented",
				"'high_water_mark'",
				"unset defaults to 'high_water_mark'",
				"https://github.com/mwpastore/marv/issues/23",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("enabled=%s: error %q does not mention %q", enabled, err, want)
				}
			}
		}
	})

	t.Run("unknown value is rejected without offering reclassify_on_trigger", func(t *testing.T) {
		_, err := load(t, "sessions:\n  enabled: true\n  escalation_policy: bogus\n")
		if err == nil || !strings.Contains(err.Error(), `sessions.escalation_policy must be 'high_water_mark', got "bogus"`) {
			t.Fatalf("expected bogus policy to be rejected, got %v", err)
		}
		if strings.Contains(err.Error(), "reclassify_on_trigger") {
			t.Errorf("error should not offer reclassify_on_trigger: %v", err)
		}
	})

	t.Run("high_water_mark and unset load as high_water_mark", func(t *testing.T) {
		for name, sessions := range map[string]string{
			"explicit": "sessions:\n  enabled: true\n  escalation_policy: high_water_mark\n",
			"unset":    "sessions:\n  enabled: true\n",
			"absent":   "",
		} {
			cfg, err := load(t, sessions)
			if err != nil {
				t.Fatalf("%s: unexpected error: %v", name, err)
			}
			if got := cfg.Sessions.EscalationPolicy; got != "high_water_mark" {
				t.Errorf("%s: escalation_policy = %q, want high_water_mark", name, got)
			}
		}
	})
}
