package router

import (
	"fmt"
	"sync"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
)

type BreakerState string

const (
	BreakerClosed   BreakerState = "closed"
	BreakerOpen     BreakerState = "open"
	BreakerHalfOpen BreakerState = "half_open"
)

// ReleaseOutcome classifies how an acquired attempt ended so the circuit breaker
// handles successes, client disconnects, catalog-owned 429/401/402 responses,
// model-scoped 5xx failures, and provider-scoped transport failures distinctly.
type ReleaseOutcome int

const (
	// OutcomeSuccess records a healthy upstream response; resets error streaks and closes half-open.
	OutcomeSuccess ReleaseOutcome = iota
	// OutcomeAborted records a downstream client disconnect/cancellation; releases the in-flight slot
	// and half-open canary WITHOUT resetting error streaks or closing/tripping the breaker.
	OutcomeAborted
	// OutcomeNeutral records an upstream status owned by the catalog (429/401/402) or non-transport
	// classifier parse failure; releases the in-flight slot and half-open canary WITHOUT feeding the breaker.
	OutcomeNeutral
	// OutcomeModelError records a model-level upstream failure (5xx/529/stream error); feeds only
	// the model scope so one bad model cannot trip other models on the same provider.
	OutcomeModelError
	// OutcomeTransportError records a transport-level failure (dial/EOF/timeout); feeds both the
	// model scope and (for physical local/gpu_pool providers) the shared provider/pool scope.
	OutcomeTransportError
)

// AcquireToken records whether a specific acquired attempt claimed the half-open
// canary on the model scope and/or shared physical scope. Passing this token back
// to ReleaseWithToken prevents a pre-trip in-flight request finishing during half-open
// from falsely deciding the canary verdict.
type AcquireToken struct {
	modelCanary  bool
	sharedCanary bool
	// Canary generations claimed on each scope. A scope's generation advances every time a
	// canary is claimed, so a canary that outlived the canary deadline and was superseded
	// no longer matches and cannot decide the verdict or clear its successor's claim.
	modelGen  uint64
	sharedGen uint64
	// anyGen marks the token-less Release helper, which matches whatever canary is current.
	anyGen bool
}

// DrainEntry records a manual or agent-initiated temporary drain on a provider or model.
type DrainEntry struct {
	Target    string    `json:"target"` // "<provider>" or "<provider>/<model>"
	Reason    string    `json:"reason,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at,omitempty"` // zero means indefinite until undrained
}

// BreakerStatus is a read-only snapshot of a breaker scope for admin inspection & metrics.
type BreakerStatus struct {
	Scope             string       `json:"scope"`
	State             BreakerState `json:"state"`
	Reason            string       `json:"reason,omitempty"`
	InFlight          int          `json:"in_flight"`
	ConsecutiveErrors int          `json:"consecutive_errors"`
	SlowTTFTStreak    int          `json:"slow_ttft_streak"`
	OpenUntil         time.Time    `json:"open_until,omitempty"`
}

type scopeEntry struct {
	state             BreakerState
	reason            string
	inFlight          int
	consecutiveErrors int
	slowTTFTStreak    int
	openUntil         time.Time
	halfOpenCanary    bool
	halfOpenCanaryAt  time.Time
	canaryGen         uint64
}

// providerSlotState tracks per-provider in-flight concurrency and slot hysteresis
// independently of gpu_pool membership so pool-wide in-flight counts are never
// divided by a single provider's slot count.
type providerSlotState struct {
	inFlight          int
	saturated         bool
	lastReleasedAt    time.Time
	lastSlotPollSeen  time.Time
	queueSaturated    bool
	lastQueuePollSeen time.Time
}

// CircuitBreaker tracks token-normalized TTFT, error streaks, per-provider slot
// saturation with hysteresis, shared GPU pools, and TTL-bounded admin drains.
type CircuitBreaker struct {
	mu            sync.Mutex
	cfg           config.CircuitBreakersConfig
	catalog       *catalog.Catalog
	now           func() time.Time
	canaryTTL     time.Duration // optional override for tests; defaults to max(2*cooldown, 2m)
	scopes        map[string]*scopeEntry
	providerSlots map[string]*providerSlotState
	drains        map[string]DrainEntry
}

