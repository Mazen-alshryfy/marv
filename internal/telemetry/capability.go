package telemetry

import "github.com/mwpastore/marv/internal/config"

// CapabilityRejection is one routing target a capability check dropped, with
// the source of the failing value: the layer that set it and, for marv's
// embedded table, the matched rule and its source URL. Values come from config
// and the embedded table, never from request content.
type CapabilityRejection struct {
	Target string                   `json:"target"`
	Field  string                   `json:"field"`
	Detail string                   `json:"detail"`
	Source *config.CapabilitySource `json:"source,omitempty"`
}

func capabilityRejectionsBytes(crs []CapabilityRejection) int {
	n := 0
	for _, cr := range crs {
		n += len(cr.Target) + len(cr.Field) + len(cr.Detail) + 64
		if cr.Source != nil {
			n += len(cr.Source.Kind) + len(cr.Source.Rule) + len(cr.Source.URL) + 32
		}
	}
	return n
}
