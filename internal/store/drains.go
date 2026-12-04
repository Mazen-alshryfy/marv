package store

import (
	"sync"
	"time"
)

// DrainEntry records a manual or agent-initiated temporary drain on a provider or model.
type DrainEntry struct {
	Target    string    `json:"target"` // "<provider>" or "<provider>/<model>"
	Reason    string    `json:"reason,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at,omitempty"` // zero means indefinite until undrained
}

// expired reports whether d has lapsed at now (strictly after ExpiresAt).
func (d DrainEntry) expired(now time.Time) bool {
	return !d.ExpiresAt.IsZero() && now.After(d.ExpiresAt)
}

// DrainStore holds active drains keyed by DrainEntry.Target.
//
// Reads take the caller's clock so expiry follows the circuit breaker's
// (injectable) notion of now; an entry is expired once now is strictly after a
// non-zero ExpiresAt, and implementations may drop expired entries as they read.
// The circuit breaker calls every method under its own lock, so an admission
// check and the drain it consults stay one atomic step.
type DrainStore interface {
	// Put adds or replaces the drain for ent.Target.
	Put(ent DrainEntry)
	// Delete removes the drain for target, reporting whether one was stored
	// (expired or not).
	Delete(target string) bool
	// List returns every unexpired drain, in no particular order.
	List(now time.Time) []DrainEntry
	// Lookup returns the unexpired drain on model ("<provider>/<model>"), else
	// the one on its provider. An empty argument matches nothing.
	Lookup(now time.Time, model, provider string) (DrainEntry, bool)
}

// MemoryDrains is a thread-safe in-memory DrainStore.
type MemoryDrains struct {
	mu     sync.Mutex
	drains map[string]DrainEntry
}

func NewMemoryDrains() *MemoryDrains {
	return &MemoryDrains{drains: make(map[string]DrainEntry)}
}

func (s *MemoryDrains) Put(ent DrainEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drains[ent.Target] = ent
}

func (s *MemoryDrains) Delete(target string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.drains[target]
	delete(s.drains, target)
	return ok
}

func (s *MemoryDrains) List(now time.Time) []DrainEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]DrainEntry, 0, len(s.drains))
	for k, d := range s.drains {
		if d.expired(now) {
			delete(s.drains, k)
			continue
		}
		out = append(out, d)
	}
	return out
}

func (s *MemoryDrains) Lookup(now time.Time, model, provider string) (DrainEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, key := range [2]string{model, provider} {
		if key == "" {
			continue
		}
		if d, ok := s.drains[key]; ok {
			if d.expired(now) {
				delete(s.drains, key)
				continue
			}
			return d, true
		}
	}
	return DrainEntry{}, false
}
