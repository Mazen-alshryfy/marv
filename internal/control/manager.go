package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

const (
	maxHistoryEntries = 50
	maxAuditEntries   = 500
)

var (
	ErrVersionConflict = errors.New("version conflict (stale expected_version)")
	ErrNotFound        = errors.New("virtual model or class not found")
)

// RouteOverride describes a live in-memory override for a simple virtual model route
// or a complex virtual model's class/catch_all/classifier route.
type RouteOverride struct {
	VirtualModel  string                  `json:"virtual_model"`
	ClassName     string                  `json:"class_name,omitempty"` // "" for simple model; class name, "catch_all", or "classifier" for complex
	Target        string                  `json:"target,omitempty"`
	HasFallbacks  bool                    `json:"has_fallbacks,omitempty"`
	Fallbacks     []config.FallbackTarget `json:"fallbacks,omitempty"`
	LocalFallback *string                 `json:"local_fallback,omitempty"`
	UpdatedAt     time.Time               `json:"updated_at"`
	ExpiresAt     time.Time               `json:"expires_at,omitempty"`
}

// AuditEntry logs every runtime control-plane mutation.
type AuditEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Version   uint64    `json:"version"`
	Actor     string    `json:"actor"`
	Action    string    `json:"action"`
	Detail    string    `json:"detail"`
	DryRun    bool      `json:"dry_run,omitempty"`
}

// StateSnapshot summarizes live routing & control-plane state.
type StateSnapshot struct {
	Version        uint64                 `json:"version"`
	ActiveSessions int                    `json:"active_sessions"`
	Drains         []router.DrainEntry    `json:"drains"`
	Breakers       []router.BreakerStatus `json:"breakers"`
	Overrides      []RouteOverride        `json:"overrides"`
}

type versionRecord struct {
	version   uint64
	overrides map[string]RouteOverride
}

// Manager coordinates atomic, validated, versioned in-memory routing mutations.
// Provider URLs, API keys, `local` flags, and `:local-only` rules are strictly immutable here.
type Manager struct {
	mu        sync.Mutex
	baseCfg   *config.Config
	router    *router.Router
	catalog   *catalog.Catalog
	telemetry *telemetry.Collector
	logger    *slog.Logger
	now       func() time.Time

	version     uint64
	overrides   map[string]RouteOverride // key: vmID + "#" + className
	history     []versionRecord
	audit       []AuditEntry
	expiryTimer *time.Timer
}

func NewManager(baseCfg *config.Config, rt *router.Router, cat *catalog.Catalog, tel *telemetry.Collector) (*Manager, error) {
	if baseCfg == nil {
		return nil, errors.New("base config is required")
	}
	cloned := baseCfg.Clone()
	v := rt.Snapshot().Version
	return &Manager{
		baseCfg:   cloned,
		router:    rt,
		catalog:   cat,
		telemetry: tel,
		logger:    slog.Default(),
		now:       time.Now,
		version:   v,
		overrides: make(map[string]RouteOverride),
		history: []versionRecord{
			{version: v, overrides: make(map[string]RouteOverride)},
		},
	}, nil
}

// SetLogger attaches a structured logger for durable control-plane audit streaming.
func (m *Manager) SetLogger(l *slog.Logger) {
	if l == nil {
		return
	}
	m.mu.Lock()
	m.logger = l
	m.mu.Unlock()
}

// State returns current live routing state, purging any expired TTL route overrides first.
func (m *Manager) State() StateSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.purgeExpiredOverridesLocked(context.Background())
	return m.stateLocked()
}

func (m *Manager) AuditLog(limit int) []AuditEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.audit)
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]AuditEntry, 0, limit)
	for i := n - 1; i >= n-limit; i-- {
		out = append(out, m.audit[i])
	}
	return out
}

// DrainRequest configures a drain or undrain mutation with CAS and dry-run support.
type DrainRequest struct {
	Target          string        `json:"target"`
	TTL             time.Duration `json:"ttl,omitempty"`
	Reason          string        `json:"reason,omitempty"`
	ExpectedVersion uint64        `json:"expected_version,omitempty"`
	DryRun          bool          `json:"dry_run,omitempty"`
}