func NewCircuitBreaker(cfg config.CircuitBreakersConfig, cat *catalog.Catalog) *CircuitBreaker {
	applyBreakerDefaults(&cfg.Default)
	return &CircuitBreaker{
		cfg:           cfg,
		catalog:       cat,
		now:           time.Now,
		scopes:        make(map[string]*scopeEntry),
		providerSlots: make(map[string]*providerSlotState),
		drains:        make(map[string]DrainEntry),
	}
}

func applyBreakerDefaults(p *config.CircuitBreakerPolicy) {
	if p.TTFTThreshold.Duration == 0 {
		p.TTFTThreshold.Duration = 5 * time.Second
	}
	if p.TTFTPer1kTokens.Duration == 0 {
		p.TTFTPer1kTokens.Duration = 500 * time.Millisecond
	}
	if p.SlotUtilizationOpen == 0 {
		p.SlotUtilizationOpen = 0.90
	}
	if p.SlotUtilizationClose == 0 {
		p.SlotUtilizationClose = 0.70
	}
	if p.ConsecutiveErrors == 0 {
		p.ConsecutiveErrors = 3
	}
	if p.Cooldown.Duration == 0 {
		p.Cooldown.Duration = 30 * time.Second
	}
}

func (cb *CircuitBreaker) policyFor(pCfg *config.ProviderConfig) config.CircuitBreakerPolicy {
	pol := cb.cfg.Default
	if pCfg != nil && pCfg.GPUPool != "" {
		if poolPol, ok := cb.cfg.Pools[pCfg.GPUPool]; ok {
			if poolPol.TTFTThreshold.Duration > 0 {
				pol.TTFTThreshold = poolPol.TTFTThreshold
			}
			if poolPol.TTFTPer1kTokens.Duration > 0 {
				pol.TTFTPer1kTokens = poolPol.TTFTPer1kTokens
			}
			if poolPol.SlotUtilizationOpen > 0 {
				pol.SlotUtilizationOpen = poolPol.SlotUtilizationOpen
			}
			if poolPol.SlotUtilizationClose > 0 {
				pol.SlotUtilizationClose = poolPol.SlotUtilizationClose
			}
			if poolPol.ConsecutiveErrors > 0 {
				pol.ConsecutiveErrors = poolPol.ConsecutiveErrors
			}
			if poolPol.Cooldown.Duration > 0 {
				pol.Cooldown = poolPol.Cooldown
			}
		}
	}
	return pol
}

func (cb *CircuitBreaker) canaryDeadline(pol config.CircuitBreakerPolicy) time.Duration {
	if cb.canaryTTL > 0 {
		return cb.canaryTTL
	}
	d := 2 * pol.Cooldown.Duration
	if d < 2*time.Minute {
		d = 2 * time.Minute
	}
	return d
}

// EffectiveTTFTBudget returns a token-normalized TTFT budget so legitimate
// long-context prefills scale smoothly instead of falsely tripping a flat cutoff.
func EffectiveTTFTBudget(base, per1k time.Duration, estInputTokens int) time.Duration {
	if base <= 0 {
		return 0
	}
	if per1k <= 0 {
		per1k = 500 * time.Millisecond
	}
	if estInputTokens > 0 {
		return base + time.Duration(estInputTokens/1000)*per1k
	}
	return base
}

func effectiveTTFTThreshold(pol config.CircuitBreakerPolicy, estInputTokens int) time.Duration {
	return EffectiveTTFTBudget(pol.TTFTThreshold.Duration, pol.TTFTPer1kTokens.Duration, estInputTokens)
}

// sharedScopeKey returns a shared physical fate scope ONLY for providers that share
// real hardware (an explicit gpu_pool or a local provider). Multi-tenant cloud
// aggregators (local: false without gpu_pool) do NOT share a provider breaker scope.
func (cb *CircuitBreaker) sharedScopeKey(providerID string, pCfg *config.ProviderConfig) string {
	if pCfg != nil && pCfg.GPUPool != "" {
		return "pool:" + pCfg.GPUPool
	}
	if pCfg != nil && pCfg.Local && providerID != "" {
		return "provider:" + providerID
	}
	return ""
}

