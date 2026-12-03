package control

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

func setupTestControl(t *testing.T) (*Manager, *router.Router, *config.Config) {
	t.Helper()
	cfg, err := config.LoadFile(filepath.Join("..", "..", "configs", "testdata", "valid-full-dsl.yaml"), config.LoadOptions{AllowMissingEnv: true})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	for _, ref := range cfg.ReferencedRealModels() {
		cat.SetModelHealthForTest(ref.String(), catalog.StatusHealthy, nil)
	}
	rt, err := router.New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	tel := telemetry.New(cfg.Telemetry, nil)
	mgr, err := NewManager(cfg, rt, cat, tel)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	return mgr, rt, cfg
}

func TestManagerMutationsCycleRejectionCASAndRollback(t *testing.T) {
	mgr, rt, cfg := setupTestControl(t)

	// 1. Rejects live cycle injection! (virtual/code-sub -> virtual/router-root creates a cycle with router-root -> code-sub)
	_, err := mgr.UpdateRoute(UpdateRouteRequest{
		VirtualModel: "virtual/code-sub",
		ClassName:    "deep",
		Target:       "virtual/router-root",
	}, "test")
	if err == nil || !strings.Contains(err.Error(), "routing cycle detected") {
		t.Fatalf("expected routing cycle rejected on live mutation, got: %v", err)
	}

	// 2. Rejects invalid fallback weight sums (!= 100)!
	_, err = mgr.UpdateRoute(UpdateRouteRequest{
		VirtualModel: "virtual/fast",
		Fallbacks: []config.FallbackTarget{
			{Target: "llamacpp[yoshi]/qwen3.8-flash", Weight: 40},
			{Target: "openai/gpt-5-mini", Weight: 40},
		},
	}, "test")
	if err == nil || !strings.Contains(err.Error(), "weights must sum to 100") {
		t.Fatalf("expected invalid weight sum rejected, got: %v", err)
	}

	// 3. Dry-run validates without mutating version or routing state.
	st0 := mgr.State()
	stDry, err := mgr.UpdateRoute(UpdateRouteRequest{
		VirtualModel:    "virtual/fast",
		Target:          "llamacpp[yoshi]/qwen3.8-flash",
		ExpectedVersion: st0.Version,
		DryRun:          true,
	}, "test")
	if err != nil || stDry.Version != st0.Version || len(stDry.Overrides) != 0 {
		t.Fatalf("expected dry-run no-op, got st=%+v err=%v", stDry, err)
	}

	// 4. Live apply mutates in-memory routing immediately!
	st1, err := mgr.UpdateRoute(UpdateRouteRequest{
		VirtualModel:    "virtual/fast",
		Target:          "llamacpp[yoshi]/qwen3.8-flash",
		ExpectedVersion: st0.Version,
	}, "test")
	if err != nil || st1.Version != st0.Version+1 {
		t.Fatalf("expected live apply version bump, got st=%+v err=%v", st1, err)
	}
	dec, err := rt.Route(context.Background(), router.Request{
		VirtualKeySecret: cfg.VirtualKeys["dev-full"].Key,
		RequestedModel:   "virtual/fast",
	})
	if err != nil || dec.Candidates[0].CanonicalID != "llamacpp[yoshi]/qwen3.8-flash" {
		t.Fatalf("expected live mutated target llamacpp[yoshi]/qwen3.8-flash, got dec=%+v err=%v", dec, err)
	}

	// 5. Stale CAS version returns ErrVersionConflict!
	_, err = mgr.UpdateRoute(UpdateRouteRequest{
		VirtualModel:    "virtual/fast",
		Target:          "openai/gpt-5-mini",
		ExpectedVersion: st0.Version, // stale!
	}, "test")
	if !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict, got: %v", err)
	}

	// 6. Drain + 1-call Rollback(0, clearDrains=true) restores startup base config!
	_, _ = mgr.DrainTarget("vllm[iapetus]", 5*time.Minute, "gpu hot", "test")
	stRolled, err := mgr.Rollback(0, true, "test")
	if err != nil || len(stRolled.Overrides) != 0 || len(stRolled.Drains) != 0 {
		t.Fatalf("expected clean rollback, got st=%+v err=%v", stRolled, err)
	}
	dec, err = rt.Route(context.Background(), router.Request{
		VirtualKeySecret: cfg.VirtualKeys["dev-full"].Key,
		RequestedModel:   "virtual/fast",
	})
	if err != nil || dec.Candidates[0].CanonicalID != "vllm[iapetus]/qwen3.8-7b" {
		t.Fatalf("expected original startup target restored, got dec=%+v err=%v", dec, err)
	}
}

func TestMCPControlPlaneEndToEnd(t *testing.T) {
	mgr, _, _ := setupTestControl(t)

	mux := http.NewServeMux()
	mgr.RegisterRoutes(mux, func(h http.HandlerFunc) http.HandlerFunc { return h })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "0.1.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatalf("connect MCP client: %v", err)
	}
	defer session.Close()

	// List tools exposed by marv MCP control plane.
	tools, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools.Tools) < 6 {
		t.Fatalf("expected >=6 MCP control tools, got %d", len(tools.Tools))
	}

	// Call marv_drain_target via MCP.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "marv_drain_target",
		Arguments: map[string]any{
			"target": "vllm[iapetus]",
			"ttl":    "10m",
			"reason": "agent detected high TTFT",
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("marv_drain_target failed: res=%+v err=%v", res, err)
	}
	if len(mgr.State().Drains) != 1 || mgr.State().Drains[0].Target != "vllm[iapetus]" {
		t.Fatalf("expected vllm[iapetus] drained via MCP, got %+v", mgr.State().Drains)
	}

	// Call marv_rollback via MCP to clear drains.
	res, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name: "marv_rollback",
		Arguments: map[string]any{
			"to_version":   0,
			"clear_drains": true,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("marv_rollback failed: res=%+v err=%v", res, err)
	}
	if len(mgr.State().Drains) != 0 {
		t.Fatalf("expected drains cleared via MCP rollback, got %+v", mgr.State().Drains)
	}
}
