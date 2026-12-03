package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

var (
	ErrVersionConflict = errors.New("version conflict (stale expected_version)")
	ErrNotFound        = errors.New("virtual model or class not found")
)

// RouteOverride describes a live in-memory override for a simple virtual model route
// or a complex virtual model's class/catch_all/classifier route.
type RouteOverride struct {
	VirtualModel string                  `json:"virtual_model"`
	ClassName    string                  `json:"class_name,omitempty"` // "" for simple model; class name, "catch_all", or "classifier" for complex
	Target       string                  `json:"target,omitempty"`
	Fallbacks    []config.FallbackTarget `json:"fallbacks,omitempty"`
	UpdatedAt    time.Time               `json:"updated_at"`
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

	version   uint64
	overrides map[string]RouteOverride // key: vmID + "#" + className
	history   []versionRecord
	audit     []AuditEntry
}

func NewManager(baseCfg *config.Config, rt *router.Router, cat *catalog.Catalog, tel *telemetry.Collector) (*Manager, error) {
	cloned, err := deepCloneConfig(baseCfg)
	if err != nil {
		return nil, fmt.Errorf("clone base config: %w", err)
	}
	v := rt.Snapshot().Version
	return &Manager{
		baseCfg:   cloned,
		router:    rt,
		catalog:   cat,
		telemetry: tel,
		version:   v,
		overrides: make(map[string]RouteOverride),
		history: []versionRecord{
			{version: v, overrides: make(map[string]RouteOverride)},
		},
	}, nil
}

