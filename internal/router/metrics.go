package router

import (
	"sort"
	"strings"

	"github.com/mwpastore/marv/internal/config"
	"github.com/prometheus/client_golang/prometheus"
)

// Circuit-breaker, slot, queue and Responses-state-map gauges are computed from live state
// at scrape time by StateCollector instead of being pushed from the request path, so:
//   - the request path takes no lock it did not take before (the collector only
//     reads CircuitBreaker.Snapshot, the same read path the dashboard uses, plus
//     the per-provider slot counters under the same mutex, each held just long
//     enough to copy a few small structs);
//   - values are current at scrape time and never go stale between requests;
//   - a series disappears as soon as its provider, pool or model leaves the
//     effective routing config or the catalog, with no deletion bookkeeping.
//
// Label values come only from the effective config and the catalog: breaker
// scopes are filtered against them before being emitted, so cardinality is
// bounded by configured providers/pools and configured or discovered models,
// never by anything a client sends.
var (
	breakerStateDesc = prometheus.NewDesc(
		"marv_circuit_breaker_state",
		"Circuit-breaker state per scope: 1 for the current state, 0 for the others. scope is model, provider (a local provider's shared scope) or pool (a gpu_pool's shared scope). An open breaker whose cooldown has elapsed reports half_open: it admits the next request as its canary.",
		[]string{"scope", "provider", "model", "pool", "state"}, nil,
	)
	providerInFlightDesc = prometheus.NewDesc(
		"marv_provider_in_flight_requests",
		"Upstream requests marv currently has in flight to the provider (the count slot saturation is judged on).",
		[]string{"provider"}, nil,
	)
	providerSlotsDesc = prometheus.NewDesc(
		"marv_provider_slots",
		"Total llama.cpp slots the provider reported on its last /props or /slots poll.",
		[]string{"provider"}, nil,
	)
	providerSlotsBusyDesc = prometheus.NewDesc(
		"marv_provider_slots_busy",
		"Slots the provider reported busy on its last /slots poll, including work marv did not send.",
		[]string{"provider"}, nil,
	)
	providerSlotsPollDesc = prometheus.NewDesc(
		"marv_provider_slots_last_poll_timestamp_seconds",
		"Unix time of the provider's last slot poll. The breaker counts slots_busy only while this poll is fresh and newer than marv's last release to the provider; otherwise it uses in_flight_requests alone.",
		[]string{"provider"}, nil,
	)
	providerSlotsSaturatedDesc = prometheus.NewDesc(
		"marv_provider_slots_saturated",
		"1 while the router holds the provider saturated (utilization max(in_flight, fresh slots_busy) / slots reached the open threshold and has not yet fallen to the close threshold), else 0.",
		[]string{"provider"}, nil,
	)
	providerSlotsThresholdDesc = prometheus.NewDesc(
		"marv_provider_slots_utilization_threshold_ratio",
		"Slot utilization at which the provider is marked saturated (threshold=open) and released again (threshold=close), after gpu_pool policy overrides.",
		[]string{"provider", "threshold"}, nil,
	)
	providerQueueDesc = prometheus.NewDesc(
		"marv_provider_queue_requests",
		"Requests the provider reported on its last /metrics poll, by state: waiting (vllm:num_requests_waiting; ollaya_requests_queued) or running (vllm:num_requests_running; ollaya_requests_in_flight minus queued), including work marv did not send. Only providers whose queue depth marv polls (engine: vllm or ollaya) have this series.",
		[]string{"provider", "state"}, nil,
	)
	providerQueuePollDesc = prometheus.NewDesc(
		"marv_provider_queue_last_poll_timestamp_seconds",
		"Unix time of the provider's last successful queue-depth poll. The router ignores a reading older than two discover intervals plus the probe timeout.",
		[]string{"provider"}, nil,
	)
	providerQueueSaturatedDesc = prometheus.NewDesc(
		"marv_provider_queue_saturated",
		"1 while the router holds the provider's queue saturated (waiting reached queue_depth_open and has not yet fallen to queue_depth_close), else 0. A saturated provider is tried after every other candidate, not skipped.",
		[]string{"provider"}, nil,
	)
	providerQueueThresholdDesc = prometheus.NewDesc(
		"marv_provider_queue_depth_threshold",
		"Waiting requests at which the provider's queue is marked saturated (threshold=open) and released again (threshold=close), after gpu_pool policy overrides. Absent while the queue signal is disabled (queue_depth_open 0).",
		[]string{"provider", "threshold"}, nil,
	)
	responseStatesDesc = prometheus.NewDesc(
		"marv_response_states",
		"Entries in the map from Responses API state (stored responses and conversations, per virtual key) to the target and provider key holding it. Expired entries are removed only when looked up, so the count includes them and tends toward the map's bound; it is not a measure of live state.",
		nil, nil,
	)
)