func (cb *CircuitBreaker) scopeKeys(canonicalID, providerID string, pCfg *config.ProviderConfig) []string {
	keys := []string{"model:" + canonicalID}
	if shared := cb.sharedScopeKey(providerID, pCfg); shared != "" {
		keys = append(keys, shared)
	}
	return keys
}

func (cb *CircuitBreaker) getOrCreateLocked(scope string) *scopeEntry {
	e, ok := cb.scopes[scope]
	if !ok {
		e = &scopeEntry{state: BreakerClosed}
		cb.scopes[scope] = e
	}
	return e
}

func (cb *CircuitBreaker) getOrCreateProviderSlotLocked(providerID string) *providerSlotState {
	ps, ok := cb.providerSlots[providerID]
	if !ok {
		ps = &providerSlotState{}
		cb.providerSlots[providerID] = ps
	}
	return ps
}

// Drain marks a provider (`vllm[yoshi]`) or canonical model (`vllm[yoshi]/qwen3.8-27b`) drained.
func (cb *CircuitBreaker) Drain(target string, ttl time.Duration, reason string) DrainEntry {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	now := cb.now()
	ent := DrainEntry{
		Target:    target,
		Reason:    reason,
		CreatedAt: now,
	}
	if ttl > 0 {
		ent.ExpiresAt = now.Add(ttl)
	}
	cb.drains[target] = ent
	return ent
}

// Undrain removes a drain entry.
func (cb *CircuitBreaker) Undrain(target string) bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	_, ok := cb.drains[target]
	delete(cb.drains, target)
	return ok
}

// ListDrains returns all currently active (non-expired) drains.
func (cb *CircuitBreaker) ListDrains() []DrainEntry {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	now := cb.now()
	out := make([]DrainEntry, 0, len(cb.drains))
	for k, d := range cb.drains {
		if !d.ExpiresAt.IsZero() && now.After(d.ExpiresAt) {
			delete(cb.drains, k)
			continue
		}
		out = append(out, d)
	}
	return out
}

// IsDrained reports whether the given canonical model or its provider is currently drained.
func (cb *CircuitBreaker) IsDrained(canonicalID, providerID string) (bool, string) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.isDrainedLocked(canonicalID, providerID)
}

func (cb *CircuitBreaker) isDrainedLocked(canonicalID, providerID string) (bool, string) {
	now := cb.now()
	for _, key := range []string{canonicalID, providerID} {
		if key == "" {
			continue
		}
		if d, ok := cb.drains[key]; ok {
			if !d.ExpiresAt.IsZero() && now.After(d.ExpiresAt) {
				delete(cb.drains, key)
				continue
			}
			return true, fmt.Sprintf("drained(%s): %s", key, d.Reason)
		}
	}
	return false, ""
}

// expireStaleCanaryLocked clears halfOpenCanary if a prior canary exceeded the safety
// deadline (preventing a lost Release from permanently blackholing a scope).
func (cb *CircuitBreaker) expireStaleCanaryLocked(e *scopeEntry, pol config.CircuitBreakerPolicy, now time.Time) {
	if e.halfOpenCanary && !e.halfOpenCanaryAt.IsZero() && now.Sub(e.halfOpenCanaryAt) > cb.canaryDeadline(pol) {
		e.halfOpenCanary = false
		e.halfOpenCanaryAt = time.Time{}
	}
}

