package config

import "fmt"

// validateEscalationPolicy accepts an unset sessions.escalation_policy (Load
// defaults it to "high_water_mark") or "high_water_mark", the only policy the
// router implements. "reclassify_on_trigger" is refused with a pointer to the
// issue tracking it, rather than being accepted and quietly behaving differently.
func validateEscalationPolicy(policy string) error {
	switch policy {
	case "", "high_water_mark":
		return nil
	case "reclassify_on_trigger":
		return fmt.Errorf("sessions.escalation_policy 'reclassify_on_trigger' is not implemented in this release; " +
			"set it to 'high_water_mark' or remove the field (unset defaults to 'high_water_mark'); " +
			"see https://github.com/mwpastore/marv/issues/23")
	default:
		return fmt.Errorf("sessions.escalation_policy must be 'high_water_mark', got %q", policy)
	}
}
