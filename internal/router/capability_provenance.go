package router

import (
	"errors"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
)

// maxCapabilityRejections bounds Decision.CapabilityRejections. Targets come from
// config, so the list is already bounded; this only caps a pathological config.
const maxCapabilityRejections = 32

// CapabilityRejection is one target a capability check dropped while routing a
// request, with where the failing value came from. Operator-facing only (the
// decision record): Source can name an embedded-table rule, which for an
// aliased model reveals the upstream model ID.
type CapabilityRejection struct {
	Target string                   `json:"target"`
	Field  string                   `json:"field"`
	Detail string                   `json:"detail"`
	Source *config.CapabilitySource `json:"source,omitempty"`
}

// checkTargetCapabilitiesFor is checkTargetCapabilities that also records a
// failure on dec (when non-nil). It never changes the outcome.
func (r *Router) checkTargetCapabilitiesFor(dec *Decision, canonicalID string, reqCaps catalog.RequestCapabilities) error {
	err := r.checkTargetCapabilities(canonicalID, reqCaps)
	if err != nil && dec != nil {
		dec.noteCapabilityRejection(canonicalID, err)
	}
	return err
}

// noteCapabilityRejection appends a rejection, once per (target, field).
func (d *Decision) noteCapabilityRejection(target string, err error) {
	var ce *catalog.CapabilityError
	if !errors.As(err, &ce) {
		return
	}
	for _, cr := range d.CapabilityRejections {
		if cr.Target == target && cr.Field == ce.Field {
			return
		}
	}
	if len(d.CapabilityRejections) >= maxCapabilityRejections {
		return
	}
	d.CapabilityRejections = append(d.CapabilityRejections, CapabilityRejection{
		Target: target,
		Field:  ce.Field,
		Detail: ce.Detail,
		Source: ce.Source,
	})
}
