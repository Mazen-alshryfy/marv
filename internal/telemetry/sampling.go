package telemetry

import (
	"encoding/binary"
	"encoding/hex"
)

// traceIDRatioSampled is the OpenTelemetry TraceIDRatioBased decision: sampled when the
// low 63 bits of the trace ID's last 8 bytes fall below ratio * 2^63. It is deterministic
// per trace ID, so every service using the same rule agrees on the same traces.
func traceIDRatioSampled(traceID string, ratio float64) bool {
	if ratio >= 1 {
		return true
	}
	if !(ratio > 0) { // also false for NaN
		return false
	}
	b, err := hex.DecodeString(traceID)
	if err != nil || len(b) != 16 {
		return false
	}
	bound := uint64(ratio * (1 << 63))
	return binary.BigEndian.Uint64(b[8:16])>>1 < bound
}
