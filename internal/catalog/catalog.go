package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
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

// ModelEntry represents the live discovered/configured state of a real or virtual model.
type ModelEntry struct {
	ID           string               `json:"id"`            // Canonical `<provider>/<model>`
	Provider     string               `json:"provider"`      // Real or virtual provider ID
	UpstreamID   string               `json:"upstream_id"`   // Raw upstream model ID (may differ when aliased)
	Local        bool                 `json:"local"`
	Virtual      bool                 `json:"virtual"`
	Exposed      bool                 `json:"exposed"`       // Visible in downstream /v1/models
	Status       HealthStatus         `json:"status"`
	StatusReason string               `json:"status_reason,omitempty"`
	Capabilities *config.Capabilities `json:"capabilities,omitempty"`
	LastChecked  time.Time            `json:"last_checked,omitempty"`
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

type providerRuntime struct {
	id               string
	cfg              *config.ProviderConfig
	passthroughGlobs []*glob.Pattern
	aliases          []compiledAlias
	referencedModels map[string]struct{} // upstream model names referenced in routes

	mu           sync.RWMutex
	status       HealthStatus
	statusReason string
	backoffUntil time.Time
	lastChecked  time.Time
	discovered   map[string]*discoveredModel // raw upstream ID -> info
	slots        SlotStats
	keyIndex     uint64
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
	cfg       *config.Config
	client    *http.Client
	logger    *slog.Logger
	providers map[string]*providerRuntime

	mu     sync.RWMutex
	models map[string]*ModelEntry // canonical `<provider>/<model>` -> entry
	ready  bool
}

// New initializes a Catalog from a validated Config.
func New(cfg *config.Config, logger *slog.Logger) (*Catalog, error) {
	if logger == nil {
		logger = slog.Default()
	}

	httpClient := &http.Client{
		Timeout: cfg.Server.Timeouts.HealthCheck.Duration,
		// Never follow redirects on upstream probes (prevents local -> off-prem redirect leak).
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	cat := &Catalog{
		cfg:       cfg,
		client:    httpClient,
		logger:    logger,
		providers: make(map[string]*providerRuntime, len(cfg.Providers)),
		models:    make(map[string]*ModelEntry),
	}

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
		}
		for _, pat := range pCfg.Passthrough {
			g, err := glob.Compile(pat)
			if err != nil {
				return nil, fmt.Errorf("provider %q passthrough glob %q: %w", id, pat, err)
			}
			pr.passthroughGlobs = append(pr.passthroughGlobs, g)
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
}

// StartPolling launches background periodic discovery & health checks until ctx is cancelled.
func (c *Catalog) StartPolling(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.RefreshAll(ctx)
			}
		}
	}()
}

// Ready reports whether at least one initial discovery/health sweep has completed.
func (c *Catalog) Ready() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ready
}

