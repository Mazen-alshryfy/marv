package store

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/config"
)

func TestNewMemoryValidates(t *testing.T) {
	if err := NewMemory(0, 0).Validate(); err != nil {
		t.Fatalf("NewMemory: %v", err)
	}
	full := NewMemory(1, time.Minute)
	for name, st := range map[string]*Store{
		"nil store":          nil,
		"no sessions":        {Drains: full.Drains, Overrides: full.Overrides, ResponseStates: full.ResponseStates},
		"no drains":          {Sessions: full.Sessions, Overrides: full.Overrides, ResponseStates: full.ResponseStates},
		"no overrides":       {Sessions: full.Sessions, Drains: full.Drains, ResponseStates: full.ResponseStates},
		"no response states": {Sessions: full.Sessions, Drains: full.Drains, Overrides: full.Overrides},
		"empty literal":      {},
	} {
		if err := st.Validate(); err == nil {
			t.Errorf("%s: Validate accepted it", name)
		}
	}
}

// fakeClock is a settable clock for the TTL tests.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newClockedSessions(maxEntries int, ttl time.Duration) (*MemorySessions, *fakeClock) {
	clk := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	s := NewMemorySessions(maxEntries, ttl)
	s.now = clk.now
	return s, clk
}

func sessKey(id string) SessionKey {
	return SessionKey{VirtualKeyID: "vk", BaseModel: "virtual/m", SessionID: id}
}

func TestMemorySessionsDefaults(t *testing.T) {
	s := NewMemorySessions(0, -1)
	if s.maxEntries != 10000 || s.ttl != 45*time.Minute {
		t.Fatalf("defaults: max=%d ttl=%s, want 10000 and 45m", s.maxEntries, s.ttl)
	}
}

func TestMemorySessionsRoundTripAndKeyScope(t *testing.T) {
	s, clk := newClockedSessions(10, time.Minute)
	floors := map[string]string{"virtual/m": "big"}
	k := sessKey("a")
	s.Set(k, SessionPin{TargetID: "p/x", VirtualModelID: "virtual/m", ClassName: "big", ClassIndex: 2, Floors: floors})

	got, ok := s.Get(k)
	if !ok || got.TargetID != "p/x" || got.ClassName != "big" || got.ClassIndex != 2 || got.Floors["virtual/m"] != "big" {
		t.Fatalf("Get = %+v, %v", got, ok)
	}
	if !got.UpdatedAt.Equal(clk.now()) {
		t.Fatalf("a zero UpdatedAt must be stamped with the store clock, got %s", got.UpdatedAt)
	}

	// Every key field scopes the pin; LocalOnly in particular must never share one.
	local := k
	local.LocalOnly = true
	for _, other := range []SessionKey{local, {VirtualKeyID: "vk2", BaseModel: k.BaseModel, SessionID: "a"}, {VirtualKeyID: "vk", BaseModel: "virtual/n", SessionID: "a"}, sessKey("b")} {
		if _, ok := s.Get(other); ok {
			t.Fatalf("pin leaked to key %+v", other)
		}
	}

	// Set replaces the whole pin without growing the store.
	s.Set(k, SessionPin{TargetID: "p/y"})
	if got, _ := s.Get(k); got.TargetID != "p/y" || got.Floors != nil || s.Len() != 1 {
		t.Fatalf("replace: pin=%+v len=%d", got, s.Len())
	}

	s.Delete(k)
	s.Delete(k) // deleting a missing key is a no-op
	if _, ok := s.Get(k); ok || s.Len() != 0 {
		t.Fatalf("Delete left the pin behind (len=%d)", s.Len())
	}
}

