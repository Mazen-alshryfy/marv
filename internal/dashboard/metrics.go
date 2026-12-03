package dashboard

import (
	"strconv"
	"strings"

	"github.com/mwpastore/marv/internal/telemetry"
	dto "github.com/prometheus/client_model/go"
)

func metricsKey(provider, model string) string {
	return provider + "\x00" + model
}

// extractMetrics gathers the telemetry registry and reduces it to per-upstream-model
// aggregates (requests/errors, latency quantiles, TTFT quantiles, fallbacks).
func extractMetrics(tel *telemetry.Collector) map[string]*ModelMetrics {
	out := make(map[string]*ModelMetrics)
	if tel == nil {
		return out
	}
	families, err := tel.Registry().Gather()
	if err != nil {
		return out
	}

	ensure := func(provider, model string) *ModelMetrics {
		k := metricsKey(provider, model)
		mm, ok := out[k]
		if !ok {
			mm = &ModelMetrics{}
			out[k] = mm
		}
		return mm
	}

	for _, fam := range families {
		switch fam.GetName() {
		case "marv_requests_total":
			for _, m := range fam.GetMetric() {
				provider, model, status := labelValues(m, "upstream_provider", "upstream_model", "status")
				if provider == "" || model == "" || m.GetCounter() == nil {
					continue
				}
				mm := ensure(provider, model)
				mm.Requests += int64(m.GetCounter().GetValue())
				if code, err := strconv.Atoi(status); err == nil && code >= 400 {
					mm.Errors += int64(m.GetCounter().GetValue())
				}
			}
		case "marv_request_duration_seconds":
			for _, m := range fam.GetMetric() {
				provider, model, _ := labelValues(m, "upstream_provider", "upstream_model", "")
				if provider == "" || model == "" || m.GetHistogram() == nil {
					continue
				}
				mm := ensure(provider, model)
				if p50 := histogramQuantile(m.GetHistogram(), 0.50); p50 > 0 {
					ms := int64(p50 * 1000)
					mm.P50Ms = &ms
				}
				if p95 := histogramQuantile(m.GetHistogram(), 0.95); p95 > 0 {
					ms := int64(p95 * 1000)
					mm.P95Ms = &ms
				}
			}
		case "marv_ttft_seconds":
			for _, m := range fam.GetMetric() {
				provider, model, _ := labelValues(m, "upstream_provider", "upstream_model", "")
				if provider == "" || model == "" || m.GetHistogram() == nil {
					continue
				}
				mm := ensure(provider, model)
				if q := histogramQuantile(m.GetHistogram(), 0.50); q > 0 {
					ms := int64(q * 1000)
					mm.TTFTP50Ms = &ms
				}
				if q := histogramQuantile(m.GetHistogram(), 0.99); q > 0 {
					ms := int64(q * 1000)
					mm.TTFTP99Ms = &ms
				}
			}
		case "marv_fallbacks_total":
			// Fallbacks are tracked per originating canonical model; fold them
			// into the originating model's own aggregate.
			for _, m := range fam.GetMetric() {
				from, _, _ := labelValues(m, "from_model", "", "")
				if from == "" || m.GetCounter() == nil {
					continue
				}
				provider, model := splitCanonical(from)
				if model == "" {
					continue
				}
				ensure(provider, model).Fallbacks += int64(m.GetCounter().GetValue())
			}
		}
	}
	return out
}

// labelValues returns the requested label values (missing labels yield "").
// The final argument may be "" to request only two labels.
func labelValues(m *dto.Metric, names ...string) (string, string, string) {
	vals := map[string]string{}
	for _, lp := range m.GetLabel() {
		vals[lp.GetName()] = lp.GetValue()
	}
	get := func(i int) string {
		if i >= len(names) || names[i] == "" {
			return ""
		}
		return vals[names[i]]
	}
	return get(0), get(1), get(2)
}

// splitCanonical splits a canonical <provider>/<model> ID on the first '/'.
func splitCanonical(canonicalID string) (provider, model string) {
	idx := strings.IndexByte(canonicalID, '/')
	if idx <= 0 {
		return canonicalID, ""
	}
	return canonicalID[:idx], canonicalID[idx+1:]
}

// histogramQuantile estimates the q-quantile (0..1) of a Prometheus histogram
// by linear interpolation between bucket upper bounds; 0 when no samples.
func histogramQuantile(h *dto.Histogram, q float64) float64 {
	total := h.GetSampleCount()
	if total == 0 {
		return 0
	}
	target := float64(total) * q
	var prevBound, prevCum float64
	for _, b := range h.GetBucket() {
		cum := float64(b.GetCumulativeCount())
		if cum >= target {
			span := b.GetUpperBound() - prevBound
			if span <= 0 {
				return b.GetUpperBound()
			}
			frac := (target - prevCum) / (cum - prevCum)
			if frac < 0 {
				frac = 0
			}
			if frac > 1 {
				frac = 1
			}
			return prevBound + frac*span
		}
		prevBound = b.GetUpperBound()
		prevCum = cum
	}
	return 0
}