func (m *Manager) validateDrainTarget(target string) error {
	if target == "" {
		return fmt.Errorf("target is required")
	}
	// Accept a configured provider ID (e.g. "llamacpp[yoshi]") OR a canonical "<provider>/<model>"
	// referencing a configured provider (and known model when catalog has completed discovery).
	if _, ok := m.baseCfg.Providers[target]; ok {
		return nil
	}
	ref, err := config.ParseModelRef(target)
	if err != nil {
		return fmt.Errorf("unknown drain target %q: must be a configured provider ID or <provider>/<model>", target)
	}
	if _, ok := m.baseCfg.Providers[ref.Provider]; !ok {
		return fmt.Errorf("unknown provider %q in drain target %q", ref.Provider, target)
	}
	if m.catalog != nil {
		if _, exists := m.catalog.Get(target); !exists {
			if err := m.catalog.VerifyOrDiscoverTarget(context.Background(), target); err != nil {
				return fmt.Errorf("unknown model in drain target %q: %w", target, err)
			}
		}
	}
	return nil
}

// DrainTarget marks a validated provider or model drained with CAS, dry-run, and TTL checks.
func (m *Manager) DrainTarget(target string, ttl time.Duration, reason, actor string) (router.DrainEntry, error) {
	ent, _, err := m.Drain(DrainRequest{Target: target, TTL: ttl, Reason: reason}, actor)
	return ent, err
}

// Drain validates and optionally applies a drain mutation with expected_version and dry_run support.
func (m *Manager) Drain(req DrainRequest, actor string) (router.DrainEntry, StateSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.purgeExpiredOverridesLocked(context.Background())

	if req.ExpectedVersion != 0 && req.ExpectedVersion != m.version {
		return router.DrainEntry{}, StateSnapshot{}, fmt.Errorf("%w: current=%d expected=%d", ErrVersionConflict, m.version, req.ExpectedVersion)
	}
	if req.TTL < 0 {
		return router.DrainEntry{}, StateSnapshot{}, fmt.Errorf("ttl must not be negative (got %s)", req.TTL)
	}
	if err := m.validateDrainTarget(req.Target); err != nil {
		return router.DrainEntry{}, StateSnapshot{}, err
	}

	ttl := req.TTL
	if ttl == 0 && m.baseCfg.ControlPlane.DefaultOverrideTTL.Duration > 0 {
		ttl = m.baseCfg.ControlPlane.DefaultOverrideTTL.Duration
	}

	if req.DryRun {
		preview := router.DrainEntry{
			Target:    req.Target,
			Reason:    req.Reason,
			CreatedAt: m.now(),
		}
		if ttl > 0 {
			preview.ExpiresAt = preview.CreatedAt.Add(ttl)
		}
		m.appendAuditLocked(actor, "drain_target", fmt.Sprintf("target=%s ttl=%s reason=%q (dry-run valid)", req.Target, ttl, req.Reason), true)
		return preview, m.stateLocked(), nil
	}

	ent := m.router.Breaker().Drain(req.Target, ttl, req.Reason)
	m.version++
	m.appendAuditLocked(actor, "drain_target", fmt.Sprintf("target=%s ttl=%s reason=%q", req.Target, ttl, req.Reason), false)
	return ent, m.stateLocked(), nil
}

func (m *Manager) UndrainTarget(target, actor string) bool {
	removed, _, _ := m.Undrain(DrainRequest{Target: target}, actor)
	return removed
}

