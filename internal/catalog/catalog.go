package catalog

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gobwas/glob"
	"github.com/mwpastore/marv/internal/config"
)

type HealthStatus string

const (
	StatusUnknown     HealthStatus = "unknown"
	StatusHealthy     HealthStatus = "healthy"
	StatusUnhealthy   HealthStatus = "unhealthy"
	StatusRateLimited HealthStatus = "rate_limited"
	StatusAmbiguous   HealthStatus = "ambiguous"
)

const (
	// MaxRetryAfterBackoff caps upstream Retry-After headers so a buggy or hostile
	// upstream cannot bench a model or probe indefinitely.
	MaxRetryAfterBackoff    = 5 * time.Minute
	defaultRateLimitBackoff = 15 * time.Second
	defaultTransientBackoff = 15 * time.Second
	maxTransientBackoff     = 60 * time.Second
	defaultKeyQuarantine    = 5 * time.Minute
	maxModelPages           = 50
)

// ModelEntry represents the live discovered/configured state of a real or virtual model.
type ModelEntry struct {
	ID           string               `json:"id"`                   // Canonical `<provider>/<model>`
	Provider     string               `json:"provider"`             // Real or virtual provider ID
	UpstreamID   string               `json:"upstream_id"`          // Raw upstream model ID (may differ when aliased)
	VariantOf    string               `json:"variant_of,omitempty"` // Canonical ID of this model's base, when it is a serving-tier variant (`base:tier`, e.g. OpenRouter's `:free`). Serialized unprefixed like the rest of ModelEntry; proxy.modelObject renames it to marv_variant_of for /v1/models.
	Local        bool                 `json:"local"`
	Virtual      bool                 `json:"virtual"`
	Exposed      bool                 `json:"exposed"` // Visible in downstream /v1/models
	Status       HealthStatus         `json:"status"`
	StatusReason string               `json:"status_reason,omitempty"`
	Capabilities *config.Capabilities `json:"capabilities,omitempty"`
	LastChecked  time.Time            `json:"last_checked,omitempty"`

	// CapSources records which layer set each known capability field (see
	// resolveCaps). Operator-facing only: never serialize it to clients.
	CapSources config.CapabilityProvenance `json:"capability_sources,omitempty"`

	// CapabilitiesFrom is the canonical `<provider>/<model>` target from which a
	// virtual model inherits capabilities (empty for real models). Operator-facing
	// only: never serialize it to /v1/models clients.
	CapabilitiesFrom string `json:"capabilities_from,omitempty"`
}

// SlotStats captures live slot utilization for local servers (e.g. llama.cpp /slots).
type SlotStats struct {
	Total     int
	Busy      int
	UpdatedAt time.Time
}

func (s SlotStats) Utilization() float64 {
	if s.Total <= 0 {
		return 0
	}
	return float64(s.Busy) / float64(s.Total)
}

// QueueStats captures live request queue depth for local servers (vLLM or Ollaya /metrics).
type QueueStats struct {
	Waiting   int
	Running   int
	UpdatedAt time.Time
}

type modelRuntimeHealth struct {
	status       HealthStatus
	reason       string
	backoffUntil time.Time
	consecErrors int
}

type providerRuntime struct {
	id               string
	cfg              *config.ProviderConfig
	passthroughGlobs []*glob.Pattern
	// passthroughWildcards is the wildcard-only subset of passthroughGlobs:
	// serving-tier variant exposure inherits ONLY through these, so an exact
	// passthrough enumeration never drags in :suffix siblings.
	passthroughWildcards []*glob.Pattern
	aliases              []compiledAlias
	referencedModels     map[string]struct{} // upstream model names referenced in routes

	mu                sync.RWMutex
	status            HealthStatus
	statusReason      string
	probeBackoffUntil time.Time
	lastChecked       time.Time
	discovered        map[string]*discoveredModel // raw upstream ID -> info
	modelHealth       map[string]*modelRuntimeHealth
	slots             SlotStats
	queue             QueueStats
	hasQueue          bool
	keyIndex          uint64
	keyBackoffUntil   []time.Time
	keyQuarantined    []bool
}

type compiledAlias struct {
	pattern *glob.Pattern
	raw     string
	as      string
}

type discoveredModel struct {
	upstreamID   string
	capabilities *config.Capabilities
}

// Catalog manages model discovery, aliasing, zero-cost health checks, and capability state.
type Catalog struct {
	cfg       atomic.Pointer[config.Config]
	client    *http.Client
	logger    *slog.Logger
	providers map[string]*providerRuntime

	rebuildMu sync.Mutex // serializes rebuildEntries so overlapping polls cannot publish a stale table
	mu        sync.RWMutex
	models    map[string]*ModelEntry // canonical `<provider>/<model>` -> entry
	ready     bool
	capWarned sync.Map // deduplicates warnings when a VM capabilities override exceeds an inherited token limit
}

// New initializes a Catalog from a validated Config.
func New(cfg *config.Config, logger *slog.Logger) (*Catalog, error) {
	if logger == nil {
		logger = slog.Default()
	}
	// The table is compiled in, so a load error is a build defect: fail startup
	// rather than silently treating every model as unknown.
	if _, err := loadEmbeddedCapabilities(); err != nil {
		return nil, err
	}

	httpClient := &http.Client{
		Timeout: cfg.Server.Timeouts.HealthCheck.Duration,
		// Never follow redirects on upstream probes (prevents local -> off-prem redirect leak).
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	cat := &Catalog{
		client:    httpClient,
		logger:    logger,
		providers: make(map[string]*providerRuntime, len(cfg.Providers)),
		models:    make(map[string]*ModelEntry),
	}
	cat.cfg.Store(cfg)

	// Collect all routing-referenced real models per provider (§2.2 auto-enrollment).
	refByProvider := make(map[string]map[string]struct{})
	for _, ref := range cfg.ReferencedRealModels() {
		if refByProvider[ref.Provider] == nil {
			refByProvider[ref.Provider] = make(map[string]struct{})
		}
		refByProvider[ref.Provider][ref.Model] = struct{}{}
	}

	for id, pCfg := range cfg.Providers {
		pr := &providerRuntime{
			id:               id,
			cfg:              pCfg,
			referencedModels: refByProvider[id],
			status:           StatusUnknown,
			discovered:       make(map[string]*discoveredModel),
			modelHealth:      make(map[string]*modelRuntimeHealth),
			keyBackoffUntil:  make([]time.Time, len(pCfg.Keys)),
			keyQuarantined:   make([]bool, len(pCfg.Keys)),
		}
		for _, pat := range pCfg.Passthrough {
			g, err := glob.Compile(pat)
			if err != nil {
				return nil, fmt.Errorf("provider %q passthrough glob %q: %w", id, pat, err)
			}
			pr.passthroughGlobs = append(pr.passthroughGlobs, g)
			if isGlobPattern(pat) {
				pr.passthroughWildcards = append(pr.passthroughWildcards, g)
			}
		}
		for _, a := range pCfg.Aliases {
			g, err := glob.Compile(a.Match)
			if err != nil {
				return nil, fmt.Errorf("provider %q alias glob %q: %w", id, a.Match, err)
			}
			pr.aliases = append(pr.aliases, compiledAlias{pattern: g, raw: a.Match, as: a.As})
		}
		cat.providers[id] = pr
	}

	cat.rebuildEntries()
	return cat, nil
}

// RefreshAll runs a zero-cost discovery & health-check sweep across all providers concurrently.
func (c *Catalog) RefreshAll(ctx context.Context) {
	var wg sync.WaitGroup
	for _, pr := range c.providers {
		wg.Add(1)
		go func(p *providerRuntime) {
			defer wg.Done()
			c.refreshProvider(ctx, p)
		}(pr)
	}
	wg.Wait()
	c.rebuildEntries()
	c.mu.Lock()
	c.ready = true
	c.mu.Unlock()

	// Queue-depth probes run only after discovery results are published.
	for _, pr := range c.providers {
		wg.Add(1)
		go func(p *providerRuntime) {
			defer wg.Done()
			c.refreshQueue(ctx, p)
		}(pr)
	}
	wg.Wait()
}

// StartPolling launches per-provider background periodic discovery & health checks
// honoring each provider's discover_interval (falling back to defaultInterval or 30s).
func (c *Catalog) StartPolling(ctx context.Context, defaultInterval time.Duration) {
	if defaultInterval <= 0 {
		defaultInterval = 30 * time.Second
	}
	for _, pr := range c.providers {
		interval := pr.cfg.DiscoverInterval.Duration
		if interval <= 0 {
			interval = defaultInterval
		}
		go func(p *providerRuntime, d time.Duration) {
			ticker := time.NewTicker(d)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					c.refreshProvider(ctx, p)
					c.rebuildEntries()
					c.refreshQueue(ctx, p)
				}
			}
		}(pr, interval)
	}
}