var breakerStates = [...]BreakerState{BreakerClosed, BreakerOpen, BreakerHalfOpen}

// ProviderSlotStatus is a read-only copy of the breaker's per-provider
// concurrency and slot-saturation latch.
type ProviderSlotStatus struct {
	Provider       string
	InFlight       int
	Saturated      bool
	QueueSaturated bool
}

// ProviderSlotSnapshot returns the per-provider in-flight counts and saturation
// latches the breaker currently holds. It never re-evaluates the latch, so a
// read does not change routing state.
func (cb *CircuitBreaker) ProviderSlotSnapshot() []ProviderSlotStatus {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	out := make([]ProviderSlotStatus, 0, len(cb.providerSlots))
	for id, ps := range cb.providerSlots {
		out = append(out, ProviderSlotStatus{Provider: id, InFlight: ps.inFlight, Saturated: ps.saturated, QueueSaturated: ps.queueSaturated})
	}
	return out
}

// StateCollector is a prometheus.Collector exporting circuit-breaker state,
// per-provider slot utilization and queue depth, and the size of the Responses API
// state map, read from the router's live state at scrape time.
type StateCollector struct {
	r *Router
}

// NewStateCollector returns a collector over the router's breaker, effective
// config and catalog. Register it once on the telemetry registry.
func NewStateCollector(r *Router) *StateCollector {
	return &StateCollector{r: r}
}

// Describe implements prometheus.Collector.
func (c *StateCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- breakerStateDesc
	ch <- providerInFlightDesc
	ch <- providerSlotsDesc
	ch <- providerSlotsBusyDesc
	ch <- providerSlotsPollDesc
	ch <- providerSlotsSaturatedDesc
	ch <- providerSlotsThresholdDesc
	ch <- providerQueueDesc
	ch <- providerQueuePollDesc
	ch <- providerQueueSaturatedDesc
	ch <- providerQueueThresholdDesc
	ch <- responseStatesDesc
}

// Collect implements prometheus.Collector.
func (c *StateCollector) Collect(ch chan<- prometheus.Metric) {
	if states := c.r.ResponseStates(); states != nil {
		ch <- prometheus.MustNewConstMetric(responseStatesDesc, prometheus.GaugeValue, float64(states.Len()))
	}
	cfg := c.r.Snapshot().Cfg
	cb := c.r.Breaker()
	if cfg == nil || cb == nil {
		return
	}
	c.collectBreakers(ch, cfg, cb)
	c.collectProviders(ch, cfg, cb)
}

func (c *StateCollector) collectBreakers(ch chan<- prometheus.Metric, cfg *config.Config, cb *CircuitBreaker) {
	pools := make(map[string]struct{})
	for _, p := range cfg.Providers {
		if p != nil && p.GPUPool != "" {
			pools[p.GPUPool] = struct{}{}
		}
	}
	var referenced map[string]struct{} // built lazily: only model scopes need it

	now := cb.now()
	for _, st := range cb.Snapshot() {
		var provider, model, pool, scope string
		switch {
		case strings.HasPrefix(st.Scope, "model:"):
			canonical := strings.TrimPrefix(st.Scope, "model:")
			ref, err := config.ParseModelRef(canonical)
			if err != nil {
				continue
			}
			if p := cfg.Providers[ref.Provider]; p == nil {
				continue
			}
			if referenced == nil {
				referenced = make(map[string]struct{})
				for _, m := range cfg.ReferencedRealModels() {
					referenced[m.String()] = struct{}{}
				}
			}
			if _, ok := referenced[canonical]; !ok {
				if c.r.catalog == nil {
					continue
				}
				if _, ok := c.r.catalog.Get(canonical); !ok {
					continue
				}
			}
			scope, provider, model = "model", ref.Provider, ref.Model
		case strings.HasPrefix(st.Scope, "provider:"):
			id := strings.TrimPrefix(st.Scope, "provider:")
			// Only a scope the current config would still create: a local provider
			// that is not in a gpu_pool (pool membership moves it to the pool scope).
			if cb.sharedScopeKey(id, cfg.Providers[id]) != st.Scope {
				continue
			}
			scope, provider = "provider", id
		case strings.HasPrefix(st.Scope, "pool:"):
			name := strings.TrimPrefix(st.Scope, "pool:")
			if _, ok := pools[name]; !ok {
				continue
			}
			scope, pool = "pool", name
		default:
			continue
		}

		state := st.State
		if state == BreakerOpen && !now.Before(st.OpenUntil) {
			state = BreakerHalfOpen
		}
		for _, s := range breakerStates {
			v := 0.0
			if s == state {
				v = 1
			}
			ch <- prometheus.MustNewConstMetric(breakerStateDesc, prometheus.GaugeValue, v, scope, provider, model, pool, string(s))
		}
	}
}