// evaluateSlotsLocked computes per-provider slot utilization without double-counting
// marv's own in-flight requests, without mixing pool-wide counts into one provider's
// slots, and without trusting stale polls:
//   - Primary truth: marv's own per-provider inFlight against that provider's slots.Total.
//   - Polled /slots Busy is used only as a floor (max(inFlight, slots.Busy)) when the
//     poll is both fresh AND strictly newer than the provider's last Release timestamp.
//   - Hysteresis latch (saturated) updates only on Acquire/Release or when a brand-new
//     poll timestamp arrives, keeping repeated Allow calls idempotent.
func (cb *CircuitBreaker) evaluateSlotsLocked(providerID string, pCfg *config.ProviderConfig, pol config.CircuitBreakerPolicy, now time.Time, onStateChange bool) (bool, string) {
	if cb.catalog == nil || providerID == "" {
		return false, ""
	}
	slots, ok := cb.catalog.ProviderSlots(providerID)
	if !ok || slots.Total <= 0 {
		return false, ""
	}
	ps := cb.getOrCreateProviderSlotLocked(providerID)

	effectiveBusy := ps.inFlight
	freshWindow := pollFreshWindow(pCfg)
	pollFresh := !slots.UpdatedAt.IsZero() && now.Sub(slots.UpdatedAt) <= freshWindow
	pollAfterLastRelease := ps.lastReleasedAt.IsZero() || slots.UpdatedAt.After(ps.lastReleasedAt)
	if pollFresh && pollAfterLastRelease && slots.Busy > effectiveBusy {
		effectiveBusy = slots.Busy
	}

	util := float64(effectiveBusy) / float64(slots.Total)
	if util > 1.0 {
		util = 1.0
	}

	newPollObserved := !slots.UpdatedAt.IsZero() && slots.UpdatedAt.After(ps.lastSlotPollSeen)
	if onStateChange || newPollObserved {
		if newPollObserved {
			ps.lastSlotPollSeen = slots.UpdatedAt
		}
		if !ps.saturated && util >= pol.SlotUtilizationOpen {
			ps.saturated = true
		} else if ps.saturated && util <= pol.SlotUtilizationClose {
			ps.saturated = false
		}
	} else {
		if ps.saturated && util <= pol.SlotUtilizationClose {
			ps.saturated = false
		}
	}

	if ps.saturated {
		return true, fmt.Sprintf("slot_saturated(%.0f%% >= %.0f%%)", util*100, pol.SlotUtilizationOpen*100)
	}
	return false, ""
}

func pollFreshWindow(pCfg *config.ProviderConfig) time.Duration {
	freshWindow := 15 * time.Second
	if pCfg != nil && pCfg.DiscoverInterval.Duration > 0 {
		freshWindow = pCfg.DiscoverInterval.Duration / 2
		if freshWindow < 5*time.Second {
			freshWindow = 5 * time.Second
		}
		if freshWindow > 30*time.Second {
			freshWindow = 30 * time.Second
		}
	}
	return freshWindow
}

// queueFreshWindow is how long a /metrics queue reading stays usable. Unlike slots, queue
// depth has no live in-process signal to fall back on, and it is refreshed only once per
// discover_interval, so a reading must outlive a whole poll cycle: two intervals (one missed
// or late poll is tolerated) plus the probe timeout. Only when /metrics has stopped answering
// for that long is the reading discarded and the latch cleared.
func (cb *CircuitBreaker) queueFreshWindow(pCfg *config.ProviderConfig) time.Duration {
	interval := 30 * time.Second
	if pCfg != nil && pCfg.DiscoverInterval.Duration > 0 {
		interval = pCfg.DiscoverInterval.Duration
	}
	return 2*interval + cb.catalog.ProbeTimeout()
}

// queueThresholds resolves the effective queue_depth_open / queue_depth_close for a provider
// (default policy overlaid by its gpu_pool policy). open == 0 disables the queue signal.
func (cb *CircuitBreaker) queueThresholds(pCfg *config.ProviderConfig) (open, closeAt int) {
	var pool *config.CircuitBreakerPolicy
	if pCfg != nil && pCfg.GPUPool != "" {
		if pp, ok := cb.cfg.Pools[pCfg.GPUPool]; ok {
			pool = &pp
		}
	}
	return config.EffectiveQueueDepth(cb.cfg.Default, pool)
}

