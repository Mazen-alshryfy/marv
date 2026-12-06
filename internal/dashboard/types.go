// Package dashboard implements marv's read-only admin dashboard: a single
// embedded UI served on the isolated admin listener under /dashboard/, gated
// by GitHub SSO (OAuth authorization-code + PKCE) and an explicit allow-list.
//
// It exposes strictly read-only views over live routing state (routing rules,
// providers, discovered models, health, capability gaps, metrics, virtual
// model routing summaries). It never mutates routing state and never exposes
// upstream API keys, virtual key secrets, or request/response bodies.
package dashboard

import (
	"time"

	"github.com/mwpastore/marv/internal/config"
)

// StateView is the complete read-only state snapshot served to the UI.
type StateView struct {
	GeneratedAt    time.Time            `json:"generated_at"`
	Overview       Overview             `json:"overview"`
	Routing        RoutingView          `json:"routing"`
	Providers      []ProviderView       `json:"providers"`
	Models         []ModelView          `json:"models"`
	VirtualModels  []VirtualModelView   `json:"virtual_models"`
	Health         HealthView           `json:"health"`
	CapabilityGaps []ModelCapabilityGap `json:"capability_gaps"`
}

type Overview struct {
	Version          uint64 `json:"version"`
	MarvVersion      string `json:"marv_version"`
	ActiveSessions   int    `json:"active_sessions"`
	ProvidersTotal   int    `json:"providers_total"`
	ProvidersHealthy int    `json:"providers_healthy"`
	ModelsTotal      int    `json:"models_total"`
	ModelsHealthy    int    `json:"models_healthy"` // visible models currently healthy
	ModelsFailing    int    `json:"models_failing"` // visible models currently failing/degraded
	VisibleModels    int    `json:"visible_models"`
	HiddenModels     int    `json:"hidden_models"`
	BreakersOpen     int    `json:"breakers_open"`
	Drains           int    `json:"drains"`
	RingBufferBytes  int64  `json:"ring_buffer_bytes"`
}

type RoutingView struct {
	Rules             []RuleView       `json:"rules"`
	CatchAll          string           `json:"catch_all,omitempty"`
	MaxNestingDepth   int              `json:"max_nesting_depth"`
	ResponseModelMode string           `json:"response_model_mode"`
	Sessions          SessionsView     `json:"sessions"`
	VirtualKeys       []VirtualKeyView `json:"virtual_keys"`
}

// RuleView is one top-level CEL routing rule (order preserved: first match wins).
type RuleView struct {
	Order  int    `json:"order"`
	Name   string `json:"name"`
	Scope  string `json:"scope"` // "all" or comma-joined virtual key IDs
	When   string `json:"when"`
	Target string `json:"target"`
}

type SessionsView struct {
	Enabled          bool   `json:"enabled"`
	TTL              string `json:"ttl"`
	MaxEntries       int    `json:"max_entries"`
	EscalationPolicy string `json:"escalation_policy"`
}

// VirtualKeyView exposes key POLICY only — never the key secret.
type VirtualKeyView struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	AllowedModels  []string `json:"allowed_models,omitempty"`
	ForceLocalOnly bool     `json:"force_local_only,omitempty"`
	DebugLogging   bool     `json:"debug_logging,omitempty"`
}

type ProviderView struct {
	ID               string      `json:"id"`
	Engine           string      `json:"engine,omitempty"`
	Dialects         []string    `json:"dialects"`
	Local            bool        `json:"local"`
	Discover         bool        `json:"discover"`
	BaseURL          string      `json:"base_url"`
	DiscoverInterval string      `json:"discover_interval"`
	Keys             int         `json:"keys"`
	Aliases          []AliasView `json:"aliases,omitempty"`
	Passthrough      []string    `json:"passthrough,omitempty"`
	Slots            *SlotView   `json:"slots,omitempty"`
	Queue            *QueueView  `json:"queue,omitempty"`
	Status           string      `json:"status"`
	StatusReason     string      `json:"status_reason,omitempty"`
	LastChecked      *time.Time  `json:"last_checked,omitempty"`
	DiscoveredCount  int         `json:"discovered_count"`
}

