package dashboard

import (
	"math"
	"strconv"

	"github.com/mwpastore/marv/internal/telemetry"
	dto "github.com/prometheus/client_model/go"
)

func upstreamKey(provider, model string) string {
	return provider + "\x00" + model
}

// metricsIndex holds the gathered Prometheus data in the two key spaces the
// dashboard needs:
//
//   - upstream aggregates (request/error counters and the latency histograms)
//     are recorded per (upstream_provider, upstream_model), because that is a
//     property of the serving model, not of the alias a client used;
//   - fallback counters are recorded per originating *canonical* model ID, so
//     an aliased model's fallbacks land on the alias row clients actually
//     address rather than vanishing into the raw upstream ID.
//
// forModel merges the two for one catalog entry.
type metricsIndex struct {
	byUpstream  map[string]*ModelMetrics
	byCanonical map[string]*ModelMetrics
}

func (mi *metricsIndex) forModel(provider, upstreamID, canonicalID string) *ModelMetrics {
	if mi == nil {
		return nil
	}
	var up, can *ModelMetrics
	if upstreamID != "" {
		up = mi.byUpstream[upstreamKey(provider, upstreamID)]
	}
	if canonicalID != "" {
		can = mi.byCanonical[canonicalID]
	}
	if up == nil && can == nil {
		return nil
	}
	out := ModelMetrics{}
	if up != nil {
		out = *up
	}
	if can != nil {
		out.Fallbacks = can.Fallbacks
	}
	return &out
}

// extractMetrics gathers the telemetry registry and reduces it to per-model
// aggregates in both key spaces (requests/errors, latency quantiles, TTFT
// quantiles, and fallbacks by canonical model).
func extractMetrics(tel *telemetry.Collector) *metricsIndex {
	idx := &metricsIndex{
		byUpstream:  make(map[string]*ModelMetrics),
		byCanonical: make(map[string]*ModelMetrics),
	}
	if tel == nil {
		return idx
	}
	families, err := tel.Registry().Gather()
	if err != nil {
		return idx
	}

	ensureUpstream := func(provider, model string) *ModelMetrics {
		k := upstreamKey(provider, model)
		mm, ok := idx.byUpstream[k]
		if !ok {
			mm = &ModelMetrics{}
			idx.byUpstream[k] = mm
		}
		return mm
	}
	ensureCanonical := func(canonicalID string) *ModelMetrics {
		mm, ok := idx.byCanonical[canonicalID]
		if !ok {
			mm = &ModelMetrics{}
			idx.byCanonical[canonicalID] = mm
		}
		return mm
	}

	// setQuantile stores a ms quantile, rounding rather than truncating (a
	// 999.6ms p95 must not render as "999 ms") and keeping sub-millisecond
	// results instead of discarding them as "no data". Values that fall in the
	// implicit +Inf bucket are stored as the highest finite bound and flagged
	// as a lower bound so the UI can render "> 10 s" rather than dropping the
	// column exactly when a model gets slow.
	setQuantile := func(dst **int64, overflow *bool, seconds float64, lowerBound bool) {
		ms := msFromSeconds(seconds)
		*dst = &ms
		*overflow = lowerBound
	}

	for _, fam := range families {
		switch fam.GetName() {
		case "marv_requests_total":
			for _, m := range fam.GetMetric() {
				provider, model, status := labelValues(m, "upstream_provider", "upstream_model", "status")
				if provider == "" || model == "" || m.GetCounter() == nil {
					continue
				}
				mm := ensureUpstream(provider, model)
				mm.Requests += int64(m.GetCounter().GetValue())
				// status="0" records transport/dial/TTFT-timeout failures before
				// an HTTP status code was received; count them alongside 4xx/5xx.
				if code, err := strconv.Atoi(status); err == nil && (code == 0 || code >= 400) {
					mm.Errors += int64(m.GetCounter().GetValue())
				}
			}
		case "marv_request_duration_seconds":
			for _, m := range fam.GetMetric() {
				provider, model, _ := labelValues(m, "upstream_provider", "upstream_model", "")
				if provider == "" || model == "" || m.GetHistogram() == nil {
					continue
				}
				mm := ensureUpstream(provider, model)
				if v, ok, lb := histogramQuantile(m.GetHistogram(), 0.50); ok {
					setQuantile(&mm.P50Ms, &mm.P50AtLeast, v, lb)
				}
				if v, ok, lb := histogramQuantile(m.GetHistogram(), 0.95); ok {
					setQuantile(&mm.P95Ms, &mm.P95AtLeast, v, lb)
				}
			}
		case "marv_ttft_seconds":
			for _, m := range fam.GetMetric() {
				provider, model, _ := labelValues(m, "upstream_provider", "upstream_model", "")
				if provider == "" || model == "" || m.GetHistogram() == nil {
					continue
				}
				mm := ensureUpstream(provider, model)
				if v, ok, lb := histogramQuantile(m.GetHistogram(), 0.50); ok {
					setQuantile(&mm.TTFTP50Ms, &mm.TTFTP50AtLeast, v, lb)
				}
				if v, ok, lb := histogramQuantile(m.GetHistogram(), 0.99); ok {
					setQuantile(&mm.TTFTP99Ms, &mm.TTFTP99AtLeast, v, lb)
				}
			}
		case "marv_fallbacks_total":
			// Fallbacks are counted per originating canonical model (which is
			// what a client addressed), so they key on the canonical ID.
			for _, m := range fam.GetMetric() {
				from, _, _ := labelValues(m, "from_model", "", "")
				if from == "" || m.GetCounter() == nil {
					continue
				}
				ensureCanonical(from).Fallbacks += int64(m.GetCounter().GetValue())
			}
		}
	}
	return idx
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

// msFromSeconds converts an interpolated quantile to milliseconds, rounding
// rather than truncating so a 0.75ms result does not become "0 ms" and a
// 999.6ms result does not become "999 ms".
func msFromSeconds(seconds float64) int64 {
	return int64(math.Round(seconds * 1000))
}

// histogramQuantile estimates the q-quantile (0..1) of a Prometheus histogram
// by linear interpolation between bucket upper bounds.
//
// It reports ok=false when the histogram holds no observations, and
// lowerBound=true when the target rank lies in the implicit +Inf bucket (the
// gathered buckets never include it): the returned value is then the highest
// finite upper bound, i.e. a lower bound on the true quantile rather than an
// estimate. Returning 0/"no data" there is what made latency columns go blank
// for precisely the slowest models.
func histogramQuantile(h *dto.Histogram, q float64) (value float64, ok bool, lowerBound bool) {
	total := float64(h.GetSampleCount())
	if total == 0 {
		return 0, false, false
	}
	buckets := h.GetBucket()
	if len(buckets) == 0 {
		return 0, false, false
	}
	target := total * q
	var prevBound, prevCum float64
	for _, b := range buckets {
		cum := float64(b.GetCumulativeCount())
		if cum >= target {
			span := b.GetUpperBound() - prevBound
			if span <= 0 {
				return b.GetUpperBound(), true, false
			}
			denom := cum - prevCum
			if denom <= 0 {
				return b.GetUpperBound(), true, false
			}
			frac := (target - prevCum) / denom
			if frac < 0 {
				frac = 0
			}
			if frac > 1 {
				frac = 1
			}
			return prevBound + frac*span, true, false
		}
		prevBound = b.GetUpperBound()
		prevCum = cum
	}
	// Rank exceeds every finite bucket: the mass sits in +Inf.
	prev := buckets[len(buckets)-1].GetUpperBound()
	return prev, true, true
}
