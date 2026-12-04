// Package store holds marv's mutable runtime state behind small interfaces:
// sticky-session pins, control-plane route overrides, target drains, and where
// Responses API state lives.
//
// v1 ships only the in-memory implementations here (spec §4: single replica,
// state resets on restart). The interfaces are shaped by how internal/router
// and internal/control use that state today, so a persistent or shared backend
// could be slotted in later without touching their call sites.
//
// This package is a leaf: it imports nothing from marv except internal/config,
// so router and control can both depend on it without a cycle. The value types
// (SessionPin, DrainEntry, RouteOverride, ResponseState) live here for the same reason;
// router and control re-export them as type aliases.
package store

import (
	"errors"
	"time"
)

// Store bundles the runtime state backends a router and its control plane share.
type Store struct {
	Sessions  SessionStore
	Drains    DrainStore
	Overrides OverrideStore
	// ResponseStates maps OpenAI Responses API state (stored responses, conversations)
	// to the target and key that hold it.
	ResponseStates ResponseStateStore
}

// NewMemory returns the default pure in-memory store. maxSessions and
// sessionTTL bound the session pins (defaults apply when <= 0).
func NewMemory(maxSessions int, sessionTTL time.Duration) *Store {
	return &Store{
		Sessions:       NewMemorySessions(maxSessions, sessionTTL),
		Drains:         NewMemoryDrains(),
		Overrides:      NewMemoryOverrides(),
		ResponseStates: NewMemoryResponseStates(0, 0),
	}
}

// Validate reports whether every backend is set.
func (s *Store) Validate() error {
	switch {
	case s == nil:
		return errors.New("store: nil store")
	case s.Sessions == nil:
		return errors.New("store: nil session store")
	case s.Drains == nil:
		return errors.New("store: nil drain store")
	case s.Overrides == nil:
		return errors.New("store: nil override store")
	case s.ResponseStates == nil:
		return errors.New("store: nil response state store")
	}
	return nil
}