// evaluateQueueLocked checks live polled queue depth (e.g. vLLM `vllm:num_requests_waiting`)
// with open/close hysteresis. The latch moves only when a new poll arrives, so repeated reads
// of the same poll are idempotent. A reading older than queueFreshWindow clears the latch so
// a stopped /metrics endpoint cannot wedge a provider.
func (cb *CircuitBreaker) evaluateQueueLocked(providerID string, pCfg *config.ProviderConfig, now time.Time) (bool, string) {
	if cb.catalog == nil || providerID == "" {
		return false, ""
	}
	open, closeAt := cb.queueThresholds(pCfg)
	if open <= 0 {
		return false, ""
	}
	q, ok := cb.catalog.ProviderQueue(providerID)
	if !ok {
		return false, ""
	}
	ps := cb.getOrCreateProviderSlotLocked(providerID)

	if q.UpdatedAt.IsZero() || now.Sub(q.UpdatedAt) > cb.queueFreshWindow(pCfg) {
		ps.queueSaturated = false
		return false, ""
	}

	if q.UpdatedAt.After(ps.lastQueuePollSeen) {
		ps.lastQueuePollSeen = q.UpdatedAt
		if !ps.queueSaturated && q.Waiting >= open {
			ps.queueSaturated = true
		} else if ps.queueSaturated && q.Waiting <= closeAt {
			ps.queueSaturated = false
		}
	}

	if ps.queueSaturated {
		return true, fmt.Sprintf("queue_saturated(waiting=%d, open=%d, close=%d)", q.Waiting, open, closeAt)
	}
	return false, ""
}

// QueueSaturated reports whether a provider's polled request queue is latched saturated.
// Unlike slot saturation this does not gate Allow/Acquire: a batching server such as vLLM
// still accepts work when queued, so the router only demotes saturated candidates behind
// every other candidate and still uses them when nothing else is eligible.
func (cb *CircuitBreaker) QueueSaturated(providerID string, pCfg *config.ProviderConfig) (bool, string) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.evaluateQueueLocked(providerID, pCfg, cb.now())
}

// Allow checks whether a target may receive traffic right now without mutating Half-Open canary slots.
func (cb *CircuitBreaker) Allow(canonicalID, providerID string, pCfg *config.ProviderConfig) (bool, string) {
	ok, reason, _ := cb.AllowWithRetryAfter(canonicalID, providerID, pCfg)
	return ok, reason
}

// AllowWithRetryAfter checks whether a target may receive traffic and returns the
// remaining breaker cooldown (if blocked by an open circuit breaker).
func (cb *CircuitBreaker) AllowWithRetryAfter(canonicalID, providerID string, pCfg *config.ProviderConfig) (bool, string, time.Duration) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.checkAllowedLocked(canonicalID, providerID, pCfg, cb.now())
}

func (cb *CircuitBreaker) checkAllowedLocked(canonicalID, providerID string, pCfg *config.ProviderConfig, now time.Time) (bool, string, time.Duration) {
	if drained, reason := cb.isDrainedLocked(canonicalID, providerID); drained {
		return false, reason, 0
	}

	pol := cb.policyFor(pCfg)

	if sat, reason := cb.evaluateSlotsLocked(providerID, pCfg, pol, now, false); sat {
		return false, reason, 0
	}
	// Queue saturation is deliberately NOT checked here: it is a routing preference applied
	// by Router.demoteQueueSaturated, never a reason to refuse a request outright.

	for _, key := range cb.scopeKeys(canonicalID, providerID, pCfg) {
		e := cb.getOrCreateLocked(key)
		cb.expireStaleCanaryLocked(e, pol, now)
		switch e.state {
		case BreakerOpen:
			if now.Before(e.openUntil) {
				return false, fmt.Sprintf("breaker_open(%s): %s", key, e.reason), e.openUntil.Sub(now)
			}
			if e.halfOpenCanary {
				return false, fmt.Sprintf("breaker_half_open_busy(%s)", key), 0
			}
		case BreakerHalfOpen:
			if e.halfOpenCanary {
				return false, fmt.Sprintf("breaker_half_open_busy(%s)", key), 0
			}
		}
	}
	return true, "", 0
}