// Undrain removes a drain entry with optional expected_version CAS and dry_run support.
func (m *Manager) Undrain(req DrainRequest, actor string) (bool, StateSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if req.ExpectedVersion != 0 && req.ExpectedVersion != m.version {
		return false, StateSnapshot{}, fmt.Errorf("%w: current=%d expected=%d", ErrVersionConflict, m.version, req.ExpectedVersion)
	}
	if req.Target == "" {
		return false, StateSnapshot{}, fmt.Errorf("target is required")
	}
	if req.DryRun {
		m.appendAuditLocked(actor, "undrain_target", fmt.Sprintf("target=%s (dry-run)", req.Target), true)
		return false, m.stateLocked(), nil
	}

	removed := m.router.Breaker().Undrain(req.Target)
	if removed {
		m.version++
	}
	m.appendAuditLocked(actor, "undrain_target", fmt.Sprintf("target=%s removed=%v", req.Target, removed), false)
	return removed, m.stateLocked(), nil
}

// UpdateRouteRequest specifies an atomic, validated live mutation to a virtual model route.
// Unset fields preserve any existing override values (patch/merge semantics).
type UpdateRouteRequest struct {
	VirtualModel    string                  `json:"virtual_model"`
	ClassName       string                  `json:"class_name,omitempty"`
	Target          string                  `json:"target,omitempty"`
	Fallbacks       []config.FallbackTarget `json:"fallbacks,omitempty"`
	LocalFallback   *string                 `json:"local_fallback,omitempty"`
	ClearOverride   bool                    `json:"clear_override,omitempty"`
	TTL             string                  `json:"ttl,omitempty"`
	ExpectedVersion uint64                  `json:"expected_version,omitempty"`
	DryRun          bool                    `json:"dry_run,omitempty"`
}

// UpdateRoute validates and optionally applies a live route override with merge semantics,
// catalog target verification/sync, CAS, TTL expiry, and full DAG validation.
func (m *Manager) UpdateRoute(req UpdateRouteRequest, actor string) (StateSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	ctx := context.Background()
	m.purgeExpiredOverridesLocked(ctx)

	if req.ExpectedVersion != 0 && req.ExpectedVersion != m.version {
		return StateSnapshot{}, fmt.Errorf("%w: current=%d expected=%d", ErrVersionConflict, m.version, req.ExpectedVersion)
	}
	if req.VirtualModel == "" {
		return StateSnapshot{}, fmt.Errorf("virtual_model is required")
	}

	var ttl time.Duration
	if req.TTL != "" {
		d, err := time.ParseDuration(req.TTL)
		if err != nil {
			return StateSnapshot{}, fmt.Errorf("invalid ttl %q: %w", req.TTL, err)
		}
		if d < 0 {
			return StateSnapshot{}, fmt.Errorf("ttl must not be negative (got %s)", d)
		}
		ttl = d
	} else if !req.ClearOverride && m.baseCfg.ControlPlane.DefaultOverrideTTL.Duration > 0 {
		ttl = m.baseCfg.ControlPlane.DefaultOverrideTTL.Duration
	}

	if !req.ClearOverride && req.Target == "" && req.Fallbacks == nil && req.LocalFallback == nil {
		return StateSnapshot{}, fmt.Errorf("at least one of target, fallbacks, local_fallback, or clear_override must be provided")
	}

	nextOverrides := cloneOverrides(m.overrides)
	key := req.VirtualModel + "#" + req.ClassName

	if req.ClearOverride {
		delete(nextOverrides, key)
	} else {
		// Merge into any existing override for (virtual_model, class_name) so partial
		// updates (e.g. adjusting fallback weights) preserve prior target/local_fallback overrides.
		ov := nextOverrides[key]
		ov.VirtualModel = req.VirtualModel
		ov.ClassName = req.ClassName
		if req.Target != "" {
			ov.Target = req.Target
		}
		if req.Fallbacks != nil {
			ov.HasFallbacks = true
			ov.Fallbacks = append([]config.FallbackTarget(nil), req.Fallbacks...)
		}
		if req.LocalFallback != nil {
			v := *req.LocalFallback
			ov.LocalFallback = &v
		}
		now := m.now().UTC()
		ov.UpdatedAt = now
		if ttl > 0 {
			ov.ExpiresAt = now.Add(ttl)
		} else if req.TTL != "" {
			// Explicit "0s" clears any previous TTL.
			ov.ExpiresAt = time.Time{}
		}
		nextOverrides[key] = ov
	}

	candidateCfg, err := m.buildEffectiveConfigLocked(nextOverrides)
	if err != nil {
		return StateSnapshot{}, err
	}
	// Run the exact same full static validator (cycle detection, weights==100, local_fallback, depth)!
	if err := config.Validate(candidateCfg); err != nil {
		return StateSnapshot{}, fmt.Errorf("validation failed: %w", err)
	}

	// Verify that any newly referenced real targets exist on their configured providers
	// (so neither dry-run nor live apply can create a route to an untracked/missing model).
	if !req.ClearOverride && m.catalog != nil {
		if err := m.verifyRouteTargetsLocked(ctx, candidateCfg, nextOverrides[key]); err != nil {
			return StateSnapshot{}, fmt.Errorf("catalog target verification failed: %w", err)
		}
	}

	if req.DryRun {
		m.appendAuditLocked(actor, "update_route", fmt.Sprintf("vm=%s class=%s target=%s clear=%v (dry-run valid)", req.VirtualModel, req.ClassName, req.Target, req.ClearOverride), true)
		return m.stateLocked(), nil
	}

	// Sync catalog BEFORE swapping router snapshot so newly referenced models are tracked
	// and healthy before any request sees the updated routing table (zero 503 window).
	if m.catalog != nil {
		m.catalog.SyncConfig(ctx, candidateCfg)
	}
	if err := m.router.SwapConfig(candidateCfg); err != nil {
		return StateSnapshot{}, err
	}

	m.bumpVersionFromRouterLocked()
	m.overrides = nextOverrides
	m.recordHistoryLocked(nextOverrides)
	m.scheduleExpiryLocked()
	m.appendAuditLocked(actor, "update_route", fmt.Sprintf("vm=%s class=%s target=%s fallbacks=%d clear=%v", req.VirtualModel, req.ClassName, req.Target, len(req.Fallbacks), req.ClearOverride), false)
	return m.stateLocked(), nil
}