// HasProvider reports whether providerID is configured in the catalog.
func (c *Catalog) HasProvider(providerID string) bool {
	_, ok := c.providers[providerID]
	return ok
}

// VerifyOrDiscoverTarget verifies that a canonical `<provider>/<model>` target is
// known on its provider (or triggers a targeted refresh if not yet seen in the
// provider's discovered model set). Returns an error if the provider is unknown or
// healthy discovery confirms the model does not exist on that provider.
func (c *Catalog) VerifyOrDiscoverTarget(ctx context.Context, canonicalID string) error {
	ref, err := config.ParseModelRef(canonicalID)
	if err != nil {
		return err
	}
	pr, ok := c.providers[ref.Provider]
	if !ok {
		return fmt.Errorf("unknown provider %q in target %q", ref.Provider, canonicalID)
	}
	if c.providerKnowsModel(pr, ref.Model) {
		return nil
	}
	// Trigger a single targeted refresh in case the model was newly loaded upstream.
	if ctx == nil {
		ctx = context.Background()
	}
	c.refreshProvider(ctx, pr)
	if c.providerKnowsModel(pr, ref.Model) {
		return nil
	}
	pr.mu.RLock()
	pStatus := pr.status
	pr.mu.RUnlock()
	if pStatus == StatusUnknown {
		// Provider has not completed an initial discovery sweep yet; allow optimistically.
		return nil
	}
	return fmt.Errorf("target %q not listed by provider %q /v1/models", canonicalID, ref.Provider)
}

func (c *Catalog) providerKnowsModel(pr *providerRuntime, modelName string) bool {
	pr.mu.RLock()
	defer pr.mu.RUnlock()
	if _, ok := pr.discovered[modelName]; ok {
		return true
	}
	for _, a := range pr.aliases {
		if a.as == modelName {
			for uid := range pr.discovered {
				if a.pattern.Match(uid) {
					return true
				}
			}
		}
	}
	// If provider has never been probed yet (StatusUnknown), don't falsely reject static configs.
	if pr.status == StatusUnknown {
		return true
	}
	return false
}

// SyncConfig updates the catalog's routing-referenced model sets and virtual model
// listings when the control plane swaps live routing configuration. Any provider
// that gains a newly referenced model not yet in its discovered map is refreshed
// before rebuilding entries so the new route never hits a 503 window.
func (c *Catalog) SyncConfig(ctx context.Context, cfg *config.Config) {
	if cfg == nil {
		return
	}
	refByProvider := make(map[string]map[string]struct{})
	for _, ref := range cfg.ReferencedRealModels() {
		if refByProvider[ref.Provider] == nil {
			refByProvider[ref.Provider] = make(map[string]struct{})
		}
		refByProvider[ref.Provider][ref.Model] = struct{}{}
	}

	var toRefresh []*providerRuntime
	for id, pr := range c.providers {
		newRefs := refByProvider[id]
		if newRefs == nil {
			newRefs = make(map[string]struct{})
		}
		pr.mu.Lock()
		needsRefresh := false
		for modelName := range newRefs {
			if _, ok := pr.discovered[modelName]; !ok && pr.status != StatusUnknown {
				needsRefresh = true
			}
		}
		pr.referencedModels = newRefs
		pr.mu.Unlock()
		if needsRefresh {
			toRefresh = append(toRefresh, pr)
		}
	}

	if len(toRefresh) > 0 {
		if ctx == nil {
			ctx = context.Background()
		}
		for _, pr := range toRefresh {
			c.refreshProvider(ctx, pr)
		}
	}

	c.cfg.Store(cfg)
	c.rebuildEntries()
}

// ApplyConfig updates routing-referenced model sets and virtual model listings purely
// in memory (no upstream HTTP probes), safe to invoke inside control-plane critical sections
// after targets have already been verified outside the lock.
func (c *Catalog) ApplyConfig(cfg *config.Config) {
	if cfg == nil {
		return
	}
	refByProvider := make(map[string]map[string]struct{})
	for _, ref := range cfg.ReferencedRealModels() {
		if refByProvider[ref.Provider] == nil {
			refByProvider[ref.Provider] = make(map[string]struct{})
		}
		refByProvider[ref.Provider][ref.Model] = struct{}{}
	}
	for id, pr := range c.providers {
		newRefs := refByProvider[id]
		if newRefs == nil {
			newRefs = make(map[string]struct{})
		}
		pr.mu.Lock()
		pr.referencedModels = newRefs
		pr.mu.Unlock()
	}
	c.cfg.Store(cfg)
	c.rebuildEntries()
}

// Ready reports whether at least one initial discovery/health sweep has completed.
func (c *Catalog) Ready() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ready
}

// Get returns a snapshot copy of a canonical `<provider>/<model>` entry if known,
// with any active (non-expired) passive per-model/per-key health overlays applied.
func (c *Catalog) Get(canonicalID string) (*ModelEntry, bool) {
	c.mu.RLock()
	e, ok := c.models[canonicalID]
	if !ok {
		c.mu.RUnlock()
		return nil, false
	}
	cp := *e
	c.mu.RUnlock()

	c.applyPassiveOverlay(&cp, time.Now())
	return &cp, true
}

// IsKnownExposedModel reports whether canonicalID is an exposed real or virtual model
// (used by routing.catch_all so known models are never hijacked by the default catch-all).
func (c *Catalog) IsKnownExposedModel(canonicalID string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.models[canonicalID]
	return ok && e.Exposed
}

