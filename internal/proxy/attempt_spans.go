package proxy

import (
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

// classifierAttempts copies a hop's classifier calls into the telemetry record, one trace
// span each. The error text stays log-only; export reduces it to a ClassifierErrorType code.
func classifierAttempts(in []router.ClassifierAttempt) []telemetry.ClassifierAttempt {
	if len(in) == 0 {
		return nil
	}
	out := make([]telemetry.ClassifierAttempt, len(in))
	for i, a := range in {
		out[i] = telemetry.ClassifierAttempt{Model: a.Model, Error: a.Err, Start: a.Start, Latency: a.Latency}
	}
	return out
}