func (m *Manager) verifyRouteTargetsLocked(ctx context.Context, cfg *config.Config, ov RouteOverride) error {
	check := func(target string) error {
		if target == "" {
			return nil
		}
		ref, err := config.ParseModelRef(target)
		if err != nil {
			return err
		}
		if vp, isVP := cfg.VirtualProviders[ref.Provider]; isVP && vp != nil {
			if _, isVM := vp.Models[ref.Model]; isVM {
				return nil // virtual model already validated by config.Validate
			}
		}
		return m.catalog.VerifyOrDiscoverTarget(ctx, target)
	}
	if err := check(ov.Target); err != nil {
		return err
	}
	if ov.LocalFallback != nil {
		if err := check(*ov.LocalFallback); err != nil {
			return err
		}
	}
	for _, fb := range ov.Fallbacks {
		if err := check(fb.Target); err != nil {
			return err
		}
	}
	return nil
}

// RollbackRequest specifies an explicit rollback or startup-reset mutation with CAS & dry-run.
type RollbackRequest struct {
	ToVersion       uint64 `json:"to_version,omitempty"`
	ResetToStartup  bool   `json:"reset_to_startup,omitempty"`
	ClearDrains     bool   `json:"clear_drains,omitempty"`
	ExpectedVersion uint64 `json:"expected_version,omitempty"`
	DryRun          bool   `json:"dry_run,omitempty"`
}

