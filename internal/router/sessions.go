package router

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

// NormalizeSessionID hashes client-controlled session identifiers to a fixed-size
// token so unbounded headers or body fields can never bloat session map keys.
func NormalizeSessionID(raw string) string {
	if raw == "" {
		return ""
	}
	h := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(h[:16])
}

// SessionKey uniquely scopes a sticky session, ALWAYS including LocalOnly
// so toggling `:local-only` mid-conversation never reuses a cloud-pinned session.
type SessionKey struct {
	VirtualKeyID string
	BaseModel    string
	LocalOnly    bool
	SessionID    string
}

// SessionPin stores the pinned routing choice for a sticky session.
type SessionPin struct {
	TargetID       string    `json:"target_id"`
	VirtualModelID string    `json:"virtual_model_id,omitempty"`
	ClassName      string    `json:"class_name,omitempty"`
	ClassIndex     int       `json:"class_index"` // index within complex model classes (-1 if N/A)
	UpdatedAt      time.Time `json:"updated_at"`
	// Floors maps each complex virtual model the session has been classified in to the
	// class it last reached there; high_water_mark never classifies below it. It is carried
	// across turns served by a catch_all, and is never mutated once stored (copy-on-write).
	Floors map[string]string `json:"floors,omitempty"`
}

// SessionStore abstracts sticky-session state (in-memory LRU+TTL in v1; pluggable later).
type SessionStore interface {
	Get(key SessionKey) (SessionPin, bool)
	Set(key SessionKey, pin SessionPin)
	Delete(key SessionKey)
	Len() int
}

type lruEntry struct {
	key SessionKey
	pin SessionPin
}

// MemorySessionStore is a bounded, thread-safe LRU + TTL in-memory session store.
type MemorySessionStore struct {
	mu         sync.Mutex
	maxEntries int
	ttl        time.Duration
	now        func() time.Time
	ll         *list.List
	items      map[SessionKey]*list.Element
}

func NewMemorySessionStore(maxEntries int, ttl time.Duration) *MemorySessionStore {
	if maxEntries <= 0 {
		maxEntries = 10000
	}
	if ttl <= 0 {
		ttl = 45 * time.Minute
	}
	return &MemorySessionStore{
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        time.Now,
		ll:         list.New(),
		items:      make(map[SessionKey]*list.Element),
	}
}

func (s *MemorySessionStore) Get(key SessionKey) (SessionPin, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	elem, ok := s.items[key]
	if !ok {
		return SessionPin{}, false
	}
	ent := elem.Value.(*lruEntry)
	if s.now().Sub(ent.pin.UpdatedAt) > s.ttl {
		s.ll.Remove(elem)
		delete(s.items, key)
		return SessionPin{}, false
	}
	s.ll.MoveToFront(elem)
	return ent.pin, true
}

func (s *MemorySessionStore) Set(key SessionKey, pin SessionPin) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if pin.UpdatedAt.IsZero() {
		pin.UpdatedAt = s.now()
	}
	if elem, ok := s.items[key]; ok {
		ent := elem.Value.(*lruEntry)
		ent.pin = pin
		s.ll.MoveToFront(elem)
		return
	}
	elem := s.ll.PushFront(&lruEntry{key: key, pin: pin})
	s.items[key] = elem
	for s.ll.Len() > s.maxEntries {
		oldest := s.ll.Back()
		if oldest == nil {
			break
		}
		ent := oldest.Value.(*lruEntry)
		s.ll.Remove(oldest)
		delete(s.items, ent.key)
	}
}

func (s *MemorySessionStore) Delete(key SessionKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if elem, ok := s.items[key]; ok {
		s.ll.Remove(elem)
		delete(s.items, key)
	}
}

func (s *MemorySessionStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ll.Len()
}