// Get returns a snapshot copy of a canonical `<provider>/<model>` entry if known.
func (c *Catalog) Get(canonicalID string) (*ModelEntry, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.models[canonicalID]
	if !ok {
		return nil, false
	}
	cp := *e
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
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]*ModelEntry, 0, len(c.models))
	for _, e := range c.models {
		if e.Exposed {
			cp := *e
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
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

// SelectKey returns the next upstream API key for a provider (empty string for keyless).
func (c *Catalog) SelectKey(providerID string) string {
	pr, ok := c.providers[providerID]
	if !ok || len(pr.cfg.Keys) == 0 {
		return ""
	}
	pr.mu.Lock()
	idx := pr.keyIndex % uint64(len(pr.cfg.Keys))
	pr.keyIndex++
	pr.mu.Unlock()
	return pr.cfg.Keys[idx]
}

// RecordPassiveFailure updates provider health from live traffic signals without synthetic probes.
func (c *Catalog) RecordPassiveFailure(providerID string, statusCode int, retryAfter time.Duration) {
	pr, ok := c.providers[providerID]
	if !ok {
		return
	}
	pr.mu.Lock()
	now := time.Now()
	switch {
	case statusCode == http.StatusTooManyRequests:
		if retryAfter <= 0 {
			retryAfter = 15 * time.Second
		}
		pr.backoffUntil = now.Add(retryAfter)
		pr.status = StatusRateLimited
		pr.statusReason = fmt.Sprintf("429 rate limited until %s", pr.backoffUntil.Format(time.RFC3339))
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusPaymentRequired || statusCode == http.StatusForbidden:
		pr.status = StatusUnhealthy
		pr.statusReason = fmt.Sprintf("auth/billing error HTTP %d", statusCode)
	}
	pr.mu.Unlock()
	c.rebuildEntries()
}

// SetModelHealthForTest lets tests override health & capabilities deterministically.
func (c *Catalog) SetModelHealthForTest(canonicalID string, status HealthStatus, caps *config.Capabilities) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.models[canonicalID]
	if !ok {
		ref, err := config.ParseModelRef(canonicalID)
		if err != nil {
			return
		}
		isLocal := false
		if p, ok := c.cfg.Providers[ref.Provider]; ok {
			isLocal = p.Local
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
	if caps != nil {
		e.Capabilities = caps
	}
	c.ready = true
}

func (c *Catalog) refreshProvider(ctx context.Context, pr *providerRuntime) {
	now := time.Now()
	pr.mu.RLock()
	if now.Before(pr.backoffUntil) {
		pr.mu.RUnlock()
		return
	}
	pr.mu.RUnlock()

	if pr.cfg.BaseURL == "" {
		pr.mu.Lock()
		pr.status = StatusUnhealthy
		pr.statusReason = "missing base_url"
		pr.lastChecked = now
		pr.mu.Unlock()
		return
	}

	// Zero-cost active probe: GET /v1/models (never synthetic completions).
	modelsURL := pr.cfg.BaseURL + "/v1/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
	if err != nil {
		c.markProbeError(pr, now, fmt.Sprintf("build request: %v", err))
		return
	}
	if key := c.SelectKey(pr.id); key != "" {
		if pr.cfg.Dialect == "anthropic" {
			req.Header.Set("x-api-key", key)
			req.Header.Set("anthropic-version", "2023-06-01")
		} else {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}

	resp, err := c.client.Do(req)
	if err != nil {
		c.markProbeError(pr, now, fmt.Sprintf("endpoint unreachable: %v", err))
		return
	}
	defer resp.Body.Close()

	// Graceful 429 handling: respect Retry-After and do NOT wipe cached discovered models.
	if resp.StatusCode == http.StatusTooManyRequests {
		wait := parseRetryAfter(resp.Header.Get("Retry-After"))
		if wait <= 0 {
			wait = 30 * time.Second
		}
		pr.mu.Lock()
		pr.backoffUntil = now.Add(wait)
		pr.lastChecked = now
		if pr.status == StatusUnknown {
			pr.status = StatusRateLimited
		}
		pr.statusReason = fmt.Sprintf("health probe rate-limited (429); backing off %s", wait)
		pr.mu.Unlock()
		return
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.markProbeError(pr, now, fmt.Sprintf("/v1/models returned HTTP %d", resp.StatusCode))
		return
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		c.markProbeError(pr, now, fmt.Sprintf("read /v1/models: %v", err))
		return
	}

	discovered, err := parseModelsResponse(body)
	if err != nil {
		c.markProbeError(pr, now, fmt.Sprintf("parse /v1/models: %v", err))
		return
	}

	// Optional zero-cost local metadata probes for llama.cpp / strata.
	var slots SlotStats
	if pr.cfg.Local && (pr.cfg.Type == "llamacpp" || pr.cfg.Type == "strata") {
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
	pr.lastChecked = now
	pr.discovered = discovered
	if slots.Total > 0 {
		pr.slots = slots
	}
	pr.mu.Unlock()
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pr.cfg.BaseURL+"/props", nil)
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pr.cfg.BaseURL+"/slots", nil)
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

func parseModelsResponse(body []byte) (map[string]*discoveredModel, error) {
	var envelope struct {
		Data []struct {
			ID          string `json:"id"`
			MaxModelLen int    `json:"max_model_len"` // vLLM field
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, err
	}
	out := make(map[string]*discoveredModel, len(envelope.Data))
	for _, item := range envelope.Data {
		if item.ID == "" {
			continue
		}
		var caps *config.Capabilities
		if item.MaxModelLen > 0 {
			n := item.MaxModelLen
			caps = &config.Capabilities{ContextWindow: &n, MaxInputTokens: &n}
		}
		out[item.ID] = &discoveredModel{
			upstreamID:   item.ID,
			capabilities: caps,
		}
	}
	return out, nil
}

func parseRetryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// rebuildEntries synthesizes the canonical model table from provider state, aliases,
// passthrough globs, routing-referenced models, and virtual models.
func (c *Catalog) rebuildEntries() {
	next := make(map[string]*ModelEntry)

	for id, pr := range c.providers {
		pr.mu.RLock()
		pStatus := pr.status
		pReason := pr.statusReason
		pChecked := pr.lastChecked
		discovered := pr.discovered
		pr.mu.RUnlock()

		// Track alias collisions on this provider: aliasName -> matched upstream IDs.
		aliasHits := make(map[string][]*discoveredModel)
		// Sort upstream IDs so processing is deterministic.
		upstreamIDs := make([]string, 0, len(discovered))
		for uid := range discovered {
			upstreamIDs = append(upstreamIDs, uid)
		}
		sort.Strings(upstreamIDs)

		for _, uid := range upstreamIDs {
			dm := discovered[uid]
			matchedAlias := ""
			for _, a := range pr.aliases {
				if a.pattern.Match(uid) {
					matchedAlias = a.as
					break // ordered first-match-wins
				}
			}
			if matchedAlias != "" {
				aliasHits[matchedAlias] = append(aliasHits[matchedAlias], dm)
			}

			// Determine if raw upstream model should be exposed downstream.
			exposed := pr.cfg.Local && pr.cfg.Discover && matchedAlias == ""
			if !exposed && len(pr.passthroughGlobs) > 0 {
				for _, g := range pr.passthroughGlobs {
					if g.Match(uid) {
						exposed = true
						break
					}
				}
			}
			_, referenced := pr.referencedModels[uid]
			if exposed || referenced {
				caps := resolveCaps(pr.cfg, uid, dm.capabilities)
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
					LastChecked:  pChecked,
				}
			}
		}

		// Register aliased models (detecting collisions loudly).
		for _, a := range pr.aliases {
			hits := aliasHits[a.as]
			canon := id + "/" + a.as
			_, referenced := pr.referencedModels[a.as]
			exposed := pr.cfg.Local && pr.cfg.Discover || referenced

			switch len(hits) {
			case 0:
				// Alias defined but no discovered model matched yet; keep visible with unhealthy status.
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
					Capabilities: resolveCaps(pr.cfg, a.as, nil),
					LastChecked:  pChecked,
				}
			case 1:
				dm := hits[0]
				caps := resolveCaps(pr.cfg, a.as, dm.capabilities)
				next[canon] = &ModelEntry{
					ID:           canon,
					Provider:     id,
					UpstreamID:   dm.upstreamID,
					Local:        pr.cfg.Local,
					Exposed:      true,
					Status:       pStatus,
					StatusReason: pReason,
					Capabilities: caps,
					LastChecked:  pChecked,
				}
			default:
				names := make([]string, len(hits))
				for i, h := range hits {
					names[i] = h.upstreamID
				}
				next[canon] = &ModelEntry{
					ID:           canon,
					Provider:     id,
					UpstreamID:   hits[0].upstreamID,
					Local:        pr.cfg.Local,
					Exposed:      true,
					Status:       StatusAmbiguous,
					StatusReason: fmt.Sprintf("alias %q collided across multiple models: %s", a.raw, strings.Join(names, ", ")),
					Capabilities: resolveCaps(pr.cfg, a.as, hits[0].capabilities),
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
				// Provider responded 200 on /v1/models, but this model wasn't listed!
				status = StatusUnhealthy
				reason = fmt.Sprintf("model %q not listed in provider /v1/models", modelName)
			}
			next[canon] = &ModelEntry{
				ID:           canon,
				Provider:     id,
				UpstreamID:   modelName,
				Local:        pr.cfg.Local,
				Exposed:      exposed,
				Status:       status,
				StatusReason: reason,
				Capabilities: resolveCaps(pr.cfg, modelName, nil),
				LastChecked:  pChecked,
			}
		}

		for _, pat := range pr.cfg.Passthrough {
			if !isGlobPattern(pat) {
				ensureTracked(pat, true)
			}
		}
		for refModel := range pr.referencedModels {
			ensureTracked(refModel, false)
		}
	}

	// Register virtual models as exposed entries.
	for vpName, vp := range c.cfg.VirtualProviders {
		if vp == nil {
			continue
		}
		for mName := range vp.Models {
			canon := vpName + "/" + mName
			next[canon] = &ModelEntry{
				ID:       canon,
				Provider: vpName,
				Virtual:  true,
				Exposed:  true,
				Status:   StatusHealthy,
			}
		}
	}

	c.mu.Lock()
	c.models = next
	c.mu.Unlock()
}

func resolveCaps(pCfg *config.ProviderConfig, modelName string, discovered *config.Capabilities) *config.Capabilities {
	merged := pCfg.DefaultCapabilities.Merge(discovered)
	if pCfg.Models != nil {
		if mCfg, ok := pCfg.Models[modelName]; ok && mCfg != nil && mCfg.Capabilities != nil {
			merged = merged.Merge(mCfg.Capabilities)
		}
	}
	return merged
}

func isGlobPattern(s string) bool {
	return strings.ContainsAny(s, "*?[]{}")
}

// CheckCapabilities evaluates fail-open capability compatibility per spec v0.3:
// returns an error ONLY when a capability or token limit is KNOWN (non-nil) to be insufficient.
func CheckCapabilities(caps *config.Capabilities, reqNeeds RequestCapabilities) error {
	if caps == nil {
		return nil // fail-open when completely unknown
	}
	if reqNeeds.HasImages && caps.Vision != nil && !*caps.Vision {
		return errors.New("model does not support vision")
	}
	if reqNeeds.HasTools && caps.Tools != nil && !*caps.Tools {
		return errors.New("model does not support tool calling")
	}
	if reqNeeds.HasStructuredOutput && caps.StructuredOutputs != nil && !*caps.StructuredOutputs {
		return errors.New("model does not support structured outputs")
	}
	if reqNeeds.EstimatedInputTokens > 0 {
		if caps.MaxInputTokens != nil && reqNeeds.EstimatedInputTokens > *caps.MaxInputTokens {
			return fmt.Errorf("estimated input tokens (%d) exceed max_input_tokens (%d)", reqNeeds.EstimatedInputTokens, *caps.MaxInputTokens)
		}
		if caps.ContextWindow != nil {
			total := reqNeeds.EstimatedInputTokens + reqNeeds.RequestedMaxOutput
			if total > *caps.ContextWindow {
				return fmt.Errorf("estimated total tokens (%d) exceed context_window (%d)", total, *caps.ContextWindow)
			}
		}
	}
	return nil
}

// RequestCapabilities describes the inferred capability needs of an incoming request.
type RequestCapabilities struct {
	HasImages            bool
	HasTools             bool
	HasStructuredOutput  bool
	EstimatedInputTokens int
	RequestedMaxOutput   int
}
