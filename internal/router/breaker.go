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
	// OutcomeNeutral records an upstream status owned by the catalog (429/401/402); releases the
	// in-flight slot and half-open canary WITHOUT feeding the breaker.
	OutcomeNeutral
	// OutcomeModelError records a model-level upstream failure (5xx/529/stream error); feeds only
	// the model scope so one bad model cannot trip other models on the same provider.
	OutcomeModelError
	// OutcomeTransportError records a transport-level failure (dial/EOF/timeout); feeds both the
	// model scope and (for physical local/gpu_pool providers) the shared provider/pool scope.
	OutcomeTransportError
)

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
	saturated         bool
	lastReleasedAt    time.Time
	lastSlotPollSeen  time.Time
}

// CircuitBreaker tracks token-normalized TTFT, error streaks, slot saturation
// with hysteresis, shared GPU pools, and TTL-bounded admin drains.
type CircuitBreaker struct {
	mu        sync.Mutex
	cfg       config.CircuitBreakersConfig
	catalog   *catalog.Catalog
	now       func() time.Time
	canaryTTL time.Duration // optional override for tests; defaults to max(2*cooldown, 2m)
	scopes    map[string]*scopeEntry
	drains    map[string]DrainEntry
}

func NewCircuitBreaker(cfg config.CircuitBreakersConfig, cat *catalog.Catalog) *CircuitBreaker {
	applyBreakerDefaults(&cfg.Default)
	return &CircuitBreaker{
		cfg:     cfg,
		catalog: cat,
		now:     time.Now,
		scopes:  make(map[string]*scopeEntry),
		drains:  make(map[string]DrainEntry),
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

// effectiveTTFTThreshold returns a token-normalized TTFT budget so legitimate
// long-context prefills scale smoothly instead of falsely tripping a flat cutoff.
func effectiveTTFTThreshold(pol config.CircuitBreakerPolicy, estInputTokens int) time.Duration {
	base := pol.TTFTThreshold.Duration
	if base <= 0 {
		return 0
	}
	per1k := pol.TTFTPer1kTokens.Duration
	if per1k <= 0 {
		per1k = 500 * time.Millisecond
	}
	if estInputTokens > 0 {
		return base + time.Duration(estInputTokens/1000)*per1k
	}
	return base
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

// evaluateSlotsLocked computes local slot utilization without double-counting marv's
// own in-flight requests or trusting stale polls:
//   - Primary truth: marv's own inFlight on the shared scope (pool: or provider:).
//   - Polled /slots Busy is used only as a floor (max(inFlight, slots.Busy)) when the
//     poll is both fresh AND strictly newer than the scope's last Release timestamp.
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
	sharedKey := cb.sharedScopeKey(providerID, pCfg)
	if sharedKey == "" {
		sharedKey = "provider:" + providerID
	}
	shared := cb.getOrCreateLocked(sharedKey)

	effectiveBusy := shared.inFlight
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
	pollFresh := !slots.UpdatedAt.IsZero() && now.Sub(slots.UpdatedAt) <= freshWindow
	pollAfterLastRelease := shared.lastReleasedAt.IsZero() || slots.UpdatedAt.After(shared.lastReleasedAt)
	if pollFresh && pollAfterLastRelease && slots.Busy > effectiveBusy {
		effectiveBusy = slots.Busy
	}

	util := float64(effectiveBusy) / float64(slots.Total)
	if util > 1.0 {
		util = 1.0
	}

	newPollObserved := !slots.UpdatedAt.IsZero() && slots.UpdatedAt.After(shared.lastSlotPollSeen)
	if onStateChange || newPollObserved {
		if newPollObserved {
			shared.lastSlotPollSeen = slots.UpdatedAt
		}
		if !shared.saturated && util >= pol.SlotUtilizationOpen {
			shared.saturated = true
		} else if shared.saturated && util <= pol.SlotUtilizationClose {
			shared.saturated = false
		}
	} else {
		// Read-only Allow path: also respect if poll aged out below close threshold without flipping on repeated polls.
		if shared.saturated && util <= pol.SlotUtilizationClose {
			shared.saturated = false
		}
	}

	if shared.saturated {
		return true, fmt.Sprintf("slot_saturated(%.0f%% >= %.0f%%)", util*100, pol.SlotUtilizationOpen*100)
	}
	return false, ""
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
	ok, reason, _ := cb.AcquireWithRetryAfter(canonicalID, providerID, pCfg)
	return ok, reason
}

// AcquireWithRetryAfter behaves like Acquire and also returns the remaining cooldown
// duration when rejected by an open breaker.
func (cb *CircuitBreaker) AcquireWithRetryAfter(canonicalID, providerID string, pCfg *config.ProviderConfig) (bool, string, time.Duration) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	now := cb.now()
	pol := cb.policyFor(pCfg)

	// Phase 1: Validate every scope, drain, and slot saturation before mutating anything.
	if ok, reason, retryAfter := cb.checkAllowedLocked(canonicalID, providerID, pCfg, now); !ok {
		return false, reason, retryAfter
	}

	// Phase 2: All checks passed — commit Half-Open transitions and inFlight atomically.
	keys := cb.scopeKeys(canonicalID, providerID, pCfg)
	for _, key := range keys {
		e := cb.getOrCreateLocked(key)
		if e.state == BreakerOpen {
			e.state = BreakerHalfOpen
			e.halfOpenCanary = true
			e.halfOpenCanaryAt = now
		} else if e.state == BreakerHalfOpen {
			e.halfOpenCanary = true
			e.halfOpenCanaryAt = now
		}
		e.inFlight++
	}
	// Re-evaluate slot saturation hysteresis latch with the updated inFlight count.
	cb.evaluateSlotsLocked(providerID, pCfg, pol, now, true)
	return true, "", 0
}

// Release records request outcome, streaming TTFT, and updates circuit breaker state.
func (cb *CircuitBreaker) Release(canonicalID, providerID string, pCfg *config.ProviderConfig, ttft time.Duration, estInputTokens int, outcome ReleaseOutcome, failReason string) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	pol := cb.policyFor(pCfg)
	now := cb.now()
	modelKey := "model:" + canonicalID
	sharedKey := cb.sharedScopeKey(providerID, pCfg)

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
		e.lastReleasedAt = now

		// Always release any Half-Open canary slot held by this attempt.
		wasHalfOpen := e.state == BreakerHalfOpen
		if wasHalfOpen {
			e.halfOpenCanary = false
			e.halfOpenCanaryAt = time.Time{}
		}

		switch outcome {
		case OutcomeAborted, OutcomeNeutral:
			// Client disconnect or catalog-owned 429/401/402: do NOT reset consecutive errors,
			// do NOT close Half-Open, and do NOT increment error streak.
			continue

		case OutcomeModelError:
			// Model-level 5xx/529/stream error feeds only the model scope, not shared provider/pool.
			if isShared {
				continue
			}
			e.consecutiveErrors++
			if wasHalfOpen || e.consecutiveErrors >= pol.ConsecutiveErrors {
				e.state = BreakerOpen
				e.reason = failReason
				e.openUntil = now.Add(pol.Cooldown.Duration)
			}
			continue

		case OutcomeTransportError:
			// Transport failure feeds both model scope and physical shared scope.
			e.consecutiveErrors++
			if wasHalfOpen || e.consecutiveErrors >= pol.ConsecutiveErrors {
				e.state = BreakerOpen
				e.reason = failReason
				e.openUntil = now.Add(pol.Cooldown.Duration)
			}
			continue

		case OutcomeSuccess:
			e.consecutiveErrors = 0
			if wasHalfOpen {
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

	// Update slot saturation hysteresis latch now that inFlight decreased.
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
