package control

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/telemetry"
)

// NewMCPHandler builds an official Streamable HTTP MCP server exposing marv's live control plane.
func (m *Manager) NewMCPHandler() http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "marv-control-plane",
		Version: "0.2.0",
	}, nil)

	// 1. Read-only inspection tools.
	type emptyIn struct{}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "marv_get_routing_state",
		Description: "Return current routing table version, active drains, circuit breaker states, active overrides, and session count.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ emptyIn) (*mcp.CallToolResult, StateSnapshot, error) {
		return nil, m.State(), nil
	})

	type modelsOut struct {
		Models []*catalog.ModelEntry `json:"models"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "marv_get_model_health",
		Description: "Return all exposed models with live health status, locality, and discovered capabilities.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ emptyIn) (*mcp.CallToolResult, modelsOut, error) {
		return nil, modelsOut{Models: m.catalog.ListExposed()}, nil
	})

	type decisionsIn struct {
		Limit int `json:"limit,omitempty" jsonschema:"Maximum number of recent routing decisions to return (default 20)"`
	}
	type decisionsOut struct {
		RingBytes int64                      `json:"ring_bytes"`
		Entries   []telemetry.DecisionRecord `json:"entries"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "marv_get_recent_decisions",
		Description: "Return recent structured routing decisions from the bounded in-memory ring buffer.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in decisionsIn) (*mcp.CallToolResult, decisionsOut, error) {
		limit := in.Limit
		if limit <= 0 {
			limit = 20
		}
		return nil, decisionsOut{
			RingBytes: m.telemetry.RingBuffer().SizeBytes(),
			Entries:   m.telemetry.RingBuffer().Recent(limit),
		}, nil
	})

	// 2. Safe live mutation tools (provider URLs/keys/local flags remain strictly immutable).
	type drainIn struct {
		Target string `json:"target" jsonschema:"Provider ID (e.g. vllm[yoshi]) or canonical model ID (e.g. vllm[yoshi]/qwen3.8-27b) to drain"`
		TTL    string `json:"ttl,omitempty" jsonschema:"Optional auto-expiry duration (e.g. 15m, 1h)"`
		Reason string `json:"reason,omitempty" jsonschema:"Reason for draining"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "marv_drain_target",
		Description: "Temporarily drain a provider or model so traffic spills over to healthy fallbacks.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in drainIn) (*mcp.CallToolResult, StateSnapshot, error) {
		var ttl time.Duration
		if in.TTL != "" {
			d, err := time.ParseDuration(in.TTL)
			if err != nil {
				return nil, StateSnapshot{}, fmt.Errorf("invalid ttl %q: %w", in.TTL, err)
			}
			ttl = d
		}
		if _, err := m.DrainTarget(in.Target, ttl, in.Reason, "mcp"); err != nil {
			return nil, StateSnapshot{}, err
		}
		return nil, m.State(), nil
	})

	type undrainIn struct {
		Target string `json:"target" jsonschema:"Provider ID or canonical model ID to restore"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "marv_undrain_target",
		Description: "Remove an active drain from a provider or model.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in undrainIn) (*mcp.CallToolResult, StateSnapshot, error) {
		m.UndrainTarget(in.Target, "mcp")
		return nil, m.State(), nil
	})

	type updateRouteIn struct {
		VirtualModel    string                  `json:"virtual_model" jsonschema:"Canonical virtual model ID (e.g. virtual/coder or virtual/small)"`
		ClassName       string                  `json:"class_name,omitempty" jsonschema:"For complex virtual models: class name, 'catch_all', or 'classifier'; omit for simple virtual models"`
		Target          string                  `json:"target,omitempty" jsonschema:"Optional new primary target (canonical <provider>/<model>)"`
		Fallbacks       []config.FallbackTarget `json:"fallbacks,omitempty" jsonschema:"Optional replacement weighted fallbacks (weights must sum to 100)"`
		ExpectedVersion uint64                  `json:"expected_version,omitempty" jsonschema:"Optional optimistic-concurrency version check"`
		DryRun          bool                    `json:"dry_run,omitempty" jsonschema:"If true, validate without applying"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "marv_update_route",
		Description: "Atomically update target or fallback weights on a virtual model route with full cycle and weight validation.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in updateRouteIn) (*mcp.CallToolResult, StateSnapshot, error) {
		st, err := m.UpdateRoute(UpdateRouteRequest{
			VirtualModel:    in.VirtualModel,
			ClassName:       in.ClassName,
			Target:          in.Target,
			Fallbacks:       in.Fallbacks,
			ExpectedVersion: in.ExpectedVersion,
			DryRun:          in.DryRun,
		}, "mcp")
		if err != nil {
			return nil, StateSnapshot{}, err
		}
		return nil, st, nil
	})

	type rollbackIn struct {
		ToVersion   uint64 `json:"to_version,omitempty" jsonschema:"Target version to restore (0 resets to startup config)"`
		ClearDrains bool   `json:"clear_drains,omitempty" jsonschema:"Also clear all active drains"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "marv_rollback",
		Description: "Roll back in-memory routing overrides to a prior version (or 0 for startup config).",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in rollbackIn) (*mcp.CallToolResult, StateSnapshot, error) {
		st, err := m.Rollback(in.ToVersion, in.ClearDrains, "mcp")
		if err != nil {
			return nil, StateSnapshot{}, err
		}
		return nil, st, nil
	})

	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, nil)
}