func TestMemorySessionsTTL(t *testing.T) {
	s, clk := newClockedSessions(10, time.Minute)
	k := sessKey("a")
	s.Set(k, SessionPin{TargetID: "p/x"})

	// Exactly ttl old is still live; expiry is strictly after.
	clk.advance(time.Minute)
	if _, ok := s.Get(k); !ok {
		t.Fatal("pin exactly ttl old must still be served")
	}
	// Get does not refresh UpdatedAt: only a new Set does.
	clk.advance(time.Nanosecond)
	if _, ok := s.Get(k); ok {
		t.Fatal("pin older than ttl must not be served")
	}
	if s.Len() != 0 {
		t.Fatalf("an expired pin found by Get must be evicted, len=%d", s.Len())
	}

	// An explicit UpdatedAt is kept, so a pin can be stored already expired.
	s.Set(k, SessionPin{TargetID: "p/x", UpdatedAt: clk.now().Add(-2 * time.Minute)})
	if _, ok := s.Get(k); ok {
		t.Fatal("explicit stale UpdatedAt must be honoured")
	}
}

func TestMemorySessionsLRUBound(t *testing.T) {
	s, _ := newClockedSessions(2, time.Hour)
	s.Set(sessKey("a"), SessionPin{TargetID: "a"})
	s.Set(sessKey("b"), SessionPin{TargetID: "b"})
	s.Get(sessKey("a")) // a is now most recent; b is the eviction candidate
	s.Set(sessKey("c"), SessionPin{TargetID: "c"})

	if s.Len() != 2 {
		t.Fatalf("len=%d, want the bound 2", s.Len())
	}
	if _, ok := s.Get(sessKey("b")); ok {
		t.Fatal("least recently used pin b should have been evicted")
	}
	for _, id := range []string{"a", "c"} {
		if _, ok := s.Get(sessKey(id)); !ok {
			t.Fatalf("pin %s should have survived", id)
		}
	}
	// Re-setting an existing key counts as use and never evicts.
	s.Set(sessKey("a"), SessionPin{TargetID: "a2"})
	s.Set(sessKey("d"), SessionPin{TargetID: "d"})
	if _, ok := s.Get(sessKey("c")); ok {
		t.Fatal("c should have been evicted after a was refreshed")
	}
	if got, ok := s.Get(sessKey("a")); !ok || got.TargetID != "a2" {
		t.Fatalf("a = %+v, %v", got, ok)
	}
}

func TestMemorySessionsConcurrent(t *testing.T) {
	const workers, ops, bound = 8, 500, 64
	s := NewMemorySessions(bound, time.Hour)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := range ops {
				k := sessKey(fmt.Sprintf("s%d", (w*ops+i)%(bound*2)))
				switch i % 4 {
				case 0, 1:
					s.Set(k, SessionPin{TargetID: "t", Floors: map[string]string{"vm": "c"}})
				case 2:
					if pin, ok := s.Get(k); ok && pin.Floors["vm"] != "c" {
						t.Errorf("torn pin %+v", pin)
					}
				case 3:
					if i%40 == 3 {
						s.Delete(k)
					}
					if n := s.Len(); n > bound {
						t.Errorf("len %d exceeds bound %d", n, bound)
					}
				}
			}
		})
	}
	wg.Wait()
	if n := s.Len(); n > bound {
		t.Fatalf("len %d exceeds bound %d", n, bound)
	}
}