// Rollback reverts live routing overrides to a prior version or explicitly resets to startup config.
func (m *Manager) Rollback(req RollbackRequest, actor string) (StateSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	ctx := context.Background()
	m.purgeExpiredOverridesLocked(ctx)

	if req.ExpectedVersion != 0 && req.ExpectedVersion != m.version {
		return StateSnapshot{}, fmt.Errorf("%w: current=%d expected=%d", ErrVersionConflict, m.version, req.ExpectedVersion)
	}
	if req.ResetToStartup && req.ToVersion > 0 {
		return StateSnapshot{}, fmt.Errorf("specify either reset_to_startup=true or to_version>0, not both")
	}
	if !req.ResetToStartup && req.ToVersion == 0 {
		return StateSnapshot{}, fmt.Errorf("must specify to_version>0 or reset_to_startup=true")
	}

	var targetOverrides map[string]RouteOverride
	if req.ResetToStartup {
		targetOverrides = make(map[string]RouteOverride)
	} else {
		found := false
		for _, h := range m.history {
			if h.version == req.ToVersion {
				targetOverrides = cloneOverrides(h.overrides)
				found = true
				break
			}
		}
		if !found {
			return StateSnapshot{}, fmt.Errorf("version %d not found in rollback history", req.ToVersion)
		}
	}

	candidateCfg, err := m.buildEffectiveConfigLocked(targetOverrides)
	if err != nil {
		return StateSnapshot{}, err
	}
	if err := config.Validate(candidateCfg); err != nil {
		return StateSnapshot{}, fmt.Errorf("rollback validation failed: %w", err)
	}

	if req.DryRun {
		m.appendAuditLocked(actor, "rollback", fmt.Sprintf("to_version=%d reset=%v clear_drains=%v (dry-run valid)", req.ToVersion, req.ResetToStartup, req.ClearDrains), true)
		return m.stateLocked(), nil
	}

	if m.catalog != nil {
		m.catalog.SyncConfig(ctx, candidateCfg)
	}
	if err := m.router.SwapConfig(candidateCfg); err != nil {
		return StateSnapshot{}, err
	}

	if req.ClearDrains {
		for _, d := range m.router.Breaker().ListDrains() {
			m.router.Breaker().Undrain(d.Target)
		}
	}

	m.bumpVersionFromRouterLocked()
	m.overrides = targetOverrides
	m.recordHistoryLocked(targetOverrides)
	m.scheduleExpiryLocked()
	m.appendAuditLocked(actor, "rollback", fmt.Sprintf("to_version=%d reset=%v clear_drains=%v -> new_version=%d", req.ToVersion, req.ResetToStartup, req.ClearDrains, m.version), false)
	return m.stateLocked(), nil
}

func (m *Manager) bumpVersionFromRouterLocked() {
	rv := m.router.Snapshot().Version
	if rv > m.version {
		m.version = rv
	} else {
		m.version++
	}
}

func (m *Manager) recordHistoryLocked(overrides map[string]RouteOverride) {
	m.history = append(m.history, versionRecord{
		version:   m.version,
		overrides: cloneOverrides(overrides),
	})
	if len(m.history) > maxHistoryEntries {
		m.history = m.history[len(m.history)-maxHistoryEntries:]
	}
}

func (m *Manager) purgeExpiredOverridesLocked(ctx context.Context) {
	now := m.now()
	expired := false
	for k, ov := range m.overrides {
		if !ov.ExpiresAt.IsZero() && !now.Before(ov.ExpiresAt) {
			delete(m.overrides, k)
			expired = true
		}
	}
	if !expired {
		return
	}
	candidateCfg, err := m.buildEffectiveConfigLocked(m.overrides)
	if err != nil {
		return
	}
	if config.Validate(candidateCfg) != nil {
		return
	}
	if m.catalog != nil {
		m.catalog.SyncConfig(ctx, candidateCfg)
	}
	if m.router.SwapConfig(candidateCfg) == nil {
		m.bumpVersionFromRouterLocked()
		m.recordHistoryLocked(m.overrides)
		m.appendAuditLocked("system", "override_expired", fmt.Sprintf("reverted expired route override(s) -> version=%d", m.version), false)
	}
	m.scheduleExpiryLocked()
}

