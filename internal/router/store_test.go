package router

import (
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/store"
)

// NewWithStore must route every sticky-session pin and drain through the store
// it is given, not a private copy.
func TestNewWithStoreUsesGivenStore(t *testing.T) {
	_, cat, cfg := loadTestRouter(t, "configs/testdata/valid-escalation-policy.yaml", nil)
	cfg.Sessions.Enabled = true

	if _, err := NewWithStore(cfg, cat, nil, &store.Store{}); err == nil {
		t.Fatal("NewWithStore accepted a store with no backends")
	}

	st := store.NewMemory(10, time.Hour)
	wants := []string{"mid"}
	rt, err := NewWithStore(cfg, cat, preferFirst(&wants), st)
	if err != nil {
		t.Fatalf("NewWithStore: %v", err)
	}
	if rt.Store() != st || rt.Sessions() != st.Sessions {
		t.Fatal("router does not expose the store it was given")
	}

	req := Request{
		VirtualKeySecret: cfg.VirtualKeys["tester"].Key,
		RequestedModel:   policyLabVM,
		SessionID:        "sess",
		Capabilities:     catalog.RequestCapabilities{EstimatedInputTokens: 500},
	}
	dec := routeAndCommit(t, rt, req)
	pin, ok := st.Sessions.Get(dec.sessionKey)
	if !ok || pin.TargetID != "local/mid-text-16k" || pin.Floors[policyLabVM] != "mid" {
		t.Fatalf("committed pin not in the given store: %+v, %v", pin, ok)
	}

	// A drain made through the breaker lands in the store, and one put straight
	// into the store is enforced by the breaker.
	rt.Breaker().Drain("local/mid-text-16k", time.Minute, "maintenance")
	if got := st.Drains.List(time.Now()); len(got) != 1 || got[0].Target != "local/mid-text-16k" {
		t.Fatalf("drain not in the given store: %+v", got)
	}
	st.Drains.Put(store.DrainEntry{Target: "local", Reason: "direct"})
	if ok, reason := rt.Breaker().Allow("local/lite-vision-64k", "local", nil); ok || reason != "drained(local): direct" {
		t.Fatalf("breaker ignored a drain in the store: ok=%v reason=%q", ok, reason)
	}
}