// ListExposed returns all downstream-visible models (including unhealthy ones with status).
func (c *Catalog) ListExposed() []*ModelEntry {
	now := time.Now()
	c.mu.RLock()
	out := make([]*ModelEntry, 0, len(c.models))
	for _, e := range c.models {
		if e.Exposed {
			cp := *e
			out = append(out, &cp)
		}
	}
	c.mu.RUnlock()

	for _, e := range out {
		c.applyPassiveOverlay(e, now)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (c *Catalog) applyPassiveOverlay(e *ModelEntry, now time.Time) {
	if e.Virtual {
		return
	}
	pr, ok := c.providers[e.Provider]
	if !ok {
		return
	}
	pr.mu.RLock()
	defer pr.mu.RUnlock()

	// Check if ALL configured keys on this provider are currently quarantined.
	if len(pr.keyQuarantined) > 0 {
		allQuarantined := true
		for i, q := range pr.keyQuarantined {
			if !q || !now.Before(pr.keyBackoffUntil[i]) {
				allQuarantined = false
				break
			}
		}
		if allQuarantined {
			e.Status = StatusUnhealthy
			e.StatusReason = "all provider API keys quarantined after auth/billing error"
			return
		}
	}

	// Overlay model-scoped passive health (e.g. 429, 5xx, transport error).
	if mh, exists := pr.modelHealth[e.UpstreamID]; exists && mh != nil && now.Before(mh.backoffUntil) {
		e.Status = mh.status
		e.StatusReason = mh.reason
	}
}

// ListAll returns snapshot copies of EVERY catalog entry (exposed and not, e.g.
// routing-referenced models that are not exposed downstream) sorted by ID,
// with the same passive health overlays ListExposed applies.
func (c *Catalog) ListAll() []*ModelEntry {
	now := time.Now()
	c.mu.RLock()
	out := make([]*ModelEntry, 0, len(c.models))
	for _, e := range c.models {
		cp := *e
		out = append(out, &cp)
	}
	c.mu.RUnlock()

	for _, e := range out {
		c.applyPassiveOverlay(e, now)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ProviderHealth returns the provider-level health status, reason, and last
// successful/attempted probe time, or ok=false when the provider is unknown.
func (c *Catalog) ProviderHealth(providerID string) (HealthStatus, string, time.Time, bool) {
	pr, ok := c.providers[providerID]
	if !ok {
		return StatusUnknown, "", time.Time{}, false
	}
	pr.mu.RLock()
	defer pr.mu.RUnlock()
	return pr.status, pr.statusReason, pr.lastChecked, true
}

// DiscoveredModelIDs returns the raw upstream model IDs currently listed on a
// provider's /v1/models (sorted), or ok=false when the provider is unknown.
// Model IDs are not secrets; the raw set is needed by read-only inspection
// surfaces that must distinguish "discovered but not surfaced downstream" models.
func (c *Catalog) DiscoveredModelIDs(providerID string) ([]string, bool) {
	pr, ok := c.providers[providerID]
	if !ok {
		return nil, false
	}
	pr.mu.RLock()
	defer pr.mu.RUnlock()
	out := make([]string, 0, len(pr.discovered))
	for uid := range pr.discovered {
		out = append(out, uid)
	}
	sort.Strings(out)
	return out, true
}

// ProviderSlots returns the latest slot utilization for a local provider, if known.
func (c *Catalog) ProviderSlots(providerID string) (SlotStats, bool) {
	pr, ok := c.providers[providerID]
	if !ok {
		return SlotStats{}, false
	}
	pr.mu.RLock()
	defer pr.mu.RUnlock()
	return pr.slots, pr.slots.Total > 0
}

// SetProviderSlotsForTest lets tests seed deterministic slot statistics for a provider.
func (c *Catalog) SetProviderSlotsForTest(providerID string, stats SlotStats) {
	pr, ok := c.providers[providerID]
	if !ok {
		return
	}
	pr.mu.Lock()
	pr.slots = stats
	pr.mu.Unlock()
}

// ProbeTimeout is the per-request timeout applied to discovery and metadata probes.
func (c *Catalog) ProbeTimeout() time.Duration {
	return c.client.Timeout
}

// ProviderQueue returns the latest polled queue depth for a provider (vLLM or Ollaya /metrics), if known.
func (c *Catalog) ProviderQueue(providerID string) (QueueStats, bool) {
	pr, ok := c.providers[providerID]
	if !ok {
		return QueueStats{}, false
	}
	pr.mu.RLock()
	defer pr.mu.RUnlock()
	return pr.queue, pr.hasQueue
}

// SetProviderQueueForTest lets tests seed deterministic queue-depth statistics for a provider.
func (c *Catalog) SetProviderQueueForTest(providerID string, stats QueueStats) {
	pr, ok := c.providers[providerID]
	if !ok {
		return
	}
	pr.mu.Lock()
	pr.queue = stats
	pr.hasQueue = true
	pr.mu.Unlock()
}

// SelectKey returns the next healthy upstream API key for a provider (empty string for keyless).
func (c *Catalog) SelectKey(providerID string) string {
	k, _ := c.SelectKeyWithIndex(providerID)
	return k
}

// SelectKeyWithIndex selects the next available upstream API key for a provider,
// skipping keys that are currently in cooldown or quarantined. Returns ("", -1) for keyless providers.
func (c *Catalog) SelectKeyWithIndex(providerID string) (string, int) {
	pr, ok := c.providers[providerID]
	if !ok || len(pr.cfg.Keys) == 0 {
		return "", -1
	}
	n := len(pr.cfg.Keys)
	now := time.Now()

	pr.mu.Lock()
	defer pr.mu.Unlock()

	start := int(pr.keyIndex % uint64(n))
	pr.keyIndex++

	// Prefer the first key not in cooldown/quarantine starting from round-robin cursor.
	for off := 0; off < n; off++ {
		idx := (start + off) % n
		if !now.Before(pr.keyBackoffUntil[idx]) {
			return pr.cfg.Keys[idx], idx
		}
	}

	// All keys are currently backed off: prefer a non-quarantined key with earliest expiry.
	bestIdx := start
	for off := 0; off < n; off++ {
		idx := (start + off) % n
		if pr.keyQuarantined[bestIdx] && !pr.keyQuarantined[idx] {
			bestIdx = idx
			continue
		}
		if pr.keyQuarantined[idx] == pr.keyQuarantined[bestIdx] && pr.keyBackoffUntil[idx].Before(pr.keyBackoffUntil[bestIdx]) {
			bestIdx = idx
		}
	}
	return pr.cfg.Keys[bestIdx], bestIdx
}

// RecordPassiveFailure updates model-scoped and key-scoped health from live traffic signals
// without performing synthetic probes or rebuilding the entire catalog.
func (c *Catalog) RecordPassiveFailure(providerID, upstreamModel string, keyIdx int, statusCode int, retryAfter time.Duration) {
	pr, ok := c.providers[providerID]
	if !ok {
		return
	}
	now := time.Now()

	pr.mu.Lock()
	defer pr.mu.Unlock()

	switch {
	case statusCode == http.StatusTooManyRequests:
		wait := clampRetryAfter(retryAfter, defaultRateLimitBackoff)
		markModel := true
		if keyIdx >= 0 && keyIdx < len(pr.keyBackoffUntil) && len(pr.cfg.Keys) > 1 {
			// Multi-key provider: cool down this specific key and only mark the model
			// rate_limited once every key on the provider is cooled or quarantined.
			pr.keyBackoffUntil[keyIdx] = now.Add(wait)
			allKeysUnavailable := true
			for i := range pr.keyBackoffUntil {
				if !pr.keyQuarantined[i] && !now.Before(pr.keyBackoffUntil[i]) {
					allKeysUnavailable = false
					break
				}
			}
			markModel = allKeysUnavailable
		}
		if markModel && upstreamModel != "" {
			mh := pr.ensureModelHealthLocked(upstreamModel)
			mh.status = StatusRateLimited
			mh.backoffUntil = now.Add(wait)
			mh.reason = fmt.Sprintf("429 rate limited until %s", mh.backoffUntil.Format(time.RFC3339))
		}

	case statusCode == http.StatusUnauthorized || statusCode == http.StatusPaymentRequired:
		// Quarantine the credential on 401/402 only; 403 is often request- or
		// moderation-scoped and must not take down a single-key provider for all callers.
		if keyIdx >= 0 && keyIdx < len(pr.keyBackoffUntil) {
			pr.keyQuarantined[keyIdx] = true
			pr.keyBackoffUntil[keyIdx] = now.Add(defaultKeyQuarantine)
		} else if upstreamModel != "" {
			mh := pr.ensureModelHealthLocked(upstreamModel)
			mh.status = StatusUnhealthy
			mh.backoffUntil = now.Add(defaultKeyQuarantine)
			mh.reason = fmt.Sprintf("auth/billing error HTTP %d", statusCode)
		}

	case statusCode == http.StatusRequestTimeout || statusCode == 529 || (statusCode >= 500 && statusCode <= 599):
		if upstreamModel != "" {
			mh := pr.ensureModelHealthLocked(upstreamModel)
			mh.consecErrors++
			// Trip immediately on 529 (overloaded) or after 2 consecutive 5xx/408 errors.
			if statusCode == 529 || mh.consecErrors >= 2 {
				wait := defaultTransientBackoff * time.Duration(mh.consecErrors)
				if wait > maxTransientBackoff {
					wait = maxTransientBackoff
				}
				mh.status = StatusUnhealthy
				mh.backoffUntil = now.Add(wait)
				mh.reason = fmt.Sprintf("upstream HTTP %d (%d consecutive errors)", statusCode, mh.consecErrors)
			}
		}
	}
}

// RecordTransportError feeds live connection/DNS/timeout errors into per-model passive health.
func (c *Catalog) RecordTransportError(providerID, upstreamModel string, keyIdx int, err error) {
	pr, ok := c.providers[providerID]
	if !ok || upstreamModel == "" {
		return
	}
	now := time.Now()
	pr.mu.Lock()
	defer pr.mu.Unlock()

	mh := pr.ensureModelHealthLocked(upstreamModel)
	mh.consecErrors++
	wait := defaultTransientBackoff * time.Duration(mh.consecErrors)
	if wait > maxTransientBackoff {
		wait = maxTransientBackoff
	}
	mh.status = StatusUnhealthy
	mh.backoffUntil = now.Add(wait)
	mh.reason = fmt.Sprintf("transport error (%d consecutive)", mh.consecErrors)
	_ = err
}

// RecordSuccess clears transient passive error/backoff state for a model and key after a 2xx.
func (c *Catalog) RecordSuccess(providerID, upstreamModel string, keyIdx int) {
	pr, ok := c.providers[providerID]
	if !ok {
		return
	}
	pr.mu.Lock()
	defer pr.mu.Unlock()

	if upstreamModel != "" {
		delete(pr.modelHealth, upstreamModel)
	}
	if keyIdx >= 0 && keyIdx < len(pr.keyBackoffUntil) {
		pr.keyBackoffUntil[keyIdx] = time.Time{}
		pr.keyQuarantined[keyIdx] = false
	}
}

func (pr *providerRuntime) ensureModelHealthLocked(upstreamModel string) *modelRuntimeHealth {
	mh, ok := pr.modelHealth[upstreamModel]
	if !ok || mh == nil {
		mh = &modelRuntimeHealth{}
		pr.modelHealth[upstreamModel] = mh
	}
	return mh
}

// SetModelHealthForTest lets tests override health & capabilities deterministically.
func (c *Catalog) SetModelHealthForTest(canonicalID string, status HealthStatus, caps *config.Capabilities) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cfg := c.cfg.Load()
	e, ok := c.models[canonicalID]
	if !ok {
		ref, err := config.ParseModelRef(canonicalID)
		if err != nil {
			return
		}
		isLocal := false
		if cfg != nil {
			if p, ok := cfg.Providers[ref.Provider]; ok && p != nil {
				isLocal = p.Local
			}
		}
		e = &ModelEntry{
			ID:         canonicalID,
			Provider:   ref.Provider,
			UpstreamID: ref.Model,
			Local:      isLocal,
			Exposed:    true,
		}
		c.models[canonicalID] = e
	}
	e.Status = status
	if cfg != nil {
		if p := cfg.Providers[e.Provider]; p != nil && p.Local && p.Discover {
			e.Exposed = true
		}
	}
	if caps != nil {
		e.Capabilities = caps
		e.CapSources = nil
		if !e.Virtual && cfg != nil {
			c.resolveVirtualEntries(cfg, c.models)
		}
	}
	c.ready = true
}

func (c *Catalog) refreshProvider(ctx context.Context, pr *providerRuntime) {
	now := time.Now()
	pr.mu.RLock()
	if now.Before(pr.probeBackoffUntil) {
		pr.mu.RUnlock()
		return
	}
	pr.mu.RUnlock()

	if pr.cfg.Endpoint.BaseURL == "" {
		pr.mu.Lock()
		pr.status = StatusUnhealthy
		pr.statusReason = "missing base_url"
		pr.lastChecked = now
		pr.mu.Unlock()
		return
	}

	discovered, usedKeyIdx, rateLimitedWait, err := c.fetchAllModels(ctx, pr)
	if rateLimitedWait > 0 {
		wait := clampRetryAfter(rateLimitedWait, 30*time.Second)
		pr.mu.Lock()
		pr.probeBackoffUntil = now.Add(wait)
		pr.lastChecked = now
		if pr.status == StatusUnknown {
			pr.status = StatusRateLimited
		}
		pr.statusReason = fmt.Sprintf("health probe rate-limited (429); backing off %s", wait)
		pr.mu.Unlock()
		return
	}
	if err != nil {
		c.markProbeError(pr, now, err.Error())
		return
	}

	// Optional zero-cost metadata and slot probes for llama.cpp (and compatible forks).
	var slots SlotStats
	if pr.cfg.Endpoint.Engine == config.EngineLlamaCpp {
		if propsCaps, totalSlots := c.probeLlamaProps(ctx, pr); propsCaps != nil {
			for _, dm := range discovered {
				dm.capabilities = dm.capabilities.Merge(propsCaps)
			}
			if totalSlots > 0 {
				slots.Total = totalSlots
				slots.UpdatedAt = now
			}
		}
		if liveSlots, ok := c.probeLlamaSlots(ctx, pr); ok {
			slots = liveSlots
		}
	}
	pr.mu.Lock()
	pr.status = StatusHealthy
	pr.statusReason = ""
	pr.probeBackoffUntil = time.Time{}
	pr.lastChecked = now
	pr.discovered = discovered
	// A successful authenticated /v1/models probe lifts quarantine on the key that succeeded.
	if usedKeyIdx >= 0 && usedKeyIdx < len(pr.keyQuarantined) {
		pr.keyQuarantined[usedKeyIdx] = false
		pr.keyBackoffUntil[usedKeyIdx] = time.Time{}
	}
	if slots.Total > 0 {
		pr.slots = slots
	}
	pr.mu.Unlock()
}

// refreshQueue polls live queue depth for vLLM and Ollaya providers. It runs after the
// provider's discovery result has been published (see StartPolling and RefreshAll), so a
// slow or hanging /metrics never delays a /v1/models status change. It is skipped while
// the provider is unhealthy or backing off from a rate-limited probe.
func (c *Catalog) refreshQueue(ctx context.Context, pr *providerRuntime) {
	parse := queueMetricsParser(pr.cfg.Endpoint.Engine)
	if parse == nil || pr.cfg.Endpoint.BaseURL == "" {
		return
	}
	pr.mu.RLock()
	skip := pr.status != StatusHealthy || time.Now().Before(pr.probeBackoffUntil)
	pr.mu.RUnlock()
	if skip {
		return
	}
	if q, ok := c.probeQueueMetrics(ctx, pr, parse); ok {
		pr.mu.Lock()
		pr.queue = q
		pr.hasQueue = true
		pr.mu.Unlock()
	}
}

// peekKey returns the key inference would use next (skipping keys in backoff) without
// advancing the round-robin cursor, so metadata probes do not skew key rotation.
func (c *Catalog) peekKey(pr *providerRuntime) string {
	n := len(pr.cfg.Keys)
	if n == 0 {
		return ""
	}
	now := time.Now()
	pr.mu.RLock()
	defer pr.mu.RUnlock()
	start := int(pr.keyIndex % uint64(n))
	for off := 0; off < n; off++ {
		idx := (start + off) % n
		if !now.Before(pr.keyBackoffUntil[idx]) {
			return pr.cfg.Keys[idx]
		}
	}
	return pr.cfg.Keys[start]
}

// fetchAllModels queries GET /v1/models (following pagination for Anthropic's
// cursor-based list-models API) without incurring inference tokens or billing.
func (c *Catalog) fetchAllModels(ctx context.Context, pr *providerRuntime) (map[string]*discoveredModel, int, time.Duration, error) {
	all := make(map[string]*discoveredModel)
	afterID := ""
	usedKeyIdx := -1

	for page := 0; page < maxModelPages; page++ {
		primaryDialect := pr.cfg.PrimaryDialect()
		modelsURL := pr.cfg.Endpoint.BaseURL + "/v1/models"
		if primaryDialect == "anthropic" {
			q := url.Values{}
			q.Set("limit", "1000")
			if afterID != "" {
				q.Set("after_id", afterID)
			}
			modelsURL += "?" + q.Encode()
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
		if err != nil {
			return nil, usedKeyIdx, 0, fmt.Errorf("build request: %w", err)
		}
		if key, idx := c.SelectKeyWithIndex(pr.id); key != "" {
			usedKeyIdx = idx
			if primaryDialect == "anthropic" {
				req.Header.Set("x-api-key", key)
				req.Header.Set("anthropic-version", "2023-06-01")
			} else {
				req.Header.Set("Authorization", "Bearer "+key)
			}
		}

		resp, err := c.client.Do(req)
		if err != nil {
			return nil, usedKeyIdx, 0, fmt.Errorf("endpoint unreachable: %w", err)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			wait := ParseRetryAfterHeader(resp.Header)
			if wait <= 0 {
				wait = 30 * time.Second
			}
			resp.Body.Close()
			return nil, usedKeyIdx, wait, nil
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			return nil, usedKeyIdx, 0, fmt.Errorf("/v1/models returned HTTP %d", resp.StatusCode)
		}

		body, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
		resp.Body.Close()
		if err != nil {
			return nil, usedKeyIdx, 0, fmt.Errorf("read /v1/models: %w", err)
		}

		parse := parseModelsResponse
		if primaryDialect == config.DialectTypeSafe {
			parse = parseTypeSafeModelsResponse
		}
		pageModels, hasMore, lastID, err := parse(body)
		if err != nil {
			return nil, usedKeyIdx, 0, fmt.Errorf("parse /v1/models: %w", err)
		}
		for k, v := range pageModels {
			all[k] = v
		}

		if primaryDialect != "anthropic" || !hasMore || lastID == "" || lastID == afterID {
			break
		}
		afterID = lastID
	}

	return all, usedKeyIdx, 0, nil
}

func (c *Catalog) markProbeError(pr *providerRuntime, now time.Time, reason string) {
	pr.mu.Lock()
	pr.status = StatusUnhealthy
	pr.statusReason = reason
	pr.lastChecked = now
	pr.mu.Unlock()
	c.logger.Debug("provider health probe failed", "provider", pr.id, "reason", reason)
}

func (c *Catalog) probeLlamaProps(ctx context.Context, pr *providerRuntime) (*config.Capabilities, int) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pr.cfg.Endpoint.BaseURL+"/props", nil)
	if err != nil {
		return nil, 0
	}
	if key := c.SelectKey(pr.id); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := c.client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return nil, 0
	}
	defer resp.Body.Close()

	var payload struct {
		TotalSlots int `json:"total_slots"`
		Modalities struct {
			Vision *bool `json:"vision"`
		} `json:"modalities"`
		DefaultGenSettings struct {
			NCtx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1*1024*1024)).Decode(&payload); err != nil {
		return nil, 0
	}
	caps := &config.Capabilities{}
	if payload.Modalities.Vision != nil {
		v := *payload.Modalities.Vision
		caps.Vision = &v
	}
	if payload.DefaultGenSettings.NCtx > 0 {
		n := payload.DefaultGenSettings.NCtx
		caps.ContextWindow = &n
		caps.MaxInputTokens = &n
	}
	return caps, payload.TotalSlots
}

func (c *Catalog) probeLlamaSlots(ctx context.Context, pr *providerRuntime) (SlotStats, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pr.cfg.Endpoint.BaseURL+"/slots", nil)
	if err != nil {
		return SlotStats{}, false
	}
	if key := c.SelectKey(pr.id); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := c.client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return SlotStats{}, false
	}
	defer resp.Body.Close()

	var rawSlots []struct {
		IsProcessing bool `json:"is_processing"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1*1024*1024)).Decode(&rawSlots); err != nil {
		return SlotStats{}, false
	}
	busy := 0
	for _, s := range rawSlots {
		if s.IsProcessing {
			busy++
		}
	}
	return SlotStats{Total: len(rawSlots), Busy: busy, UpdatedAt: time.Now()}, len(rawSlots) > 0
}

// queueMetricsParser returns the parser for the engine's Prometheus queue-depth gauges, or
// nil when marv polls no queue depth for the engine.
func queueMetricsParser(engine string) func(body []byte) (waiting int, running int, ok bool) {
	switch engine {
	case config.EngineVLLM:
		return parseVLLMMetrics
	case config.EngineOllaya:
		return parseOllayaMetrics
	default:
		return nil
	}
}

// probeQueueMetrics polls the provider's zero-cost Prometheus /metrics endpoint for live
// queue depth (vLLM `vllm:num_requests_waiting` and `vllm:num_requests_running`; Ollaya
// `ollaya_requests_queued` and `ollaya_requests_in_flight`). Failures are ignored cleanly
// so deployments that do not expose /metrics keep working without degradation.
func (c *Catalog) probeQueueMetrics(ctx context.Context, pr *providerRuntime, parse func([]byte) (int, int, bool)) (QueueStats, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pr.cfg.Endpoint.BaseURL+"/metrics", nil)
	if err != nil {
		return QueueStats{}, false
	}
	if key := c.peekKey(pr); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := c.client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return QueueStats{}, false
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return QueueStats{}, false
	}
	waiting, running, ok := parse(body)
	if !ok {
		return QueueStats{}, false
	}
	return QueueStats{
		Waiting:   waiting,
		Running:   running,
		UpdatedAt: time.Now(),
	}, true
}

// parseVLLMMetrics extracts and sums `vllm:num_requests_waiting` and `vllm:num_requests_running`
// gauges from Prometheus text exposition format.
func parseVLLMMetrics(body []byte) (waiting int, running int, ok bool) {
	var waitingSum, runningSum float64
	scanner := bufio.NewScanner(bytes.NewReader(body))
	// Allow long label sets on Prometheus lines.
	scanner.Buffer(make([]byte, 0, 64*1024), 512*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		name, val, parsed := parsePromSampleLine(line)
		if !parsed || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
			continue
		}
		switch name {
		case "vllm:num_requests_waiting", "vllm_num_requests_waiting":
			waitingSum += val
			ok = true
		case "vllm:num_requests_running", "vllm_num_requests_running":
			runningSum += val
		}
	}
	if !ok {
		return 0, 0, false
	}
	return int(math.Round(waitingSum)), int(math.Round(runningSum)), true
}

// parseOllayaMetrics extracts queue depth from Ollaya's Prometheus text exposition.
// `ollaya_requests_queued{model}` counts the requests waiting (for a load, a slot or the
// forward pass ahead of them) and `ollaya_requests_in_flight{model}` counts waiting plus
// running, so running is the difference. Both are summed over models. Ollaya emits a
// model's samples only once the model has been requested, so on an idle server the
// family's `# TYPE` line is the only sign of it and reads as an empty queue.
func parseOllayaMetrics(body []byte) (waiting int, running int, ok bool) {
	var queuedSum, inFlightSum float64
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), 512*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if line[0] == '#' {
			if f := strings.Fields(line); len(f) >= 3 && f[1] == "TYPE" && f[2] == "ollaya_requests_queued" {
				ok = true
			}
			continue
		}
		name, val, parsed := parsePromSampleLine(line)
		if !parsed || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
			continue
		}
		switch name {
		case "ollaya_requests_queued":
			queuedSum += val
			ok = true
		case "ollaya_requests_in_flight":
			inFlightSum += val
		}
	}
	if !ok {
		return 0, 0, false
	}
	return int(math.Round(queuedSum)), int(math.Round(math.Max(inFlightSum-queuedSum, 0))), true
}

