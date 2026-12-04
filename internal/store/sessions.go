package store

import (
	"container/list"
	"sync"
	"time"
)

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

// SessionStore holds sticky-session pins.
//
// The router reads a pin when it routes a turn and writes a whole new pin
// (Floors included) once an upstream has served it; there is no read-modify-write
// on the store. Implementations bound their size and expire a pin once
// UpdatedAt is older than their TTL: Get never returns an expired pin, and Set
// stamps a zero UpdatedAt with the current time. Pins are values; Floors is
// shared, never mutated, so implementations may keep it without copying.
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

// MemorySessions is a bounded, thread-safe LRU + TTL in-memory SessionStore.
type MemorySessions struct {
	mu         sync.Mutex
	maxEntries int
	ttl        time.Duration
	now        func() time.Time
	ll         *list.List
	items      map[SessionKey]*list.Element
}

// NewMemorySessions holds at most maxEntries pins (default 10000), evicting the
// least recently used, and expires a pin ttl (default 45m) after its UpdatedAt.
func NewMemorySessions(maxEntries int, ttl time.Duration) *MemorySessions {
	if maxEntries <= 0 {
		maxEntries = 10000
	}
	if ttl <= 0 {
		ttl = 45 * time.Minute
	}
	return &MemorySessions{
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        time.Now,
		ll:         list.New(),
		items:      make(map[SessionKey]*list.Element),
	}
}

func (s *MemorySessions) Get(key SessionKey) (SessionPin, bool) {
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

func (s *MemorySessions) Set(key SessionKey, pin SessionPin) {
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

func (s *MemorySessions) Delete(key SessionKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if elem, ok := s.items[key]; ok {
		s.ll.Remove(elem)
		delete(s.items, key)
	}
}

// Len counts stored pins, including expired ones not yet evicted by a Get.
func (s *MemorySessions) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ll.Len()
}