type AliasView struct {
	Match string `json:"match"`
	As    string `json:"as"`
}

type SlotView struct {
	Total     int       `json:"total"`
	Busy      int       `json:"busy"`
	UpdatedAt time.Time `json:"updated_at"`
}

// QueueView is the last polled request queue of a local vLLM provider (/metrics).
type QueueView struct {
	Waiting   int       `json:"waiting"`
	Running   int       `json:"running"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ModelView is one real or virtual model with its visibility class, health,
// capability state, and live metrics.
type ModelView struct {
	ID          string `json:"id"`
	Provider    string `json:"provider"`
	UpstreamID  string `json:"upstream_id"`
	Local       bool   `json:"local"`
	Virtual     bool   `json:"virtual"`
	Exposed     bool   `json:"exposed"`
	Visible     bool   `json:"visible"` // shown by default (local/aliased/passthrough/health-checked)
	Aliased     bool   `json:"aliased,omitempty"`
	Passthrough bool   `json:"passthrough,omitempty"`
	Referenced  bool   `json:"referenced,omitempty"` // referenced by routing config -> health-checked
	// LocalCapable is virtual-model only: a `:local-only` request to this model
	// still has a local candidate. It does not mean requests stay local by
	// default — real local models carry Local instead.
	LocalCapable bool `json:"local_capable,omitempty"`
	// Dialects is virtual-model only: the client dialects it serves (see
	// VirtualModelView.Dialects).
	Dialects     []string             `json:"dialects,omitempty"`
	Status       string               `json:"status"`
	StatusReason string               `json:"status_reason,omitempty"`
	LastChecked  *time.Time           `json:"last_checked,omitempty"`
	Capabilities *config.Capabilities `json:"capabilities,omitempty"`
	MissingAttrs []AttrGap            `json:"missing_attrs,omitempty"`
	Metrics      *ModelMetrics        `json:"metrics,omitempty"`

	// CapabilitySources says which layer set each known capability: the
	// embedded table (with its rule and source URL), provider
	// default_capabilities, discovery, or per-model config.
	CapabilitySources config.CapabilityProvenance `json:"capability_sources,omitempty"`
	// CapabilitiesFrom is virtual-model only: the canonical target from which
	// this virtual model inherits capabilities.
	CapabilitiesFrom string `json:"capabilities_from,omitempty"`
}

// AttrGap is a capability attribute that is unknown (nil) for a model and may
// need to be defined manually in the config file.
type AttrGap struct {
	Name         string `json:"name"`
	Discoverable bool   `json:"discoverable"` // marv auto-discovers it from this provider type when the server reports it
}

type VirtualModelView struct {
	ID                string `json:"id"`
	Type              string `json:"type"` // "simple" | "complex"
	ResponseModelMode string `json:"response_model_mode,omitempty"`
	LocalCapable      bool   `json:"local_capable"`
	// Dialects lists the client dialects the virtual model serves, declared or implied
	// by its targets: "openai" and/or "anthropic", or "typesafe" alone.
	Dialects []string `json:"dialects"`
	// CapabilitiesFrom is the resolved canonical `<provider>/<model>` target
	// from which this virtual model inherits capabilities (same semantics as
	// ModelView.CapabilitiesFrom; empty when no target is inherited).
	CapabilitiesFrom string      `json:"capabilities_from,omitempty"`
	Route            *RouteView  `json:"route,omitempty"`
	Classifier       *RouteView  `json:"classifier,omitempty"`
	CatchAll         *RouteView  `json:"catch_all,omitempty"`
	Classes          []ClassView `json:"classes,omitempty"`
	Summary          []string    `json:"summary"` // rendered routing-rule summary lines
}

// RouteView is one rendered route (target + weighted fallbacks + local_fallback),
// optionally flagged when a live control-plane override is applied to it.
type RouteView struct {
	Target        string         `json:"target"`
	LocalFallback string         `json:"local_fallback,omitempty"`
	Fallbacks     []FallbackView `json:"fallbacks,omitempty"`
	Overridden    bool           `json:"overridden,omitempty"`
}

type FallbackView struct {
	Target string `json:"target"`
	Weight int    `json:"weight"`
}

type ClassView struct {
	Name       string     `json:"name"`
	Signals    []string   `json:"signals,omitempty"`
	Examples   []string   `json:"examples,omitempty"`
	Route      *RouteView `json:"route,omitempty"`
	Overridden bool       `json:"overridden,omitempty"`
}

type HealthView struct {
	Providers []ProviderHealthView `json:"providers"`
	Models    []ModelHealthView    `json:"models"`
	Breakers  []BreakerInfo        `json:"breakers"`
	Drains    []DrainInfo          `json:"drains"`
	Overrides []OverrideInfo       `json:"overrides"`
}

type ProviderHealthView struct {
	ID           string     `json:"id"`
	Status       string     `json:"status"`
	StatusReason string     `json:"status_reason,omitempty"`
	LastChecked  *time.Time `json:"last_checked,omitempty"`
}

type ModelHealthView struct {
	ID           string     `json:"id"`
	Status       string     `json:"status"`
	StatusReason string     `json:"status_reason,omitempty"`
	LastChecked  *time.Time `json:"last_checked,omitempty"`
}

type BreakerInfo struct {
	Scope             string     `json:"scope"`
	State             string     `json:"state"`
	Reason            string     `json:"reason,omitempty"`
	InFlight          int        `json:"in_flight"`
	ConsecutiveErrors int        `json:"consecutive_errors"`
	SlowTTFTStreak    int        `json:"slow_ttft_streak"`
	OpenUntil         *time.Time `json:"open_until,omitempty"`
}

type DrainInfo struct {
	Target    string     `json:"target"`
	Reason    string     `json:"reason,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type OverrideInfo struct {
	VirtualModel string     `json:"virtual_model"`
	ClassName    string     `json:"class_name,omitempty"`
	Target       string     `json:"target,omitempty"`
	UpdatedAt    time.Time  `json:"updated_at"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
}

// ModelCapabilityGap lists every unknown attribute for one model with its
// discoverability classification.
type ModelCapabilityGap struct {
	ID           string    `json:"id"`
	Provider     string    `json:"provider"`
	Engine       string    `json:"engine,omitempty"`
	MissingAttrs []AttrGap `json:"missing_attrs"`
	// TableAttrs are attributes known only because marv's embedded capability
	// table filled them: nothing in config or discovery set them.
	TableAttrs []TableAttr `json:"table_attrs,omitempty"`
}

// TableAttr is a capability attribute whose value came from the embedded
// capability table, with the rule that matched and its source URL.
type TableAttr struct {
	Name string `json:"name"`
	Rule string `json:"rule"`
	URL  string `json:"url,omitempty"`
}

// ModelMetrics aggregates live Prometheus counters/histograms for one upstream model.
type ModelMetrics struct {
	Requests int64  `json:"requests"`
	Errors   int64  `json:"errors"`
	P50Ms    *int64 `json:"p50_ms,omitempty"`
	P95Ms    *int64 `json:"p95_ms,omitempty"`
	// *AtLeast marks a quantile whose rank fell in the histogram's implicit
	// +Inf bucket: the paired value is the highest finite bucket bound, so the
	// true quantile is >= it (the UI renders "> …") rather than an estimate.
	P50AtLeast     bool   `json:"p50_at_least,omitempty"`
	P95AtLeast     bool   `json:"p95_at_least,omitempty"`
	TTFTP50Ms      *int64 `json:"ttft_p50_ms,omitempty"`
	TTFTP99Ms      *int64 `json:"ttft_p99_ms,omitempty"`
	TTFTP50AtLeast bool   `json:"ttft_p50_at_least,omitempty"`
	TTFTP99AtLeast bool   `json:"ttft_p99_at_least,omitempty"`
	Fallbacks      int64  `json:"fallbacks,omitempty"`
}
