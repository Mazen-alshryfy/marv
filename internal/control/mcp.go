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

type claimedActorCtxKey struct{}

func withClaimedActorContext(r *http.Request, claimed string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), claimedActorCtxKey{}, claimed))
}

func claimedActorFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(claimedActorCtxKey{}).(string); ok {
		return v
	}
	return ""
}

// DecisionSummary is a sanitized projection of telemetry.DecisionRecord that
// intentionally omits RequestBodyDebug and ResponseBodyDebug so client-controlled
// prompt/response text can never prompt-inject an operator agent holding mutation tools.
type DecisionSummary struct {
	Timestamp        time.Time               `json:"timestamp"`
	RequestID        string                  `json:"request_id"`
	VirtualKeyID     string                  `json:"virtual_key_id"`
	RequestedModel   string                  `json:"requested_model"`
	RouteModel       string                  `json:"route_model,omitempty"`
	UpstreamProvider string                  `json:"upstream_provider,omitempty"`
	UpstreamModel    string                  `json:"upstream_model,omitempty"`
	LocalOnly        bool                    `json:"local_only"`
	MatchedRule      string                  `json:"matched_rule,omitempty"`
	UsedTopCatchAll  bool                    `json:"used_top_catch_all,omitempty"`
	VirtualPath      []string                `json:"virtual_path,omitempty"`
	PrunedClasses    []telemetry.PrunedClass `json:"pruned_classes,omitempty"`
	ClassifierModel  string                  `json:"classifier_model,omitempty"`
	ClassifierChoice string                  `json:"classifier_choice,omitempty"`
	ClassifierError  string                  `json:"classifier_error,omitempty"`
	ClassifierMs     int64                   `json:"classifier_ms,omitempty"`
	UsedCatchAll     bool                    `json:"used_catch_all,omitempty"`
	Attempts         int                     `json:"attempts"`
	StatusCode       int                     `json:"status_code"`
	TTFTMs           int64                   `json:"ttft_ms,omitempty"`
	DurationMs       int64                   `json:"duration_ms"`
	Error            string                  `json:"error,omitempty"`

	CapabilityRejections []telemetry.CapabilityRejection `json:"capability_rejections,omitempty"`
}

func sanitizeDecisions(records []telemetry.DecisionRecord) []DecisionSummary {
	out := make([]DecisionSummary, len(records))
	for i, r := range records {
		out[i] = DecisionSummary{
			Timestamp:        r.Timestamp,
			RequestID:        r.RequestID,
			VirtualKeyID:     r.VirtualKeyID,
			RequestedModel:   r.RequestedModel,
			RouteModel:       r.RouteModel,
			UpstreamProvider: r.UpstreamProvider,
			UpstreamModel:    r.UpstreamModel,
			LocalOnly:        r.LocalOnly,
			MatchedRule:      r.MatchedRule,
			UsedTopCatchAll:  r.UsedTopCatchAll,
			VirtualPath:      r.VirtualPath,
			PrunedClasses:    r.PrunedClasses,
			ClassifierModel:  r.ClassifierModel,
			ClassifierChoice: r.ClassifierChoice,
			ClassifierError:  r.ClassifierError,
			ClassifierMs:     r.ClassifierMs,
			UsedCatchAll:     r.UsedCatchAll,
			Attempts:         r.Attempts,
			StatusCode:       r.StatusCode,
			TTFTMs:           r.TTFTMs,
			DurationMs:       r.DurationMs,
			Error:            r.Error,

			CapabilityRejections: r.CapabilityRejections,
		}
	}
	return out
}

func (m *Manager) registerReadOnlyTools(srv *mcp.Server) {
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
		RingBytes int64             `json:"ring_bytes"`
		Entries   []DecisionSummary `json:"entries"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "marv_get_recent_decisions",
		Description: "Return recent structured routing decision metadata from the bounded in-memory ring buffer (prompt/response bodies stripped).",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in decisionsIn) (*mcp.CallToolResult, decisionsOut, error) {
		limit := in.Limit
		if limit <= 0 {
			limit = 20
		}
		return nil, decisionsOut{
			RingBytes: m.telemetry.RingBuffer().SizeBytes(),
			Entries:   sanitizeDecisions(m.telemetry.RingBuffer().Recent(limit)),
		}, nil
	})

	type auditIn struct {
		Limit int `json:"limit,omitempty" jsonschema:"Maximum number of recent control-plane audit entries to return (default 20)"`
	}
	type auditOut struct {
		Entries []AuditEntry `json:"entries"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "marv_get_audit_log",
		Description: "Return recent control-plane mutation audit entries.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in auditIn) (*mcp.CallToolResult, auditOut, error) {
		limit := in.Limit
		if limit <= 0 {
			limit = 20
		}
		return nil, auditOut{Entries: m.AuditLog(limit)}, nil
	})
}

// NewReadOnlyMCPHandler builds an official Streamable HTTP MCP server exposing ONLY
// read-only inspection tools (no drain, route update, or rollback mutations).
func (m *Manager) NewReadOnlyMCPHandler() http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "marv-control-plane-readonly",
		Version: "0.2.0",
	}, nil)
	m.registerReadOnlyTools(srv)
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, nil)
}