func parsePromSampleLine(line string) (name string, val float64, ok bool) {
	// Format: metric_name[{label="val",...}] <value> [timestamp]
	i := 0
	for i < len(line) && line[i] != '{' && line[i] != ' ' && line[i] != '\t' {
		i++
	}
	if i == 0 || i >= len(line) {
		return "", 0, false
	}
	name = line[:i]
	rest := line[i:]
	if rest[0] == '{' {
		// Scan to matching '}' respecting quoted label values and escapes.
		inQuote := false
		escaped := false
		closeIdx := -1
		for j := 1; j < len(rest); j++ {
			ch := rest[j]
			if inQuote {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
				} else if ch == '"' {
					inQuote = false
				}
				continue
			}
			if ch == '"' {
				inQuote = true
			} else if ch == '}' {
				closeIdx = j
				break
			}
		}
		if closeIdx < 0 {
			return "", 0, false
		}
		rest = rest[closeIdx+1:]
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", 0, false
	}
	f, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return "", 0, false
	}
	return name, f, true
}

func parseModelsResponse(body []byte) (models map[string]*discoveredModel, hasMore bool, lastID string, err error) {
	if looksLikeOpenRouterModelsList(body) {
		return parseOpenRouterModelsResponse(body)
	}
	var envelope struct {
		Data []struct {
			ID          string `json:"id"`
			MaxModelLen int    `json:"max_model_len"` // vLLM field
			// Anthropic Models API fields (issue #34); absent on other
			// openai-dialect servers, where the mapping below stays inert.
			MaxInputTokens *int                        `json:"max_input_tokens"`
			MaxTokens      *int                        `json:"max_tokens"`
			Capabilities   *anthropicModelCapabilities `json:"capabilities"`
		} `json:"data"`
		HasMore bool   `json:"has_more"`
		LastID  string `json:"last_id"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, false, "", err
	}
	out := make(map[string]*discoveredModel, len(envelope.Data))
	for _, item := range envelope.Data {
		if item.ID == "" {
			continue
		}
		caps := anthropicVLLMCaps(item.MaxModelLen, item.MaxInputTokens, item.MaxTokens, item.Capabilities)
		out[item.ID] = &discoveredModel{
			upstreamID:   item.ID,
			capabilities: caps,
		}
		lastID = item.ID
	}
	if envelope.LastID != "" {
		lastID = envelope.LastID
	}
	return out, envelope.HasMore, lastID, nil
}

// anthropicVLLMCaps maps one /v1/models entry from either shape into
// capabilities, leaving fields nil wherever the response does not state them:
//
//   - vLLM max_model_len -> ContextWindow + MaxInputTokens (a local server's
//     served window IS its input maximum);
//   - Anthropic max_input_tokens -> ContextWindow + MaxInputTokens (the API
//     defines it as "maximum input context window size"; there is no separate
//     window figure to keep apart);
//   - Anthropic max_tokens -> MaxOutputTokens. This is the synchronous Messages
//     limit; the Batch API publishes a different output limit and marv does not
//     proxy batches (issue #34 note);
//   - Anthropic capabilities.image_input / structured_outputs / thinking
//     .supported -> Vision / StructuredOutputs / Reasoning. Tools is deliberately
//     unmapped: the Models API states no tools capability, so it stays unknown
//     here and comes from the embedded table or config.
func anthropicVLLMCaps(maxModelLen int, anthropicMaxIn, anthropicMaxOut *int, capsObj *anthropicModelCapabilities) *config.Capabilities {
	caps := &config.Capabilities{}
	if n := maxModelLen; n > 0 {
		v := n
		caps.ContextWindow = &v
		caps.MaxInputTokens = &v
	} else if anthropicMaxIn != nil && *anthropicMaxIn > 0 {
		v := *anthropicMaxIn
		caps.ContextWindow = &v
		caps.MaxInputTokens = &v
	}
	if anthropicMaxOut != nil && *anthropicMaxOut > 0 {
		v := *anthropicMaxOut
		caps.MaxOutputTokens = &v
	}
	if capsObj != nil {
		if capsObj.ImageInput != nil {
			v := capsObj.ImageInput.Supported
			caps.Vision = &v
		}
		if capsObj.StructuredOutputs != nil {
			v := capsObj.StructuredOutputs.Supported
			caps.StructuredOutputs = &v
		}
		if capsObj.Thinking != nil {
			v := capsObj.Thinking.Supported
			caps.Reasoning = &v
		}
		if capsObj.Effort != nil && capsObj.Effort.Supported {
			e := capsObj.Effort
			var candidates []string
			if e.Low != nil && e.Low.Supported {
				candidates = append(candidates, "low")
			}
			if e.Medium != nil && e.Medium.Supported {
				candidates = append(candidates, "medium")
			}
			if e.High != nil && e.High.Supported {
				candidates = append(candidates, "high")
			}
			if e.XHigh != nil && e.XHigh.Supported {
				candidates = append(candidates, "xhigh")
			}
			if e.Max != nil && e.Max.Supported {
				candidates = append(candidates, "max")
			}
			if levels := canonicalThinkingLevels(candidates); len(levels) > 0 {
				caps.ThinkingLevels = levels
			}
		}
	}
	if caps.ContextWindow == nil && caps.MaxInputTokens == nil && caps.MaxOutputTokens == nil &&
		caps.Vision == nil && caps.StructuredOutputs == nil && caps.Reasoning == nil &&
		len(caps.ThinkingLevels) == 0 {
		return nil
	}
	return caps
}

// ParseRetryAfter parses an HTTP Retry-After value (integer seconds or HTTP-date)
// and clamps it to MaxRetryAfterBackoff.
func ParseRetryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	var d time.Duration
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		d = time.Duration(secs) * time.Second
	} else if t, err := http.ParseTime(raw); err == nil {
		if delta := time.Until(t); delta > 0 {
			d = delta
		}
	}
	if d > MaxRetryAfterBackoff {
		return MaxRetryAfterBackoff
	}
	return d
}

// ParseRetryAfterHeader extracts backoff duration from retry-after-ms or Retry-After,
// clamped to MaxRetryAfterBackoff.
func ParseRetryAfterHeader(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	if msRaw := strings.TrimSpace(h.Get("retry-after-ms")); msRaw != "" {
		if ms, err := strconv.Atoi(msRaw); err == nil && ms > 0 {
			d := time.Duration(ms) * time.Millisecond
			if d > MaxRetryAfterBackoff {
				return MaxRetryAfterBackoff
			}
			return d
		}
	}
	return ParseRetryAfter(h.Get("Retry-After"))
}

func clampRetryAfter(d, fallback time.Duration) time.Duration {
	if d <= 0 {
		d = fallback
	}
	if d > MaxRetryAfterBackoff {
		return MaxRetryAfterBackoff
	}
	return d
}

// rebuildEntries synthesizes the canonical model table from provider state, aliases,
// passthrough globs, routing-referenced models, and virtual models.
func (c *Catalog) rebuildEntries() {
	c.rebuildMu.Lock()
	defer c.rebuildMu.Unlock()

	next := make(map[string]*ModelEntry)

	for id, pr := range c.providers {
		pr.mu.RLock()
		pStatus := pr.status
		pReason := pr.statusReason
		pChecked := pr.lastChecked
		discovered := pr.discovered
		refModels := make(map[string]struct{}, len(pr.referencedModels))
		for rm := range pr.referencedModels {
			refModels[rm] = struct{}{}
		}
		pr.mu.RUnlock()

		// Track alias collisions on this provider: aliasName -> matched upstream IDs.
		aliasHits := make(map[string][]*discoveredModel)
		// Precompute per-upstream-ID alias match, wildcard glob hit, and configured
		// exposure. A serving-tier variant ("base:tier", e.g. OpenRouter's
		// "google/gemini-2.5-pro:free") inherits exposure ONLY from a base that a
		// wildcard passthrough glob named: listing a base exactly must not drag in
		// every :suffix sibling upstream publishes (:online add-ons, fail-open
		// tiers like :thinking, different parameter sizes like llama3:70b).
		uidAlias := make(map[string]string, len(discovered))
		uidExposed := make(map[string]bool, len(discovered))
		uidGlobHit := make(map[string]bool, len(discovered))
		// Sort upstream IDs so processing is deterministic.
		upstreamIDs := make([]string, 0, len(discovered))
		for uid := range discovered {
			upstreamIDs = append(upstreamIDs, uid)
		}
		sort.Strings(upstreamIDs)

		for _, uid := range upstreamIDs {
			for _, a := range pr.aliases {
				if a.pattern.Match(uid) {
					uidAlias[uid] = a.as
					break // ordered first-match-wins
				}
			}
			exp := pr.cfg.Local && pr.cfg.Discover && uidAlias[uid] == ""
			if !exp && len(pr.passthroughGlobs) > 0 {
				for _, g := range pr.passthroughGlobs {
					if g.Match(uid) {
						exp = true
						break
					}
				}
			}
			for _, g := range pr.passthroughWildcards {
				if g.Match(uid) {
					uidGlobHit[uid] = true
					break
				}
			}
			uidExposed[uid] = exp
		}

		// Resolve variant exposure parent-by-parent over the sorted IDs: a stacked
		// "a:free:online" sees its parent "a:free" already resolved (every prefix
		// sorts before its extensions). Inheritance steps one level up at a time and
		// requires the parent to be wildcard-glob-exposed itself, so an intermediate
		// that is aliased, missing, or only exactly-passthroughed stops the chain —
		// it never jumps past one to a wildcard-hit root.
		variantExposed := make(map[string]bool, len(uidExposed))
		for uid, exp := range uidExposed {
			variantExposed[uid] = exp
		}
		globExposed := make(map[string]bool, len(uidGlobHit))
		for uid := range uidGlobHit {
			if uidExposed[uid] {
				globExposed[uid] = true
			}
		}
		for _, uid := range upstreamIDs {
			if variantExposed[uid] || uidAlias[uid] != "" {
				continue
			}
			parent, ok := splitVariantSuffix(uid)
			if !ok {
				continue
			}
			if _, exists := discovered[parent]; exists && globExposed[parent] {
				variantExposed[uid] = true
				globExposed[uid] = true
			}
		}

		for _, uid := range upstreamIDs {
			dm := discovered[uid]
			matchedAlias := uidAlias[uid]
			if matchedAlias != "" {
				aliasHits[matchedAlias] = append(aliasHits[matchedAlias], dm)
			}

			// Determine if raw upstream model should be exposed downstream
			// (including variant exposure inherited from a glob-named base above).
			exposed := variantExposed[uid]
			_, referenced := refModels[uid]
			if exposed || referenced {
				caps, capSrc := resolveCaps(pr.cfg, uid, uid, dm.capabilities)
				canon := id + "/" + uid
				next[canon] = &ModelEntry{
					ID:           canon,
					Provider:     id,
					UpstreamID:   uid,
					Local:        pr.cfg.Local,
					Exposed:      exposed,
					Status:       pStatus,
					StatusReason: pReason,
					Capabilities: caps,
					CapSources:   capSrc,
					LastChecked:  pChecked,
				}
			}
		}

		// Register aliased models (detecting collisions loudly).
		// Exposure is strictly determined by config (local+discover or passthrough glob),
		// never flipping with upstream availability or leaking unpassed referenced models (§2.2).
		for _, a := range pr.aliases {
			hits := aliasHits[a.as]
			canon := id + "/" + a.as
			exposed := pr.cfg.Local && pr.cfg.Discover
			if !exposed {
				for _, g := range pr.passthroughGlobs {
					if g.Match(a.as) {
						exposed = true
						break
					}
				}
			}

			switch len(hits) {
			case 0:
				caps, capSrc := resolveCaps(pr.cfg, a.as, "", nil)
				status := StatusUnhealthy
				reason := fmt.Sprintf("no upstream model matched alias %q", a.raw)
				if pStatus == StatusUnknown {
					status = StatusUnknown
					reason = "pending initial discovery"
				} else if pStatus == StatusUnhealthy || pStatus == StatusRateLimited {
					status = pStatus
					reason = pReason
				}
				next[canon] = &ModelEntry{
					ID:           canon,
					Provider:     id,
					UpstreamID:   a.as,
					Local:        pr.cfg.Local,
					Exposed:      exposed,
					Status:       status,
					StatusReason: reason,
					Capabilities: caps,
					CapSources:   capSrc,
					LastChecked:  pChecked,
				}
			case 1:
				dm := hits[0]
				caps, capSrc := resolveCaps(pr.cfg, a.as, dm.upstreamID, dm.capabilities)
				next[canon] = &ModelEntry{
					ID:           canon,
					Provider:     id,
					UpstreamID:   dm.upstreamID,
					Local:        pr.cfg.Local,
					Exposed:      exposed,
					Status:       pStatus,
					StatusReason: pReason,
					Capabilities: caps,
					CapSources:   capSrc,
					LastChecked:  pChecked,
				}
			default:
				names := make([]string, len(hits))
				for i, h := range hits {
					names[i] = h.upstreamID
				}
				caps, capSrc := resolveCaps(pr.cfg, a.as, hits[0].upstreamID, hits[0].capabilities)
				next[canon] = &ModelEntry{
					ID:           canon,
					Provider:     id,
					UpstreamID:   hits[0].upstreamID,
					Local:        pr.cfg.Local,
					Exposed:      exposed,
					Status:       StatusAmbiguous,
					StatusReason: fmt.Sprintf("alias %q collided across multiple models: %s", a.raw, strings.Join(names, ", ")),
					Capabilities: caps,
					CapSources:   capSrc,
					LastChecked:  pChecked,
				}
			}
		}

		// Ensure all exact passthrough entries & routing-referenced models appear even if
		// currently absent from /v1/models or provider is failing (§2.2: stay listed with status).
		ensureTracked := func(modelName string, exposed bool) {
			canon := id + "/" + modelName
			if _, exists := next[canon]; exists {
				if exposed {
					next[canon].Exposed = true
				}
				return
			}
			status := pStatus
			reason := pReason
			if pStatus == StatusHealthy {
				status = StatusUnhealthy
				reason = fmt.Sprintf("model %q not listed in provider /v1/models", modelName)
			}
			caps, capSrc := resolveCaps(pr.cfg, modelName, modelName, nil)
			next[canon] = &ModelEntry{
				ID:           canon,
				Provider:     id,
				UpstreamID:   modelName,
				Local:        pr.cfg.Local,
				Exposed:      exposed,
				Status:       status,
				StatusReason: reason,
				Capabilities: caps,
				CapSources:   capSrc,
				LastChecked:  pChecked,
			}
		}

		for _, pat := range pr.cfg.Passthrough {
			if !isGlobPattern(pat) {
				ensureTracked(pat, true)
			}
		}
		for refModel := range refModels {
			ensureTracked(refModel, false)
		}
	}

	// Annotate every entry whose upstream ID names a serving-tier variant
	// ("<model>:<suffix>" with the colon inside the final path segment) whose base
	// is ANOTHER EXPOSED entry, giving /v1/models clients an explicit link back to
	// the base model. Covers discovered, passthrough-listed and routing-referenced
	// IDs uniformly; aliased entries are skipped so a variant behind an alias can
	// never leak its raw upstream ID (§2.1), and a link to an unexposed base would
	// dangle (absent from /v1/models, 404 on GET /v1/models/{id}).
	for canon, e := range next {
		if e.Virtual || e.VariantOf != "" {
			continue
		}
		if canon != e.Provider+"/"+e.UpstreamID {
			continue
		}
		baseUID, ok := splitVariantSuffix(e.UpstreamID)
		if !ok {
			continue
		}
		baseCanon := e.Provider + "/" + baseUID
		if baseCanon == canon {
			continue
		}
		if base, ok := next[baseCanon]; ok && base.Exposed {
			e.VariantOf = baseCanon
		}
	}

	// Register virtual models as exposed entries, inheriting capabilities and
	// provenance from their resolved capabilities target (with any explicit
	// virtual-model capabilities block layered on top).
	if cfg := c.cfg.Load(); cfg != nil {
		c.resolveVirtualEntries(cfg, next)
	}

	c.mu.Lock()
	c.models = next
	c.mu.Unlock()
}

// resolveVirtualEntries populates (or refreshes) virtual model entries in
// models after all real model entries are present. Virtual models form a DAG
// (enforced by config.Validate); a visiting guard prevents infinite recursion
// even on unvalidated configs.
func (c *Catalog) resolveVirtualEntries(cfg *config.Config, models map[string]*ModelEntry) {
	type vmSpec struct {
		provider string
		vm       *config.VirtualModel
	}
	vmByID := make(map[string]vmSpec)
	vmIDs := make([]string, 0)
	for vpName, vp := range cfg.VirtualProviders {
		if vp == nil {
			continue
		}
		for mName, vm := range vp.Models {
			canon := vpName + "/" + mName
			vmByID[canon] = vmSpec{provider: vpName, vm: vm}
			vmIDs = append(vmIDs, canon)
		}
	}
	sort.Strings(vmIDs)

	// Clear existing virtual entries so re-resolution (e.g. after test overrides)
	// recomputes chained virtual models cleanly rather than reading stale entries.
	for _, canon := range vmIDs {
		delete(models, canon)
	}

	visiting := make(map[string]bool, len(vmIDs))
	var resolve func(canon string) *ModelEntry
	resolve = func(canon string) *ModelEntry {
		if existing, ok := models[canon]; ok {
			return existing
		}
		spec, ok := vmByID[canon]
		if !ok {
			return nil
		}
		entry := &ModelEntry{
			ID:       canon,
			Provider: spec.provider,
			Virtual:  true,
			Exposed:  true,
			Status:   StatusHealthy,
		}
		if visiting[canon] {
			return entry
		}
		visiting[canon] = true
		defer delete(visiting, canon)

		var targetEntry *ModelEntry
		targetID := spec.vm.ResolveCapabilitiesTarget()
		if targetID != "" && targetID != canon {
			if te, ok := models[targetID]; ok {
				targetEntry = te
			} else if _, isVM := vmByID[targetID]; isVM {
				targetEntry = resolve(targetID)
			} else {
				// Caps-only real target (not routed, exposed, or aliased): resolve its
				// capabilities from already-discovered metadata + static config/table
				// without auto-enrolling it into health checks or catalog listings.
				targetEntry = c.resolveCapsOnlyRealTarget(targetID)
			}
		}
		if targetEntry != nil {
			entry.CapabilitiesFrom = targetID
		}
		// Warn against the *effective* inherited values (what remains after the
		// embedded-table drop rules), not the raw target capabilities, so a stale
		// table limit that is about to be dropped never triggers a spurious
		// exceed warning.
		var vmCaps *config.Capabilities
		if spec.vm != nil {
			vmCaps = spec.vm.Capabilities
		}
		var inherited *config.Capabilities
		entry.Capabilities, entry.CapSources, inherited = resolveVirtualCaps(targetEntry, spec.vm)
		c.warnVirtualCapOverrides(canon, targetID, inherited, vmCaps)
		models[canon] = entry
		return entry
	}

	for _, canon := range vmIDs {
		resolve(canon)
	}
}

// resolveCapsOnlyRealTarget synthesizes capability metadata for a real
// `<provider>/<model>` referenced only by VirtualModel.CapabilitiesFrom (not
// routed, exposed, or aliased). It reads any already-discovered capabilities on
// the provider plus static config and the embedded table without creating a
// tracked catalog entry, triggering HTTP refreshes, or marking the model
// health-checked.
func (c *Catalog) resolveCapsOnlyRealTarget(canonicalID string) *ModelEntry {
	ref, err := config.ParseModelRef(canonicalID)
	if err != nil {
		return nil
	}
	pr, ok := c.providers[ref.Provider]
	if !ok || pr == nil || pr.cfg == nil {
		return nil
	}
	var discovered *config.Capabilities
	pr.mu.RLock()
	if dm, exists := pr.discovered[ref.Model]; exists && dm != nil {
		discovered = dm.capabilities
	}
	pr.mu.RUnlock()
	caps, prov := resolveCaps(pr.cfg, ref.Model, ref.Model, discovered)
	return &ModelEntry{
		ID:           canonicalID,
		Provider:     ref.Provider,
		UpstreamID:   ref.Model,
		Capabilities: caps,
		CapSources:   prov,
	}
}

// warnVirtualCapOverrides logs at most once per (virtual model, target,
// field) when a virtual model's explicit capabilities override advertises a
// token limit higher than its effective inherited limit. The first observed
// values are logged; later changes to the same field stay quiet, bounding the
// dedupe set even under control-plane churn. Virtual capabilities are advisory
// metadata only, so advertising a wider window than the target supports can
// cause discovery clients to oversize prompts and fail at dispatch.
func (c *Catalog) warnVirtualCapOverrides(vmID, targetID string, inherited, override *config.Capabilities) {
	if c.logger == nil || inherited == nil || override == nil {
		return
	}
	checkLimit := func(field string, over, inh *int) {
		if over == nil || inh == nil || *over <= *inh {
			return
		}
		key := vmID + "|" + targetID + "|" + field
		if _, loaded := c.capWarned.LoadOrStore(key, struct{}{}); !loaded {
			c.logger.Warn("virtual model capabilities override exceeds inherited target limit (advisory only; routing checks concrete targets fail-open)",
				"virtual_model", vmID,
				"inherited_from", targetID,
				"field", field,
				"override", *over,
				"inherited", *inh,
			)
		}
	}
	checkLimit("context_window", override.ContextWindow, inherited.ContextWindow)
	checkLimit("max_input_tokens", override.MaxInputTokens, inherited.MaxInputTokens)
	checkLimit("max_output_tokens", override.MaxOutputTokens, inherited.MaxOutputTokens)
}

// resolveVirtualCaps merges a virtual model's inherited target capabilities with
// its own optional capabilities override. Inherited fields keep their original
// per-field provenance (discovery, embedded_table, provider_default,
// model_config); fields set directly on the virtual model win and are attributed
// to SourceModelConfig. If the override sets any token limit, inherited
// embedded-table token limits are dropped as a set so table limits never mix
// with operator limits. Returns (nil, nil) when no capability field is known.
// The third return value is a deep copy of the effective inherited capabilities
// (after the drop rules, before the override merge) for callers comparing
// override versus inherited values; nil when there was nothing to inherit.
func resolveVirtualCaps(target *ModelEntry, vm *config.VirtualModel) (*config.Capabilities, config.CapabilityProvenance, *config.Capabilities) {
	var base *config.Capabilities
	var prov config.CapabilityProvenance
	if target != nil && target.Capabilities != nil {
		base = target.Capabilities.Merge(nil)
		if len(target.CapSources) > 0 {
			prov = make(config.CapabilityProvenance, len(target.CapSources))
			for k, v := range target.CapSources {
				prov[k] = v
			}
		}
	}

	var override *config.Capabilities
	if vm != nil {
		override = vm.Capabilities
	}

	if base != nil && hasTokenLimit(override) {
		if prov["context_window"].Kind == config.SourceEmbeddedTable {
			base.ContextWindow = nil
			delete(prov, "context_window")
		}
		if prov["max_input_tokens"].Kind == config.SourceEmbeddedTable {
			base.MaxInputTokens = nil
			delete(prov, "max_input_tokens")
		}
		if prov["max_output_tokens"].Kind == config.SourceEmbeddedTable {
			base.MaxOutputTokens = nil
			delete(prov, "max_output_tokens")
		}
		// If the virtual model narrows context_window below an inherited
		// max_input_tokens without also setting max_input_tokens, drop the now-
		// impossible inherited max_input_tokens so /v1/models reflects the
		// narrowed window instead of advertising input > context_window.
		if override.ContextWindow != nil && override.MaxInputTokens == nil && base.MaxInputTokens != nil && *base.MaxInputTokens > *override.ContextWindow {
			base.MaxInputTokens = nil
			delete(prov, "max_input_tokens")
		}
	}

	var inherited *config.Capabilities
	if base != nil {
		inherited = base.Merge(nil)
	}

	if override != nil {
		base, prov = base.MergeTraced(prov, override, config.CapabilitySource{Kind: config.SourceModelConfig})
	}
	if base == nil || len(base.SetFields()) == 0 {
		return nil, nil, nil
	}
	if len(prov) == 0 {
		prov = nil
	}
	return base, prov, inherited
}

// splitVariantSuffix splits uid at the last ':' inside its final path segment,
// reporting the candidate base. It returns ok=false when there is no such colon
// (org-style slashes are never split, and bare model tags like "llama3:8b" without
// a discovered base are ordinary IDs) or when the suffix is ":local-only": marv
// reserves that token as a downstream request modifier stripped before catalog
// lookup, so an upstream literally listing "<base>:local-only" must not become a
// routable variant identity.
func splitVariantSuffix(uid string) (base string, ok bool) {
	slash := strings.LastIndexByte(uid, '/')
	colon := strings.LastIndexByte(uid, ':')
	if colon <= slash || colon == len(uid)-1 {
		return "", false
	}
	base = uid[:colon]
	if base == "" || base+":local-only" == uid {
		return "", false
	}
	return base, true
}

// mergedVariantOverrides layers a model's operator capabilities overrides from
// the outermost variant base down to modelName itself, so a variant entry that
// sets a single field (or is empty) still inherits the guardrails configured on
// its base instead of silently dropping them; inner (more specific) fields win.
// Entries absent or with nil Capabilities contribute nothing. The chain walk
// also covers pre-discovery entries (ensureTracked): the override merge needs
// only config, never discovery state.
func mergedVariantOverrides(pCfg *config.ProviderConfig, modelName string) *config.Capabilities {
	var chain []string
	for cur := modelName; ; {
		chain = append(chain, cur)
		base, ok := splitVariantSuffix(cur)
		if !ok {
			break
		}
		cur = base
	}
	var out *config.Capabilities
	for i := len(chain) - 1; i >= 0; i-- {
		m, ok := pCfg.Models[chain[i]]
		if !ok || m == nil || m.Capabilities == nil {
			continue
		}
		out = out.Merge(m.Capabilities)
	}
	return out
}

// resolveCaps merges a model's capabilities (lowest -> highest): the embedded
// table, provider default_capabilities, runtime discovery, per-model overrides.
//
// The embedded table is looked up by upstreamID only. modelName is the name the
// model is exposed as, which for an alias is an arbitrary operator-chosen label
// (often a familiar model name pointed at a different local model), so it says
// nothing about what the model is; pass "" when the upstream is not known.
//
// The table's token limits are dropped as a set for local providers (the served
// window is a deployment choice, not a property of the weights) and whenever a
// higher layer sets any token limit, so limits from different sources never mix:
// an operator's context_window must not be undercut by the table's max_input_tokens
// or max_output_tokens.
//
// The second result records, per known field, which of those layers set it.
func resolveCaps(pCfg *config.ProviderConfig, modelName, upstreamID string, discovered *config.Capabilities) (*config.Capabilities, config.CapabilityProvenance) {
	var override *config.Capabilities
	if pCfg.Models != nil {
		override = mergedVariantOverrides(pCfg, modelName)
	}

	var embedded *config.Capabilities
	var tableSrc config.CapabilitySource
	if upstreamID != "" && pCfg.UseEmbeddedCapabilities() {
		embedded, tableSrc = lookupEmbeddedCapabilities(upstreamID)
	}
	if embedded != nil && (pCfg.Local || hasTokenLimit(pCfg.DefaultCapabilities) || hasTokenLimit(discovered) || hasTokenLimit(override)) {
		embedded.ContextWindow, embedded.MaxInputTokens, embedded.MaxOutputTokens = nil, nil, nil
	}

	caps, prov := (*config.Capabilities)(nil).MergeTraced(nil, embedded, tableSrc)
	caps, prov = caps.MergeTraced(prov, pCfg.DefaultCapabilities, config.CapabilitySource{Kind: config.SourceProviderDefault})
	caps, prov = caps.MergeTraced(prov, discovered, config.CapabilitySource{Kind: config.SourceDiscovery})
	caps, prov = caps.MergeTraced(prov, override, config.CapabilitySource{Kind: config.SourceModelConfig})
	return caps, prov
}

func hasTokenLimit(c *config.Capabilities) bool {
	return c != nil && (c.ContextWindow != nil || c.MaxInputTokens != nil || c.MaxOutputTokens != nil)
}

func isGlobPattern(s string) bool {
	return strings.ContainsAny(s, "*?[]{}")
}

// RequestCapabilities describes the inferred capability needs of an incoming request.
type RequestCapabilities struct {
	HasImages            bool
	HasTools             bool
	HasStructuredOutput  bool
	EstimatedInputTokens int
	RequestedMaxOutput   int
}
