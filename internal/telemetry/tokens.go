package telemetry

import "github.com/prometheus/client_golang/prometheus"

// TokenUsage is the token usage an upstream reported for one relayed response.
//
// InputTokens is the total prompt size, cached tokens included: OpenAI's prompt_tokens
// (Chat Completions) or input_tokens (Responses) as reported, and for Anthropic Messages
// input_tokens + cache_creation_input_tokens + cache_read_input_tokens. OutputTokens is
// completion_tokens / output_tokens, which for reasoning models includes reasoning tokens.
// A nil *TokenUsage on a DecisionRecord means the upstream reported none: marv never
// estimates usage, so nothing is added to marv_tokens_total for that response.
type TokenUsage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// tokenMetrics holds the token-usage counters. Labels are the committed upstream
// provider and model (config- or catalog-bounded, like marv_request_duration_seconds),
// never anything a client sends.
type tokenMetrics struct {
	tokens  *prometheus.CounterVec
	missing *prometheus.CounterVec
}

func newTokenMetrics() *tokenMetrics {
	return &tokenMetrics{
		tokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "marv_tokens_total",
			Help: "Tokens the upstream reported in the usage of responses marv relayed, by direction: input (the whole prompt, cache reads and writes included) or output (reasoning tokens included). Responses whose upstream reported no usage add nothing; see marv_token_usage_missing_total.",
		}, []string{"upstream_provider", "upstream_model", "direction"}),
		missing: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "marv_token_usage_missing_total",
			Help: "Successful (2xx) responses relayed from the upstream without any token usage (for example an OpenAI Chat Completions stream whose client did not set stream_options.include_usage). Their tokens are not in marv_tokens_total.",
		}, []string{"upstream_provider", "upstream_model"}),
	}
}

func (m *tokenMetrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{m.tokens, m.missing}
}

// record counts one decision's reported usage. Only committed attempts (those with an
// upstream provider on the record) count.
func (m *tokenMetrics) record(rec *DecisionRecord) {
	if m == nil || rec.UpstreamProvider == "" {
		return
	}
	if u := rec.Usage; u != nil {
		// Counter.Add panics on a negative value; a broken upstream must not crash marv.
		if u.InputTokens > 0 {
			m.tokens.WithLabelValues(rec.UpstreamProvider, rec.UpstreamModel, "input").Add(float64(u.InputTokens))
		}
		if u.OutputTokens > 0 {
			m.tokens.WithLabelValues(rec.UpstreamProvider, rec.UpstreamModel, "output").Add(float64(u.OutputTokens))
		}
		return
	}
	if rec.StatusCode >= 200 && rec.StatusCode < 300 {
		m.missing.WithLabelValues(rec.UpstreamProvider, rec.UpstreamModel).Inc()
	}
}
