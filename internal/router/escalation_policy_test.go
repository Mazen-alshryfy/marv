package router

import (
	"context"
	"strings"
	"testing"
)

// A runtime config swap carrying the unimplemented reclassify_on_trigger policy
// must be refused like any other invalid config, leaving the running snapshot
// (and its high_water_mark policy) serving.
func TestSwapConfigRejectsReclassifyOnTrigger(t *testing.T) {
	rt, _, cfg := loadTestRouter(t, "configs/testdata/valid-pruning-and-fallback.yaml", &stubClassifier{returnClass: "small-text"})
	cfg.Sessions.Enabled = true
	cfg.Sessions.EscalationPolicy = "high_water_mark"
	if err := rt.SwapConfig(cfg); err != nil {
		t.Fatalf("swap config: %v", err)
	}
	before := rt.Snapshot()

	next := cfg.Clone()
	next.Sessions.EscalationPolicy = "reclassify_on_trigger"
	err := rt.SwapConfig(next)
	if err == nil {
		t.Fatal("expected SwapConfig to reject reclassify_on_trigger")
	}
	if !strings.Contains(err.Error(), "issues/23") {
		t.Errorf("rejection should point at issue #23, got %v", err)
	}

	after := rt.Snapshot()
	if after != before {
		t.Fatalf("snapshot replaced after rejected swap: version %d -> %d", before.Version, after.Version)
	}
	if got := after.Cfg.Sessions.EscalationPolicy; got != "high_water_mark" {
		t.Fatalf("running escalation_policy = %q, want high_water_mark", got)
	}
	if _, err := rt.Route(context.Background(), Request{
		VirtualKeySecret: cfg.VirtualKeys["tester"].Key,
		RequestedModel:   "virtual/pruning-lab",
		SessionID:        "sess-1",
	}); err != nil {
		t.Fatalf("route after rejected swap: %v", err)
	}
}