// NewMCPHandler builds an official Streamable HTTP MCP server exposing marv's live control plane.
func (m *Manager) NewMCPHandler() http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "marv-control-plane",
		Version: "0.2.0",
	}, nil)

	// 1. Read-only inspection tools (prompt/response debug bodies stripped).
	m.registerReadOnlyTools(srv)

	// 2. Safe live mutation tools (provider URLs/keys/local flags remain strictly immutable).
	type drainIn struct {
		Target          string `json:"target" jsonschema:"Provider ID (e.g. vllm[yoshi]) or canonical model ID (e.g. vllm[yoshi]/qwen3.8-27b) to drain"`
		TTL             string `json:"ttl,omitempty" jsonschema:"Optional auto-expiry duration (e.g. 15m, 1h)"`
		Reason          string `json:"reason,omitempty" jsonschema:"Reason for draining"`
		ExpectedVersion uint64 `json:"expected_version,omitempty" jsonschema:"Optional optimistic-concurrency version check"`
		DryRun          bool   `json:"dry_run,omitempty" jsonschema:"If true, validate without applying"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "marv_drain_target",
		Description: "Temporarily drain a provider or model so traffic spills over to healthy fallbacks.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in drainIn) (*mcp.CallToolResult, StateSnapshot, error) {
		var ttl time.Duration
		if in.TTL != "" {
			d, err := time.ParseDuration(in.TTL)
			if err != nil {
				return nil, StateSnapshot{}, fmt.Errorf("invalid ttl %q: %w", in.TTL, err)
			}
			ttl = d
		}
		_, st, err := m.Drain(ctx, DrainRequest{
			Target:          in.Target,
			TTL:             ttl,
			Reason:          in.Reason,
			ExpectedVersion: in.ExpectedVersion,
			DryRun:          in.DryRun,
		}, "mcp", claimedActorFromContext(ctx))
		if err != nil {
			return nil, StateSnapshot{}, err
		}
		return nil, st, nil
	})

	type undrainIn struct {
		Target          string `json:"target" jsonschema:"Provider ID or canonical model ID to restore"`
		ExpectedVersion uint64 `json:"expected_version,omitempty" jsonschema:"Optional optimistic-concurrency version check"`
		DryRun          bool   `json:"dry_run,omitempty" jsonschema:"If true, validate without applying"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "marv_undrain_target",
		Description: "Remove an active drain from a provider or model.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in undrainIn) (*mcp.CallToolResult, StateSnapshot, error) {
		_, st, err := m.Undrain(ctx, DrainRequest{
			Target:          in.Target,
			ExpectedVersion: in.ExpectedVersion,
			DryRun:          in.DryRun,
		}, "mcp", claimedActorFromContext(ctx))
		if err != nil {
			return nil, StateSnapshot{}, err
		}
		return nil, st, nil
	})

	type updateRouteIn struct {
		VirtualModel    string                  `json:"virtual_model" jsonschema:"Canonical virtual model ID (e.g. virtual/coder or virtual/small)"`
		ClassName       string                  `json:"class_name,omitempty" jsonschema:"For complex virtual models: class name, 'catch_all', or 'classifier'; omit for simple virtual models"`
		Target          string                  `json:"target,omitempty" jsonschema:"Optional new primary target (canonical <provider>/<model>); omitted preserves prior override"`
		Fallbacks       []config.FallbackTarget `json:"fallbacks,omitempty" jsonschema:"Optional replacement weighted fallbacks (weights must sum to 100); omitted preserves prior override"`
		LocalFallback   *string                 `json:"local_fallback,omitempty" jsonschema:"Optional local_fallback override (must reference a local:true provider; empty string clears)"`
		ClearOverride   bool                    `json:"clear_override,omitempty" jsonschema:"If true, remove the override for this route"`
		TTL             string                  `json:"ttl,omitempty" jsonschema:"Optional auto-expiry duration (e.g. 15m, 1h)"`
		ExpectedVersion uint64                  `json:"expected_version,omitempty" jsonschema:"Optional optimistic-concurrency version check"`
		DryRun          bool                    `json:"dry_run,omitempty" jsonschema:"If true, validate without applying"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "marv_update_route",
		Description: "Atomically patch target, fallbacks, or local_fallback on a virtual model route (or clear its override) with full cycle, weight, and catalog validation.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in updateRouteIn) (*mcp.CallToolResult, StateSnapshot, error) {
		st, err := m.UpdateRoute(ctx, UpdateRouteRequest{
			VirtualModel:    in.VirtualModel,
			ClassName:       in.ClassName,
			Target:          in.Target,
			Fallbacks:       in.Fallbacks,
			LocalFallback:   in.LocalFallback,
			ClearOverride:   in.ClearOverride,
			TTL:             in.TTL,
			ExpectedVersion: in.ExpectedVersion,
			DryRun:          in.DryRun,
		}, "mcp", claimedActorFromContext(ctx))
		if err != nil {
			return nil, StateSnapshot{}, err
		}
		return nil, st, nil
	})

	type rollbackIn struct {
		ToVersion       uint64 `json:"to_version,omitempty" jsonschema:"Positive target version from history to restore (mutually exclusive with reset_to_startup)"`
		ResetToStartup  bool   `json:"reset_to_startup,omitempty" jsonschema:"If true, clear all overrides and reset to startup config"`
		ClearDrains     bool   `json:"clear_drains,omitempty" jsonschema:"Also clear all active drains"`
		ExpectedVersion uint64 `json:"expected_version,omitempty" jsonschema:"Optional optimistic-concurrency version check"`
		DryRun          bool   `json:"dry_run,omitempty" jsonschema:"If true, validate without applying"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "marv_rollback",
		Description: "Roll back in-memory routing overrides to a prior version or explicitly reset to startup config.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in rollbackIn) (*mcp.CallToolResult, StateSnapshot, error) {
		st, err := m.Rollback(ctx, RollbackRequest{
			ToVersion:       in.ToVersion,
			ResetToStartup:  in.ResetToStartup,
			ClearDrains:     in.ClearDrains,
			ExpectedVersion: in.ExpectedVersion,
			DryRun:          in.DryRun,
		}, "mcp", claimedActorFromContext(ctx))
		if err != nil {
			return nil, StateSnapshot{}, err
		}
		return nil, st, nil
	})

	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, nil)
}