func (c *StateCollector) collectProviders(ch chan<- prometheus.Metric, cfg *config.Config, cb *CircuitBreaker) {
	latch := make(map[string]ProviderSlotStatus)
	for _, ps := range cb.ProviderSlotSnapshot() {
		latch[ps.Provider] = ps
	}
	ids := make([]string, 0, len(cfg.Providers))
	for id, p := range cfg.Providers {
		if p != nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)

	for _, id := range ids {
		ps := latch[id]
		ch <- prometheus.MustNewConstMetric(providerInFlightDesc, prometheus.GaugeValue, float64(ps.InFlight), id)

		if c.r.catalog == nil {
			continue
		}
		c.collectQueue(ch, cb, id, cfg.Providers[id], ps)
		slots, ok := c.r.catalog.ProviderSlots(id)
		if !ok {
			continue
		}
		saturated := 0.0
		if ps.Saturated {
			saturated = 1
		}
		pol := cb.policyFor(cfg.Providers[id])
		ch <- prometheus.MustNewConstMetric(providerSlotsDesc, prometheus.GaugeValue, float64(slots.Total), id)
		ch <- prometheus.MustNewConstMetric(providerSlotsBusyDesc, prometheus.GaugeValue, float64(slots.Busy), id)
		if !slots.UpdatedAt.IsZero() {
			ch <- prometheus.MustNewConstMetric(providerSlotsPollDesc, prometheus.GaugeValue, float64(slots.UpdatedAt.UnixNano())/1e9, id)
		}
		ch <- prometheus.MustNewConstMetric(providerSlotsSaturatedDesc, prometheus.GaugeValue, saturated, id)
		ch <- prometheus.MustNewConstMetric(providerSlotsThresholdDesc, prometheus.GaugeValue, pol.SlotUtilizationOpen, id, "open")
		ch <- prometheus.MustNewConstMetric(providerSlotsThresholdDesc, prometheus.GaugeValue, pol.SlotUtilizationClose, id, "close")
	}
}

// collectQueue exports the provider's polled request-queue depth (vLLM or Ollaya /metrics), when the
// catalog has a reading for it.
func (c *StateCollector) collectQueue(ch chan<- prometheus.Metric, cb *CircuitBreaker, id string, pCfg *config.ProviderConfig, ps ProviderSlotStatus) {
	q, ok := c.r.catalog.ProviderQueue(id)
	if !ok {
		return
	}
	ch <- prometheus.MustNewConstMetric(providerQueueDesc, prometheus.GaugeValue, float64(q.Waiting), id, "waiting")
	ch <- prometheus.MustNewConstMetric(providerQueueDesc, prometheus.GaugeValue, float64(q.Running), id, "running")
	if !q.UpdatedAt.IsZero() {
		ch <- prometheus.MustNewConstMetric(providerQueuePollDesc, prometheus.GaugeValue, float64(q.UpdatedAt.UnixNano())/1e9, id)
	}
	saturated := 0.0
	if ps.QueueSaturated {
		saturated = 1
	}
	ch <- prometheus.MustNewConstMetric(providerQueueSaturatedDesc, prometheus.GaugeValue, saturated, id)
	if open, closeAt := cb.queueThresholds(pCfg); open > 0 {
		ch <- prometheus.MustNewConstMetric(providerQueueThresholdDesc, prometheus.GaugeValue, float64(open), id, "open")
		ch <- prometheus.MustNewConstMetric(providerQueueThresholdDesc, prometheus.GaugeValue, float64(closeAt), id, "close")
	}
}
