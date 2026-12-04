package telemetry

import (
	"io"
	"log/slog"
	"testing"

	"github.com/mwpastore/marv/internal/config"
)

// counterSeries returns name's series as "label=value,..." (in label order) -> value.
func counterSeries(t *testing.T, col *Collector, name string) map[string]float64 {
	t.Helper()
	fams, err := col.Registry().Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	out := map[string]float64{}
	for _, f := range fams {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			key := ""
			for i, l := range m.GetLabel() {
				if i > 0 {
					key += ","
				}
				key += l.GetName() + "=" + l.GetValue()
			}
			out[key] = m.GetCounter().GetValue()
		}
	}
	return out
}

func TestRecordDecisionCountsReportedTokenUsage(t *testing.T) {
	col := New(config.TelemetryConfig{}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	col.RecordDecision(DecisionRecord{UpstreamProvider: "p", UpstreamModel: "m", StatusCode: 200, Usage: &TokenUsage{InputTokens: 100, OutputTokens: 7}})
	col.RecordDecision(DecisionRecord{UpstreamProvider: "p", UpstreamModel: "m", StatusCode: 200, Usage: &TokenUsage{InputTokens: 5, OutputTokens: 3}})
	// A broken upstream's negative count is ignored rather than panicking Counter.Add.
	col.RecordDecision(DecisionRecord{UpstreamProvider: "p", UpstreamModel: "m", StatusCode: 200, Usage: &TokenUsage{InputTokens: -4, OutputTokens: -1}})
	// No usage on a 2xx is counted as missing; on an error status, or with no committed
	// upstream, it is not.
	col.RecordDecision(DecisionRecord{UpstreamProvider: "p", UpstreamModel: "m", StatusCode: 200})
	col.RecordDecision(DecisionRecord{UpstreamProvider: "p", UpstreamModel: "m", StatusCode: 502})
	col.RecordDecision(DecisionRecord{StatusCode: 503, Usage: &TokenUsage{InputTokens: 9}})

	tokens := counterSeries(t, col, "marv_tokens_total")
	want := map[string]float64{
		"direction=input,upstream_model=m,upstream_provider=p":  105,
		"direction=output,upstream_model=m,upstream_provider=p": 10,
	}
	if len(tokens) != len(want) {
		t.Errorf("marv_tokens_total series = %v, want %v (none without an upstream provider)", tokens, want)
	}
	for k, v := range want {
		if tokens[k] != v {
			t.Errorf("marv_tokens_total{%s} = %v, want %v", k, tokens[k], v)
		}
	}
	missing := counterSeries(t, col, "marv_token_usage_missing_total")
	if len(missing) != 1 || missing["upstream_model=m,upstream_provider=p"] != 1 {
		t.Errorf("marv_token_usage_missing_total = %v, want one series at 1", missing)
	}
}