func (m *Manager) scheduleExpiryLocked() {
	if m.expiryTimer != nil {
		m.expiryTimer.Stop()
		m.expiryTimer = nil
	}
	var earliest time.Time
	for _, ov := range m.overrides {
		if !ov.ExpiresAt.IsZero() && (earliest.IsZero() || ov.ExpiresAt.Before(earliest)) {
			earliest = ov.ExpiresAt
		}
	}
	if earliest.IsZero() {
		return
	}
	delay := earliest.Sub(m.now())
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	m.expiryTimer = time.AfterFunc(delay, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.purgeExpiredOverridesLocked(context.Background())
	})
}

func (m *Manager) buildEffectiveConfigLocked(overrides map[string]RouteOverride) (*config.Config, error) {
	cfg := m.baseCfg.Clone()

	for _, ov := range overrides {
		ref, err := config.ParseModelRef(ov.VirtualModel)
		if err != nil {
			return nil, err
		}
		vp, ok := cfg.VirtualProviders[ref.Provider]
		if !ok || vp == nil {
			return nil, fmt.Errorf("%w: virtual provider %q", ErrNotFound, ref.Provider)
		}
		vm, ok := vp.Models[ref.Model]
		if !ok || vm == nil {
			return nil, fmt.Errorf("%w: virtual model %q", ErrNotFound, ov.VirtualModel)
		}

		var targetRoute *config.RouteSpec
		switch {
		case vm.Type == "simple" && ov.ClassName == "":
			targetRoute = vm.Route
		case vm.Type == "complex" && ov.ClassName == "catch_all":
			targetRoute = vm.CatchAll
		case vm.Type == "complex" && ov.ClassName == "classifier":
			targetRoute = vm.Classifier
		case vm.Type == "complex":
			for i := range vm.Classes {
				if vm.Classes[i].Name == ov.ClassName {
					targetRoute = vm.Classes[i].Route
					break
				}
			}
		}
		if targetRoute == nil {
			return nil, fmt.Errorf("%w: %s (class=%q)", ErrNotFound, ov.VirtualModel, ov.ClassName)
		}
		if ov.Target != "" {
			targetRoute.Target = ov.Target
		}
		if ov.HasFallbacks {
			targetRoute.Fallbacks = append([]config.FallbackTarget(nil), ov.Fallbacks...)
		}
		if ov.LocalFallback != nil {
			targetRoute.LocalFallback = *ov.LocalFallback
		}
	}

	return cfg, nil
}

func (m *Manager) stateLocked() StateSnapshot {
	ov := make([]RouteOverride, 0, len(m.overrides))
	for _, o := range m.overrides {
		ov = append(ov, o)
	}
	sessions := 0
	if m.router.Sessions() != nil {
		sessions = m.router.Sessions().Len()
	}
	return StateSnapshot{
		Version:        m.version,
		ActiveSessions: sessions,
		Drains:         m.router.Breaker().ListDrains(),
		Breakers:       m.router.Breaker().Snapshot(),
		Overrides:      ov,
	}
}

func (m *Manager) appendAuditLocked(actor, action, detail string, dryRun bool) {
	if actor == "" {
		actor = "admin"
	}
	entry := AuditEntry{
		Timestamp: m.now().UTC(),
		Version:   m.version,
		Actor:     actor,
		Action:    action,
		Detail:    detail,
		DryRun:    dryRun,
	}
	m.audit = append(m.audit, entry)
	if len(m.audit) > maxAuditEntries {
		m.audit = m.audit[len(m.audit)-maxAuditEntries:]
	}
	if m.logger != nil {
		m.logger.Info("control_audit",
			"version", entry.Version,
			"actor", entry.Actor,
			"action", entry.Action,
			"detail", entry.Detail,
			"dry_run", entry.DryRun,
		)
	}
}

func cloneOverrides(in map[string]RouteOverride) map[string]RouteOverride {
	out := make(map[string]RouteOverride, len(in))
	for k, v := range in {
		if v.Fallbacks != nil {
			v.Fallbacks = append([]config.FallbackTarget(nil), v.Fallbacks...)
		}
		if v.LocalFallback != nil {
			lf := *v.LocalFallback
			v.LocalFallback = &lf
		}
		out[k] = v
	}
	return out
}
