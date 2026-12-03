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
	saturated         bool
}

// CircuitBreaker tracks TTFT, error streaks, slot saturation with hysteresis,
// shared GPU pools, and TTL-bounded admin drains.
type CircuitBreaker struct {
	mu      sync.Mutex
	cfg     config.CircuitBreakersConfig
	catalog *catalog.Catalog
	now     func() time.Time
	scopes  map[string]*scopeEntry
	drains  map[string]DrainEntry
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

func (cb *CircuitBreaker) scopeKeys(canonicalID, providerID string, pCfg *config.ProviderConfig) []string {
	keys := []string{"model:" + canonicalID}
	if pCfg != nil && pCfg.GPUPool != "" {
		keys = append(keys, "pool:"+pCfg.GPUPool)
	} else if providerID != "" {
		keys = append(keys, "provider:"+providerID)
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

func (cb *CircuitBreaker) isDrainedLocked(canonicalID, providerID string) (bool, string) {
	now := cb.now()
	for _, key := range []string{canonicalID, providerID} {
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

// Allow checks whether a target may receive traffic right now (without mutating Half-Open canary slot).
func (cb *CircuitBreaker) Allow(canonicalID, providerID string, pCfg *config.ProviderConfig) (bool, string) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if drained, reason := cb.isDrainedLocked(canonicalID, providerID); drained {
		return false, reason
	}

	pol := cb.policyFor(pCfg)
	now := cb.now()

	// Check live local slot utilization with hysteresis ("sticky until saturated").
	if cb.catalog != nil && providerID != "" {
		if slots, ok := cb.catalog.ProviderSlots(providerID); ok && slots.Total > 0 {
			provScope := cb.getOrCreateLocked("provider:" + providerID)
			util := float64(slots.Busy+provScope.inFlight) / float64(slots.Total)
			if util > 1.0 {
				util = 1.0
			}
			if !provScope.saturated && util >= pol.SlotUtilizationOpen {
				provScope.saturated = true
			} else if provScope.saturated && util <= pol.SlotUtilizationClose {
				provScope.saturated = false
			}
			if provScope.saturated {
				return false, fmt.Sprintf("slot_saturated(%.0f%% >= %.0f%%)", util*100, pol.SlotUtilizationOpen*100)
			}
		}
	}

	for _, key := range cb.scopeKeys(canonicalID, providerID, pCfg) {
		e := cb.getOrCreateLocked(key)
		switch e.state {
		case BreakerOpen:
			if now.Before(e.openUntil) {
				return false, fmt.Sprintf("breaker_open(%s): %s", key, e.reason)
			}
			// Cooldown elapsed -> allow a single Half-Open canary probe.
			if e.halfOpenCanary {
				return false, fmt.Sprintf("breaker_half_open_busy(%s)", key)
			}
		case BreakerHalfOpen:
			if e.halfOpenCanary {
				return false, fmt.Sprintf("breaker_half_open_busy(%s)", key)
			}
		}
	}
	return true, ""
}

// Acquire claims an in-flight slot (and Half-Open canary slot if transitioning from Open).
// Returns false if another goroutine already claimed the canary or saturated the scope.
func (cb *CircuitBreaker) Acquire(canonicalID, providerID string, pCfg *config.ProviderConfig) (bool, string) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if drained, reason := cb.isDrainedLocked(canonicalID, providerID); drained {
		return false, reason
	}

	now := cb.now()
	keys := cb.scopeKeys(canonicalID, providerID, pCfg)
	for _, key := range keys {
		e := cb.getOrCreateLocked(key)
		if e.state == BreakerOpen {
			if now.Before(e.openUntil) {
				return false, fmt.Sprintf("breaker_open(%s): %s", key, e.reason)
			}
			if e.halfOpenCanary {
				return false, fmt.Sprintf("breaker_half_open_busy(%s)", key)
			}
			e.state = BreakerHalfOpen
			e.halfOpenCanary = true
		} else if e.state == BreakerHalfOpen {
			if e.halfOpenCanary {
				return false, fmt.Sprintf("breaker_half_open_busy(%s)", key)
			}
			e.halfOpenCanary = true
		}
	}
	for _, key := range keys {
		cb.getOrCreateLocked(key).inFlight++
	}
	return true, ""
}

// Release records request outcome, TTFT, and updates circuit breaker state.
// Long-context prefills (>16k estimated tokens) are exempt from raw TTFT trips
// so legitimate large prefills don't falsely trip healthy local servers.
func (cb *CircuitBreaker) Release(canonicalID, providerID string, pCfg *config.ProviderConfig, ttft time.Duration, estInputTokens int, failed bool, failReason string) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	pol := cb.policyFor(pCfg)
	now := cb.now()

	for _, key := range cb.scopeKeys(canonicalID, providerID, pCfg) {
		e := cb.getOrCreateLocked(key)
		if e.inFlight > 0 {
			e.inFlight--
		}
		if e.state == BreakerHalfOpen {
			e.halfOpenCanary = false
		}

		if failed {
			e.consecutiveErrors++
			if e.state == BreakerHalfOpen || e.consecutiveErrors >= pol.ConsecutiveErrors {
				e.state = BreakerOpen
				e.reason = failReason
				e.openUntil = now.Add(pol.Cooldown.Duration)
			}
			continue
		}

		// Successful response! Reset consecutive errors and close Half-Open breaker.
		e.consecutiveErrors = 0
		if e.state == BreakerHalfOpen {
			e.state = BreakerClosed
			e.reason = ""
			e.slowTTFTStreak = 0
		}

		// Track slow TTFT on normal-sized prompts (skip >16k prefill variance).
		if ttft > 0 && estInputTokens <= 16384 && pol.TTFTThreshold.Duration > 0 {
			if ttft > pol.TTFTThreshold.Duration {
				e.slowTTFTStreak++
				if e.slowTTFTStreak >= pol.ConsecutiveErrors {
					e.state = BreakerOpen
					e.reason = fmt.Sprintf("ttft %s exceeded threshold %s (%dx)", ttft.Round(time.Millisecond), pol.TTFTThreshold.Duration, e.slowTTFTStreak)
					e.openUntil = now.Add(pol.Cooldown.Duration)
					e.slowTTFTStreak = 0
				}
			} else {
				e.slowTTFTStreak = 0
			}
		}
	}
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