func TestMemoryDrains(t *testing.T) {
	d := NewMemoryDrains()
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d.Put(DrainEntry{Target: "prov", Reason: "provider", CreatedAt: t0})
	d.Put(DrainEntry{Target: "prov/model", Reason: "model", CreatedAt: t0, ExpiresAt: t0.Add(time.Minute)})

	// The model drain wins over the provider drain.
	if got, ok := d.Lookup(t0, "prov/model", "prov"); !ok || got.Reason != "model" {
		t.Fatalf("Lookup = %+v, %v; want the model drain", got, ok)
	}
	if got, ok := d.Lookup(t0, "other/model", "prov"); !ok || got.Reason != "provider" {
		t.Fatalf("Lookup = %+v, %v; want the provider drain", got, ok)
	}
	if _, ok := d.Lookup(t0, "other/model", "other"); ok {
		t.Fatal("Lookup matched an undrained target")
	}
	// An absent provider or model is passed as "", which must never match, even
	// against an entry stored under the empty target.
	d.Put(DrainEntry{Target: ""})
	if got, ok := d.Lookup(t0, "", "other"); ok {
		t.Fatalf("Lookup matched the empty target: %+v", got)
	}
	d.Delete("")

	// Expiry is strictly after ExpiresAt, and a zero ExpiresAt never expires.
	if _, ok := d.Lookup(t0.Add(time.Minute), "prov/model", ""); !ok {
		t.Fatal("drain must still hold at exactly ExpiresAt")
	}
	late := t0.Add(time.Minute + time.Nanosecond)
	if got, ok := d.Lookup(late, "prov/model", "prov"); !ok || got.Target != "prov" {
		t.Fatalf("an expired model drain must fall through to the provider drain, got %+v, %v", got, ok)
	}
	// The expired entry was purged on read, so Delete no longer finds it.
	if d.Delete("prov/model") {
		t.Fatal("expired drain should have been purged by Lookup")
	}

	d.Put(DrainEntry{Target: "prov/model", CreatedAt: t0, ExpiresAt: t0.Add(time.Minute)})
	if got := d.List(t0); len(got) != 2 {
		t.Fatalf("List(t0) = %+v, want 2 drains", got)
	}
	if got := d.List(late); len(got) != 1 || got[0].Target != "prov" {
		t.Fatalf("List(late) = %+v, want only the indefinite drain", got)
	}
	if d.Delete("prov/model") {
		t.Fatal("expired drain should have been purged by List")
	}

	// Put replaces; Delete reports whether anything was stored.
	d.Put(DrainEntry{Target: "prov", Reason: "again"})
	if got, _ := d.Lookup(t0, "", "prov"); got.Reason != "again" {
		t.Fatalf("Put did not replace: %+v", got)
	}
	if !d.Delete("prov") || d.Delete("prov") {
		t.Fatal("Delete must report true once, then false")
	}
	if got := d.List(t0); len(got) != 0 {
		t.Fatalf("List after deletes = %+v", got)
	}
}

func TestMemoryDrainsConcurrent(t *testing.T) {
	d := NewMemoryDrains()
	now := time.Now()
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for i := range 500 {
				target := fmt.Sprintf("p%d", (w+i)%16)
				switch i % 4 {
				case 0:
					d.Put(DrainEntry{Target: target, Reason: "r", ExpiresAt: now.Add(time.Duration(i%3-1) * time.Second)})
				case 1:
					if got, ok := d.Lookup(now, "", target); ok && got.Target != target {
						t.Errorf("Lookup(%s) returned %s", target, got.Target)
					}
				case 2:
					for _, e := range d.List(now) {
						if e.expired(now) {
							t.Errorf("List returned expired %+v", e)
						}
					}
				case 3:
					d.Delete(target)
				}
			}
		})
	}
	wg.Wait()
}

func TestMemoryOverrides(t *testing.T) {
	o := NewMemoryOverrides()
	if got := o.Load(); got == nil || len(got) != 0 {
		t.Fatalf("fresh Load = %v, want empty non-nil", got)
	}
	next := map[string]RouteOverride{"virtual/m#": {VirtualModel: "virtual/m", Target: "p/x", Fallbacks: []config.FallbackTarget{{Target: "p/y"}}}}
	o.Replace(next)
	if got := o.Load(); len(got) != 1 || got["virtual/m#"].Target != "p/x" {
		t.Fatalf("Load after Replace = %v", got)
	}
	o.Replace(nil)
	if got := o.Load(); got == nil || len(got) != 0 {
		t.Fatalf("Replace(nil) must store an empty set, got %v", got)
	}
}

func TestMemoryOverridesConcurrent(t *testing.T) {
	o := NewMemoryOverrides()
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for i := range 500 {
				if (w+i)%2 == 0 {
					// Copy-on-write, as the control plane does it: build a fresh set, then replace.
					cur := o.Load()
					next := make(map[string]RouteOverride, len(cur)+1)
					for k, v := range cur {
						next[k] = v
					}
					next[fmt.Sprintf("vm%d#", i%4)] = RouteOverride{Target: "t"}
					o.Replace(next)
				} else {
					for _, v := range o.Load() {
						if v.Target != "t" {
							t.Errorf("torn override %+v", v)
						}
					}
				}
			}
		})
	}
	wg.Wait()
}