// Acquire atomically claims an in-flight slot (and Half-Open canary slot if transitioning
// from Open) using strict two-phase commit: if ANY scope rejects, ZERO scopes are mutated.
func (cb *CircuitBreaker) Acquire(canonicalID, providerID string, pCfg *config.ProviderConfig) (bool, string) {
	_, ok, reason, _ := cb.AcquireTokenWithRetryAfter(canonicalID, providerID, pCfg)
	return ok, reason
}

// AcquireWithRetryAfter behaves like Acquire and also returns the remaining cooldown
// duration when rejected by an open breaker.
func (cb *CircuitBreaker) AcquireWithRetryAfter(canonicalID, providerID string, pCfg *config.ProviderConfig) (bool, string, time.Duration) {
	_, ok, reason, retryAfter := cb.AcquireTokenWithRetryAfter(canonicalID, providerID, pCfg)
	return ok, reason, retryAfter
}

// AcquireTokenWithRetryAfter atomically claims an in-flight slot and returns an AcquireToken
// identifying whether this specific attempt holds any Half-Open canary.
func (cb *CircuitBreaker) AcquireTokenWithRetryAfter(canonicalID, providerID string, pCfg *config.ProviderConfig) (AcquireToken, bool, string, time.Duration) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	now := cb.now()
	pol := cb.policyFor(pCfg)

	// Phase 1: Validate every scope, drain, and slot saturation before mutating anything.
	if ok, reason, retryAfter := cb.checkAllowedLocked(canonicalID, providerID, pCfg, now); !ok {
		return AcquireToken{}, false, reason, retryAfter
	}

	// Phase 2: All checks passed — commit Half-Open transitions and inFlight atomically.
	var tok AcquireToken
	modelKey := "model:" + canonicalID
	sharedKey := cb.sharedScopeKey(providerID, pCfg)

	keys := []string{modelKey}
	if sharedKey != "" {
		keys = append(keys, sharedKey)
	}
	for _, key := range keys {
		e := cb.getOrCreateLocked(key)
		claimedCanary := false
		if e.state == BreakerOpen {
			e.state = BreakerHalfOpen
			e.halfOpenCanary = true
			e.halfOpenCanaryAt = now
			claimedCanary = true
		} else if e.state == BreakerHalfOpen {
			e.halfOpenCanary = true
			e.halfOpenCanaryAt = now
			claimedCanary = true
		}
		if claimedCanary {
			e.canaryGen++
			if key == sharedKey {
				tok.sharedCanary = true
				tok.sharedGen = e.canaryGen
			} else {
				tok.modelCanary = true
				tok.modelGen = e.canaryGen
			}
		}
		e.inFlight++
	}
	if providerID != "" {
		cb.getOrCreateProviderSlotLocked(providerID).inFlight++
	}
	// Re-evaluate per-provider slot saturation hysteresis latch with updated inFlight.
	cb.evaluateSlotsLocked(providerID, pCfg, pol, now, true)
	return tok, true, "", 0
}

// Release records request outcome without a canary token (compatibility helper for tests
// that record outcomes directly without an AcquireToken).
func (cb *CircuitBreaker) Release(canonicalID, providerID string, pCfg *config.ProviderConfig, ttft time.Duration, estInputTokens int, outcome ReleaseOutcome, failReason string) {
	cb.ReleaseWithToken(AcquireToken{modelCanary: true, sharedCanary: true, anyGen: true}, canonicalID, providerID, pCfg, ttft, estInputTokens, outcome, failReason)
}

