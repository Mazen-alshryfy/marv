package control

import (
	"context"
	"testing"
)

func TestEffectiveConfigReflectsLiveOverrides(t *testing.T) {
	mgr, _, cfg, _ := setupTestControl(t)

	// Baseline: EffectiveConfig matches startup config.
	eff0 := mgr.EffectiveConfig()
	if got := eff0.VirtualProviders["virtual"].Models["fast"].Route.Target; got != cfg.VirtualProviders["virtual"].Models["fast"].Route.Target {
		t.Fatalf("expected baseline target %q, got %q", cfg.VirtualProviders["virtual"].Models["fast"].Route.Target, got)
	}

	st0 := mgr.State()
	st1, err := mgr.UpdateRoute(context.Background(), UpdateRouteRequest{
		VirtualModel:    "virtual/fast",
		Target:          "llamacpp[yoshi]/qwen3.8-flash",
		ExpectedVersion: st0.Version,
	}, "test", "")
	if err != nil || st1.Version != st0.Version+1 {
		t.Fatalf("expected live apply, got st=%+v err=%v", st1, err)
	}

	// EffectiveConfig now carries the override, and the base config is untouched.
	eff1 := mgr.EffectiveConfig()
	if got := eff1.VirtualProviders["virtual"].Models["fast"].Route.Target; got != "llamacpp[yoshi]/qwen3.8-flash" {
		t.Fatalf("expected overridden target, got %q", got)
	}
	if got := mgr.baseCfg.VirtualProviders["virtual"].Models["fast"].Route.Target; got != cfg.VirtualProviders["virtual"].Models["fast"].Route.Target {
		t.Fatalf("base config must remain immutable, got %q", got)
	}

	// Rollback to startup clears the override from the effective view.
	if _, err := mgr.Rollback(context.Background(), RollbackRequest{ResetToStartup: true}, "test", ""); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	eff2 := mgr.EffectiveConfig()
	if got := eff2.VirtualProviders["virtual"].Models["fast"].Route.Target; got != cfg.VirtualProviders["virtual"].Models["fast"].Route.Target {
		t.Fatalf("expected startup target after rollback, got %q", got)
	}
}
