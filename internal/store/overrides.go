package store

import (
	"sync"
	"time"

	"github.com/mwpastore/marv/internal/config"
)

// RouteOverride describes a live in-memory override for a simple virtual model route
// or a complex virtual model's class/catch_all/classifier route.
type RouteOverride struct {
	VirtualModel  string                  `json:"virtual_model"`
	ClassName     string                  `json:"class_name,omitempty"` // "" for simple model; class name, "catch_all", or "classifier" for complex
	Target        string                  `json:"target,omitempty"`
	HasFallbacks  bool                    `json:"has_fallbacks,omitempty"`
	Fallbacks     []config.FallbackTarget `json:"fallbacks,omitempty"`
	LocalFallback *string                 `json:"local_fallback,omitempty"`
	UpdatedAt     time.Time               `json:"updated_at"`
	ExpiresAt     time.Time               `json:"expires_at,omitempty"`
}

// OverrideStore holds the live set of route overrides, keyed by
// "<virtual model>#<class name>".
//
// The control plane treats the set as one copy-on-write value: it loads it,
// builds and validates a replacement, swaps the router onto it, and only then
// replaces the stored set, all under its own lock (which also guards the
// version counter and rollback history). The store therefore offers whole-set
// Load and Replace rather than per-key writes, and does not interpret expiry.
type OverrideStore interface {
	// Load returns the current set, never nil. Callers must not mutate it.
	Load() map[string]RouteOverride
	// Replace stores next as the current set and takes ownership of it:
	// callers must not mutate next afterwards. A nil next stores an empty set.
	Replace(next map[string]RouteOverride)
}

// MemoryOverrides is a thread-safe in-memory OverrideStore.
type MemoryOverrides struct {
	mu  sync.RWMutex
	set map[string]RouteOverride
}

func NewMemoryOverrides() *MemoryOverrides {
	return &MemoryOverrides{set: make(map[string]RouteOverride)}
}

func (s *MemoryOverrides) Load() map[string]RouteOverride {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.set
}

func (s *MemoryOverrides) Replace(next map[string]RouteOverride) {
	if next == nil {
		next = make(map[string]RouteOverride)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.set = next
}