// ReleaseWithToken records request outcome, streaming TTFT, and updates circuit breaker state,
// ensuring only the attempt that actually claimed a Half-Open canary can decide its verdict.
func (cb *CircuitBreaker) ReleaseWithToken(tok AcquireToken, canonicalID, providerID string, pCfg *config.ProviderConfig, ttft time.Duration, estInputTokens int, outcome ReleaseOutcome, failReason string) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	pol := cb.policyFor(pCfg)
	now := cb.now()
	modelKey := "model:" + canonicalID
	sharedKey := cb.sharedScopeKey(providerID, pCfg)

	if providerID != "" {
		ps := cb.getOrCreateProviderSlotLocked(providerID)
		if ps.inFlight > 0 {
			ps.inFlight--
		}
		ps.lastReleasedAt = now
	}

	keys := []string{modelKey}
	if sharedKey != "" {
		keys = append(keys, sharedKey)
	}

	for _, key := range keys {
		e := cb.getOrCreateLocked(key)
		isShared := key == sharedKey
		if e.inFlight > 0 {
			e.inFlight--
		}

		isCanary := (!isShared && tok.modelCanary) || (isShared && tok.sharedCanary)
		if isCanary && !tok.anyGen {
			gen := tok.modelGen
			if isShared {
				gen = tok.sharedGen
			}
			// A canary superseded after the canary deadline is just an ordinary request now.
			isCanary = gen == e.canaryGen
		}

		// If the scope is Half-Open and this attempt did NOT claim the canary (e.g. a
		// pre-trip request finishing during recovery), do NOT clear halfOpenCanary and
		// do NOT let its outcome close or re-open the half-open scope!
		if e.state == BreakerHalfOpen && !isCanary {
			continue
		}

		wasHalfOpenCanary := e.state == BreakerHalfOpen && isCanary
		if wasHalfOpenCanary {
			e.halfOpenCanary = false
			e.halfOpenCanaryAt = time.Time{}
		}

		switch outcome {
		case OutcomeAborted, OutcomeNeutral:
			// Client disconnect, catalog-owned 429/401/402, or classifier parse error:
			// do NOT reset consecutive errors, close Half-Open, or increment error streak.
			continue

		case OutcomeModelError:
			// Model-level 5xx/529/stream error feeds only the model scope, not shared provider/pool.
			if isShared {
				continue
			}
			e.consecutiveErrors++
			if wasHalfOpenCanary || e.consecutiveErrors >= pol.ConsecutiveErrors {
				e.state = BreakerOpen
				e.reason = failReason
				e.openUntil = now.Add(pol.Cooldown.Duration)
			}
			continue

		case OutcomeTransportError:
			// Transport failure feeds both model scope and physical shared scope.
			e.consecutiveErrors++
			if wasHalfOpenCanary || e.consecutiveErrors >= pol.ConsecutiveErrors {
				e.state = BreakerOpen
				e.reason = failReason
				e.openUntil = now.Add(pol.Cooldown.Duration)
			}
			continue

		case OutcomeSuccess:
			e.consecutiveErrors = 0
			if wasHalfOpenCanary {
				e.state = BreakerClosed
				e.reason = ""
				e.slowTTFTStreak = 0
			}
			// Token-normalized TTFT check (only meaningful for streaming responses where ttft > 0).
			threshold := effectiveTTFTThreshold(pol, estInputTokens)
			if ttft > 0 && threshold > 0 {
				if ttft > threshold {
					e.slowTTFTStreak++
					if e.slowTTFTStreak >= pol.ConsecutiveErrors {
						e.state = BreakerOpen
						e.reason = fmt.Sprintf("ttft %s exceeded budget %s (%dx)", ttft.Round(time.Millisecond), threshold.Round(time.Millisecond), e.slowTTFTStreak)
						e.openUntil = now.Add(pol.Cooldown.Duration)
						e.slowTTFTStreak = 0
					}
				} else {
					e.slowTTFTStreak = 0
				}
			}
		}
	}

	// Update per-provider slot saturation hysteresis latch now that inFlight decreased.
	cb.evaluateSlotsLocked(providerID, pCfg, pol, now, true)
}

// Snapshot returns current status of all tracked breaker scopes.
func (cb *CircuitBreaker) Snapshot() []BreakerStatus {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	out := make([]BreakerStatus, 0, len(cb.scopes))
	for k, e := range cb.scopes {
		out = append(out, BreakerStatus{
			Scope:             k,
			State:             e.state,
			Reason:            e.reason,
			InFlight:          e.inFlight,
			ConsecutiveErrors: e.consecutiveErrors,
			SlowTTFTStreak:    e.slowTTFTStreak,
			OpenUntil:         e.openUntil,
		})
	}
	return out
}