func (m *Manager) State() StateSnapshot {
	m.mu.Lock()
	ver := m.version
	ov := make([]RouteOverride, 0, len(m.overrides))
	for _, o := range m.overrides {
		ov = append(ov, o)
	}
	m.mu.Unlock()

	sessions := 0
	if m.router.Sessions() != nil {
		sessions = m.router.Sessions().Len()
	}

	return StateSnapshot{
		Version:        ver,
		ActiveSessions: sessions,
		Drains:         m.router.Breaker().ListDrains(),
		Breakers:       m.router.Breaker().Snapshot(),
		Overrides:      ov,
	}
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

func (m *Manager) DrainTarget(target string, ttl time.Duration, reason, actor string) (router.DrainEntry, error) {
	if target == "" {
		return router.DrainEntry{}, fmt.Errorf("target is required")
	}
	if ttl == 0 && m.baseCfg.ControlPlane.DefaultOverrideTTL.Duration > 0 {
		ttl = m.baseCfg.ControlPlane.DefaultOverrideTTL.Duration
	}
	ent := m.router.Breaker().Drain(target, ttl, reason)
	m.mu.Lock()
	m.appendAuditLocked(actor, "drain_target", fmt.Sprintf("target=%s ttl=%s reason=%q", target, ttl, reason), false)
	m.mu.Unlock()
	return ent, nil
}

func (m *Manager) UndrainTarget(target, actor string) bool {
	removed := m.router.Breaker().Undrain(target)
	m.mu.Lock()
	m.appendAuditLocked(actor, "undrain_target", fmt.Sprintf("target=%s removed=%v", target, removed), false)
	m.mu.Unlock()
	return removed
}

// UpdateRouteRequest specifies an atomic, validated live mutation to a virtual model route.
type UpdateRouteRequest struct {
	VirtualModel    string                  `json:"virtual_model"`
	ClassName       string                  `json:"class_name,omitempty"`
	Target          string                  `json:"target,omitempty"`
	Fallbacks       []config.FallbackTarget `json:"fallbacks,omitempty"`
	ExpectedVersion uint64                  `json:"expected_version,omitempty"`
	DryRun          bool                    `json:"dry_run,omitempty"`
}

// UpdateRoute validates and optionally applies a live route override with CAS and full DAG validation.
func (m *Manager) UpdateRoute(req UpdateRouteRequest, actor string) (StateSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if req.ExpectedVersion != 0 && req.ExpectedVersion != m.version {
		return StateSnapshot{}, fmt.Errorf("%w: current=%d expected=%d", ErrVersionConflict, m.version, req.ExpectedVersion)
	}
	if req.VirtualModel == "" {
		return StateSnapshot{}, fmt.Errorf("virtual_model is required")
	}
	if req.Target == "" && len(req.Fallbacks) == 0 {
		return StateSnapshot{}, fmt.Errorf("at least one of target or fallbacks must be provided")
	}

	nextOverrides := cloneOverrides(m.overrides)
	key := req.VirtualModel + "#" + req.ClassName
	nextOverrides[key] = RouteOverride{
		VirtualModel: req.VirtualModel,
		ClassName:    req.ClassName,
		Target:       req.Target,
		Fallbacks:    append([]config.FallbackTarget(nil), req.Fallbacks...),
		UpdatedAt:    time.Now().UTC(),
	}

	candidateCfg, err := m.buildEffectiveConfigLocked(nextOverrides)
	if err != nil {
		return StateSnapshot{}, err
	}
	// Run the exact same full static validator (cycle detection, weights==100, local_fallback, depth)!
	if err := config.Validate(candidateCfg); err != nil {
		return StateSnapshot{}, fmt.Errorf("validation failed: %w", err)
	}

	if req.DryRun {
		m.appendAuditLocked(actor, "update_route", fmt.Sprintf("vm=%s class=%s target=%s (dry-run valid)", req.VirtualModel, req.ClassName, req.Target), true)
		return m.stateLocked(), nil
	}

	if err := m.router.SwapConfig(candidateCfg); err != nil {
		return StateSnapshot{}, err
	}

	m.version = m.router.Snapshot().Version
	m.overrides = nextOverrides
	m.history = append(m.history, versionRecord{
		version:   m.version,
		overrides: cloneOverrides(nextOverrides),
	})
	if len(m.history) > 50 {
		m.history = m.history[len(m.history)-50:]
	}
	m.appendAuditLocked(actor, "update_route", fmt.Sprintf("vm=%s class=%s target=%s fallbacks=%d", req.VirtualModel, req.ClassName, req.Target, len(req.Fallbacks)), false)
	return m.stateLocked(), nil
}

// Rollback reverts live routing overrides to a prior version (or 0 to reset to startup base config).
func (m *Manager) Rollback(toVersion uint64, clearDrains bool, actor string) (StateSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var targetOverrides map[string]RouteOverride
	if toVersion == 0 {
		targetOverrides = make(map[string]RouteOverride)
	} else {
		found := false
		for _, h := range m.history {
			if h.version == toVersion {
				targetOverrides = cloneOverrides(h.overrides)
				found = true
				break
			}
		}
		if !found {
			return StateSnapshot{}, fmt.Errorf("version %d not found in rollback history", toVersion)
		}
	}

	candidateCfg, err := m.buildEffectiveConfigLocked(targetOverrides)
	if err != nil {
		return StateSnapshot{}, err
	}
	if err := m.router.SwapConfig(candidateCfg); err != nil {
		return StateSnapshot{}, err
	}

	if clearDrains {
		for _, d := range m.router.Breaker().ListDrains() {
			m.router.Breaker().Undrain(d.Target)
		}
	}

	m.version = m.router.Snapshot().Version
	m.overrides = targetOverrides
	m.history = append(m.history, versionRecord{
		version:   m.version,
		overrides: cloneOverrides(targetOverrides),
	})
	m.appendAuditLocked(actor, "rollback", fmt.Sprintf("to_version=%d clear_drains=%v -> new_version=%d", toVersion, clearDrains, m.version), false)
	return m.stateLocked(), nil
}

func (m *Manager) buildEffectiveConfigLocked(overrides map[string]RouteOverride) (*config.Config, error) {
	cfg, err := deepCloneConfig(m.baseCfg)
	if err != nil {
		return nil, err
	}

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
		if ov.Fallbacks != nil {
			targetRoute.Fallbacks = append([]config.FallbackTarget(nil), ov.Fallbacks...)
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
	m.audit = append(m.audit, AuditEntry{
		Timestamp: time.Now().UTC(),
		Version:   m.version,
		Actor:     actor,
		Action:    action,
		Detail:    detail,
		DryRun:    dryRun,
	})
	if len(m.audit) > 500 {
		m.audit = m.audit[len(m.audit)-500:]
	}
}

func cloneOverrides(in map[string]RouteOverride) map[string]RouteOverride {
	out := make(map[string]RouteOverride, len(in))
	for k, v := range in {
		v.Fallbacks = append([]config.FallbackTarget(nil), v.Fallbacks...)
		out[k] = v
	}
	return out
}

func deepCloneConfig(cfg *config.Config) (*config.Config, error) {
	b, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	var out config.Config
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
