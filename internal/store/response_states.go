package store

import (
	"container/list"
	"sync"
	"time"
)

// Kinds of upstream-held state a ResponseStateKey can name.
const (
	ResponseStateResponse     = "response"
	ResponseStateConversation = "conversation"
)

// ResponseStateKey names a piece of OpenAI Responses API state: a stored response or a
// conversation. It is scoped by virtual key, so one key's requests are never routed by
// what another key's requests created.
type ResponseStateKey struct {
	VirtualKeyID string
	Kind         string // ResponseStateResponse or ResponseStateConversation
	ID           string
}

// ResponseState records where a piece of Responses API state lives: the upstream holds it
// under the account of the key that created it, so a later request that refers to it has
// to go to the same target with the same key.
type ResponseState struct {
	// TargetID is the canonical `<provider>/<model>` that served the request.
	TargetID   string `json:"target_id"`
	ProviderID string `json:"provider_id"`
	// KeyFingerprint identifies the provider key that was used (never the key itself);
	// empty for a keyless provider.
	KeyFingerprint string `json:"key_fingerprint,omitempty"`
	// Tokens is the size the upstream last reported for the state (input plus output
	// of the response that created or last extended it), 0 when it reported none.
	Tokens    int       `json:"tokens,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ResponseStateStore maps Responses API state to the upstream that holds it.
//
// Implementations bound their size and expire an entry once UpdatedAt is older than
// their TTL: Get never returns an expired entry, and Set stamps a zero UpdatedAt with
// the current time. An entry that is gone is not an error for the caller: the upstream
// still holds the state, marv just no longer knows where.
type ResponseStateStore interface {
	Get(key ResponseStateKey) (ResponseState, bool)
	Set(key ResponseStateKey, st ResponseState)
	Len() int
}

// Defaults for NewMemoryResponseStates. OpenAI keeps a stored response for 30 days, so
// an entry is kept as long; the size bound is what limits memory (an entry is a few
// hundred bytes).
const (
	DefaultResponseStateTTL        = 30 * 24 * time.Hour
	DefaultResponseStateMaxEntries = 50000
)

type responseStateEntry struct {
	key ResponseStateKey
	st  ResponseState
}

// MemoryResponseStates is a bounded, thread-safe LRU + TTL in-memory ResponseStateStore.
type MemoryResponseStates struct {
	mu         sync.Mutex
	maxEntries int
	ttl        time.Duration
	now        func() time.Time
	ll         *list.List
	items      map[ResponseStateKey]*list.Element
}

// NewMemoryResponseStates holds at most maxEntries entries, evicting the least recently
// used, and expires an entry ttl after its UpdatedAt (defaults apply when <= 0).
func NewMemoryResponseStates(maxEntries int, ttl time.Duration) *MemoryResponseStates {
	if maxEntries <= 0 {
		maxEntries = DefaultResponseStateMaxEntries
	}
	if ttl <= 0 {
		ttl = DefaultResponseStateTTL
	}
	return &MemoryResponseStates{
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        time.Now,
		ll:         list.New(),
		items:      make(map[ResponseStateKey]*list.Element),
	}
}

func (s *MemoryResponseStates) Get(key ResponseStateKey) (ResponseState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	elem, ok := s.items[key]
	if !ok {
		return ResponseState{}, false
	}
	ent := elem.Value.(*responseStateEntry)
	if s.now().Sub(ent.st.UpdatedAt) > s.ttl {
		s.ll.Remove(elem)
		delete(s.items, key)
		return ResponseState{}, false
	}
	s.ll.MoveToFront(elem)
	return ent.st, true
}

func (s *MemoryResponseStates) Set(key ResponseStateKey, st ResponseState) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if st.UpdatedAt.IsZero() {
		st.UpdatedAt = s.now()
	}
	if elem, ok := s.items[key]; ok {
		elem.Value.(*responseStateEntry).st = st
		s.ll.MoveToFront(elem)
		return
	}
	s.items[key] = s.ll.PushFront(&responseStateEntry{key: key, st: st})
	for s.ll.Len() > s.maxEntries {
		oldest := s.ll.Back()
		if oldest == nil {
			break
		}
		s.ll.Remove(oldest)
		delete(s.items, oldest.Value.(*responseStateEntry).key)
	}
}

// Len counts stored entries, including expired ones not yet evicted by a Get.
func (s *MemoryResponseStates) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ll.Len()
}
