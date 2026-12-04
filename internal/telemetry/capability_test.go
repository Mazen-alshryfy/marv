package telemetry

import (
	"strings"
	"testing"

	"github.com/mwpastore/marv/internal/config"
)

// Capability rejections count toward a record's ring-buffer size.
func TestRingBufferAccountsForCapabilityRejections(t *testing.T) {
	base := DecisionRecord{RequestID: "req"}
	with := base
	with.CapabilityRejections = []CapabilityRejection{{
		Target: "oai/m", Field: "max_output_tokens", Detail: "requested max_tokens (2) exceed max_output_tokens (1)",
		Source: &config.CapabilitySource{Kind: config.SourceEmbeddedTable, Rule: "m", URL: "https://example.test/" + strings.Repeat("x", 200)},
	}}
	if estimateRecordBytes(with) <= estimateRecordBytes(base)+200 {
		t.Fatalf("capability rejections not counted: %d vs %d", estimateRecordBytes(with), estimateRecordBytes(base))
	}
}
