package telemetry

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mwpastore/marv/internal/config"
)

func TestCollectorCardinalityNumericStatusAndPruneAttribution(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	col := New(config.TelemetryConfig{
		RingBufferMaxBytes: 4096,
		DebugBodyMaxBytes:  64,
	}, logger)

	// Record 50 distinct client-controlled random requested_model strings that all failed
	// or resolved to virtual/coder: Prometheus MUST stay bounded to route_model!
	for i := 0; i < 50; i++ {
		col.RecordDecision(DecisionRecord{
			VirtualKeyID:   "k1",
			RequestedModel: "random-garbage-" + string(rune('a'+i%26)) + string(rune('0'+i%10)),
			RouteModel:     "", // unresolved -> "unknown" bucket
			StatusCode:     404,
		})
	}
	col.RecordDecision(DecisionRecord{
		VirtualKeyID:   "k1",
		RequestedModel: "virtual/outer",
		RouteModel:     "virtual/outer",
		StatusCode:     529,
		VirtualPath:    []string{"virtual/outer", "virtual/inner"},
		PrunedClasses: []PrunedClass{
			{VirtualModel: "virtual/outer", Class: "small", Reason: "capability:no vision"},
		},
	})

	mfs, err := col.Registry().Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range mfs {
		switch mf.GetName() {
		case "marv_requests_total":
			if len(mf.GetMetric()) != 2 {
				t.Fatalf("expected bounded 2 series (404 unknown + 529 virtual/outer), got %d", len(mf.GetMetric()))
			}
			for _, m := range mf.GetMetric() {
				for _, lp := range m.GetLabel() {
					if lp.GetName() == "status" && lp.GetValue() != "404" && lp.GetValue() != "529" {
						t.Fatalf("expected numeric status label 404 or 529, got %q", lp.GetValue())
					}
					if lp.GetName() == "route_model" && strings.HasPrefix(lp.GetValue(), "random-garbage") {
						t.Fatalf("unbounded client requested_model leaked into Prometheus label: %q", lp.GetValue())
					}
				}
			}
		case "marv_pruned_classes_total":
			if len(mf.GetMetric()) != 1 {
				t.Fatalf("expected 1 prune metric, got %d", len(mf.GetMetric()))
			}
			for _, lp := range mf.GetMetric()[0].GetLabel() {
				if lp.GetName() == "virtual_model" && lp.GetValue() != "virtual/outer" {
					t.Fatalf("expected prune attributed to virtual/outer (not virtual/inner), got %q", lp.GetValue())
				}
			}
		}
	}
}

func TestRingBufferAccountsForAllFields(t *testing.T) {
	rb := NewRingBuffer(1024)
	bigErr := strings.Repeat("E", 600)
	for i := 0; i < 5; i++ {
		rb.Push(DecisionRecord{
			RequestID:       "req",
			ClassifierError: bigErr,
			VirtualPath:     []string{"virtual/a", "virtual/b"},
		})
	}
	if rb.SizeBytes() > 1024 {
		t.Fatalf("ring buffer exceeded maxBytes (1024): cur=%d", rb.SizeBytes())
	}
	if got := len(rb.Recent(10)); got != 1 {
		t.Fatalf("expected eviction down to 1 entry under 1024 byte cap, got %d", got)
	}
}

func TestSanitizeDebugBodyBase64UTF8AndLocalOnly(t *testing.T) {
	col := New(config.TelemetryConfig{
		DebugBodyMaxBytes: 120,
	}, nil)

	// 1. Local-only redaction.
	if got := col.SanitizeDebugBody([]byte(`{"secret":"abc"}`), true, true); got != "[REDACTED: local-only request]" {
		t.Fatalf("expected local-only redaction, got %q", got)
	}

	// 2. Scrubs BOTH OpenAI data: URLs and Anthropic {"type":"base64","data":"..."} blocks.
	b64 := strings.Repeat("QUFB", 30)
	anthropicJSON := `{"source":{"type":"base64","media_type":"image/png","data":"` + b64 + `"}}`
	san := col.SanitizeDebugBody([]byte(anthropicJSON), false, true)
	if strings.Contains(san, "QUFB") {
		t.Fatalf("expected Anthropic base64 data redacted, got %q", san)
	}

	openAIJSON := `{"url":"data:image/png;base64,` + b64 + `"}`
	san2 := col.SanitizeDebugBody([]byte(openAIJSON), false, true)
	if strings.Contains(san2, "QUFB") {
		t.Fatalf("expected OpenAI data: URL base64 redacted, got %q", san2)
	}

	// 3. UTF-8 safe truncation never splits mid-rune.
	multi := strings.Repeat("日", 80) // 240 bytes
	trunc := col.SanitizeDebugBody([]byte(multi), false, true)
	if !utf8.ValidString(trunc) {
		t.Fatalf("SanitizeDebugBody produced invalid UTF-8: %q", trunc)
	}
}

func TestCollectorCountsStatePinnedRequests(t *testing.T) {
	col := New(config.TelemetryConfig{RingBufferMaxBytes: 4096}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	// An unpinned request and a value that is not one of the StatePin* constants add nothing.
	for _, pin := range []string{"", StatePinKey, StatePinTarget, StatePinTargetKey, "key", "", "resp_abc123", "Key"} {
		col.RecordDecision(DecisionRecord{VirtualKeyID: "k1", RouteModel: "cloud/m", StatusCode: 200, StatePin: pin})
	}

	mfs, err := col.Registry().Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	got := map[string]float64{}
	for _, mf := range mfs {
		if mf.GetName() != "marv_response_state_pinned_requests_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "state_pin" {
					got[lp.GetValue()] = m.GetCounter().GetValue()
				}
			}
		}
	}
	want := map[string]float64{"key": 2, "target": 1, "target+key": 1}
	if len(got) != len(want) {
		t.Fatalf("series = %v, want %v (an unpinned request or an unknown value adds no series)", got, want)
	}
	for pin, n := range want {
		if got[pin] != n {
			t.Errorf("state_pin=%q: %v, want %v", pin, got[pin], n)
		}
	}
}
