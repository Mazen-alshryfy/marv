package control

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
)

// A live route override goes through the same validation as a config load and the router
// then recomputes what each virtual model serves, so an override can never make a virtual
// model carry a dialect that a virtual model it now routes to does not serve.
func TestRouteOverrideCannotBypassNestedDialects(t *testing.T) {
	narrowNested := func(cfg *config.Config) {
		cfg.VirtualProviders["team-ml"].Models["vision-router"].Dialects = []string{"openai"}
		// virtual/router-root routes to it in the fixture; leave that model out of this.
	}
	ctx := context.Background()
	override := UpdateRouteRequest{VirtualModel: "virtual/code-sub", ClassName: "deep", Target: "team-ml/vision-router"}

	// The parent declares nothing: after the override it serves only what the nested
	// model serves, and a request in the other dialect is refused.
	mgr, rt, cfg, _ := setupTestControlWith(t, narrowNested)
	if got := rt.Snapshot().VirtualModelDialects("virtual/code-sub"); !slices.Equal(got, []string{"openai", "anthropic"}) {
		t.Fatalf("before the override virtual/code-sub serves %v", got)
	}
	if _, err := mgr.UpdateRoute(ctx, override, "test", ""); err != nil {
		t.Fatalf("UpdateRoute: %v", err)
	}
	if got := rt.Snapshot().VirtualModelDialects("virtual/code-sub"); !slices.Equal(got, []string{"openai"}) {
		t.Fatalf("after the override virtual/code-sub serves %v, want [openai]", got)
	}
	_, err := rt.Route(ctx, router.Request{VirtualKeySecret: cfg.VirtualKeys["dev-full"].Key, RequestedModel: "virtual/code-sub", Dialect: "anthropic", PromptExcerpt: "x"})
	if !errors.Is(err, router.ErrDialectMismatch) {
		t.Fatalf("an anthropic request after the override: want a dialect mismatch, got %v", err)
	}
	// Clearing the override restores it.
	if _, err := mgr.UpdateRoute(ctx, UpdateRouteRequest{VirtualModel: "virtual/code-sub", ClassName: "deep", ClearOverride: true}, "test", ""); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if got := rt.Snapshot().VirtualModelDialects("virtual/code-sub"); !slices.Equal(got, []string{"openai", "anthropic"}) {
		t.Fatalf("after clearing, virtual/code-sub serves %v", got)
	}

	// The parent declares both chat dialects: the override is refused, and nothing changes.
	mgr, rt, _, _ = setupTestControlWith(t, func(cfg *config.Config) {
		narrowNested(cfg)
		cfg.VirtualProviders["virtual"].Models["code-sub"].Dialects = []string{"openai", "anthropic"}
	})
	_, err = mgr.UpdateRoute(ctx, override, "test", "")
	if err == nil || !strings.Contains(err.Error(), `"virtual/code-sub" declares the anthropic dialect, but these targets cannot serve it: team-ml/vision-router`) {
		t.Fatalf("want the override refused for the anthropic dialect, got %v", err)
	}
	if got := rt.Snapshot().VirtualModelDialects("virtual/code-sub"); !slices.Equal(got, []string{"openai", "anthropic"}) {
		t.Fatalf("a refused override changed what virtual/code-sub serves: %v", got)
	}
}
