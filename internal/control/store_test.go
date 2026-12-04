package control

import (
	"context"
	"testing"
	"time"
)

// The control plane must keep its live overrides and drains in the router's
// store (not a private copy), and route reads back through it.
func TestManagerKeepsStateInRouterStore(t *testing.T) {
	mgr, rt, _, _ := setupTestControl(t)
	st := rt.Store()
	ctx := context.Background()

	if _, err := mgr.UpdateRoute(ctx, UpdateRouteRequest{
		VirtualModel: "virtual/fast",
		Target:       "llamacpp[yoshi]/qwen3.8-flash",
	}, "test", ""); err != nil {
		t.Fatalf("UpdateRoute: %v", err)
	}
	if ov, ok := st.Overrides.Load()["virtual/fast#"]; !ok || ov.Target != "llamacpp[yoshi]/qwen3.8-flash" {
		t.Fatalf("override not in the router's store: %+v", st.Overrides.Load())
	}

	if _, err := mgr.DrainTarget("vllm[iapetus]", 5*time.Minute, "gpu hot", "test"); err != nil {
		t.Fatalf("DrainTarget: %v", err)
	}
	if got := st.Drains.List(time.Now()); len(got) != 1 || got[0].Target != "vllm[iapetus]" {
		t.Fatalf("drain not in the router's store: %+v", got)
	}

	// State reads back through the store.
	state := mgr.State()
	if len(state.Overrides) != 1 || len(state.Drains) != 1 {
		t.Fatalf("State = %+v", state)
	}

	if _, err := mgr.Rollback(ctx, RollbackRequest{ResetToStartup: true, ClearDrains: true}, "test", ""); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if n, d := len(st.Overrides.Load()), len(st.Drains.List(time.Now())); n != 0 || d != 0 {
		t.Fatalf("rollback left overrides=%d drains=%d in the store", n, d)
	}
}
