package dashboard

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/gobwas/glob"
	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
)

// buildState assembles the read-only StateView from live components.
// The router snapshot config is the EFFECTIVE config (base config + any live
// control-plane overrides), which is exactly what requests route against.
func (d *Dashboard) buildState() *StateView {
	snap := d.router.Snapshot()
	cfg := snap.Cfg

	version := snap.Version
	activeSessions := 0
	if d.router.Sessions() != nil {
		activeSessions = d.router.Sessions().Len()
	}
	var overrideInfo []OverrideInfo
	overridden := make(map[string]bool)
	if d.control != nil {
		st := d.control.State()
		version = st.Version
		activeSessions = st.ActiveSessions
		for _, o := range st.Overrides {
			overridden[o.VirtualModel+"#"+o.ClassName] = true
			overrideInfo = append(overrideInfo, OverrideInfo{
				VirtualModel: o.VirtualModel,
				ClassName:    o.ClassName,
				Target:       o.Target,
				UpdatedAt:    o.UpdatedAt,
				ExpiresAt:    o.ExpiresAt,
			})
		}
	}

	referenced := make(map[string]struct{})
	for _, ref := range cfg.ReferencedRealModels() {
		referenced[ref.String()] = struct{}{}
	}

	breakers := d.router.Breaker().Snapshot()
	breakersOpen := 0
	for _, b := range breakers {
		if b.State == router.BreakerOpen {
			breakersOpen++
		}
	}
	drains := d.router.Breaker().ListDrains()

	metricsIdx := extractMetrics(d.telemetry)

	pidx := buildProviderIndex(cfg, d.catalog)
	providers := buildProviders(cfg, pidx)
	models := buildModels(cfg, d.catalog, referenced, metricsIdx, pidx)
	virtualModels := buildVirtualModels(cfg, d.catalog, overridden)

	// Capability gaps: real models with unknown (nil) capability attributes.
	var gaps []ModelCapabilityGap
	provTypeByID := make(map[string]string, len(cfg.Providers))
	for id, p := range cfg.Providers {
		provTypeByID[id] = p.Type
	}
	for i := range models {
		m := &models[i]
		if m.Virtual || len(m.MissingAttrs) == 0 {
			continue
		}
		gaps = append(gaps, ModelCapabilityGap{
			ID:           m.ID,
			Provider:     m.Provider,
			ProviderType: provTypeByID[m.Provider],
			MissingAttrs: m.MissingAttrs,
		})
	}

	// Health views (failing entries only; healthy/unknown noise stays in the
	// models tab). Model rows are limited to models marv actually routes or
	// exposes: a provider outage is reported once on the provider row, not
	// duplicated onto every discovered model behind it (which for a gateway
	// provider means hundreds of rows of noise per incident).
	health := HealthView{}
	for _, p := range providers {
		if p.Status != string(catalog.StatusHealthy) {
			health.Providers = append(health.Providers, ProviderHealthView{
				ID: p.ID, Status: p.Status, StatusReason: p.StatusReason, LastChecked: p.LastChecked,
			})
		}
	}
	for i := range models {
		m := &models[i]
		if !m.Visible || !statusIsFailing(m.Status) {
			continue
		}
		health.Models = append(health.Models, ModelHealthView{
			ID: m.ID, Status: m.Status, StatusReason: m.StatusReason, LastChecked: m.LastChecked,
		})
	}
	breakerInfos := make([]BreakerInfo, 0, len(breakers))
	for _, b := range breakers {
		breakerInfos = append(breakerInfos, BreakerInfo{
			Scope: b.Scope, State: string(b.State), Reason: b.Reason,
			InFlight: b.InFlight, ConsecutiveErrors: b.ConsecutiveErrors,
			SlowTTFTStreak: b.SlowTTFTStreak, OpenUntil: b.OpenUntil,
		})
	}
	drainInfos := make([]DrainInfo, 0, len(drains))
	for _, dr := range drains {
		drainInfos = append(drainInfos, DrainInfo{
			Target: dr.Target, Reason: dr.Reason, CreatedAt: dr.CreatedAt, ExpiresAt: dr.ExpiresAt,
		})
	}
	sort.Slice(health.Models, func(i, j int) bool { return health.Models[i].ID < health.Models[j].ID })
	health.Breakers = breakerInfos
	health.Drains = drainInfos
	health.Overrides = overrideInfo

	ov := Overview{
		Version:          version,
		ActiveSessions:   activeSessions,
		ProvidersTotal:   len(providers),
		ProvidersHealthy: countProvidersHealthy(providers),
		ModelsTotal:      len(models),
		ModelsHealthy:    countModelsHealthy(models),
		ModelsFailing:    countModelsFailing(models),
		VisibleModels:    countVisible(models, true),
		HiddenModels:     countVisible(models, false),
		BreakersOpen:     breakersOpen,
		Drains:           len(drains),
	}
	if d.telemetry != nil {
		ov.RingBufferBytes = d.telemetry.RingBuffer().SizeBytes()
	}

	return &StateView{
		GeneratedAt:    time.Now().UTC(),
		Overview:       ov,
		Routing:        buildRoutingView(cfg),
		Providers:      providers,
		Models:         models,
		VirtualModels:  virtualModels,
		Health:         health,
		CapabilityGaps: gaps,
	}
}

// statusIsFailing reports whether a status counts as failing/degraded. It
// deliberately excludes StatusUnknown: a model that has not been probed yet
// (e.g. before the first discovery sweep) is not an incident, and counting it
// here would light up the "Failing models" card on every fresh start.
func statusIsFailing(status string) bool {
	switch status {
	case string(catalog.StatusUnhealthy), string(catalog.StatusRateLimited), string(catalog.StatusAmbiguous):
		return true
	}
	return false
}

// providerIndex caches, once per snapshot, the catalog lookups and compiled
// glob patterns needed for every model of one provider. buildState runs every
// 10s per open tab, and the naive path recompiled each alias/passthrough
// pattern for each of a provider's models.
type providerIndex struct {
	local        bool
	hasHealth    bool
	status       string
	statusReason string
	lastChecked  time.Time
	hasDiscovery bool
	discovered   []string
	hasSlots     bool
	slots        catalog.SlotStats
	aliases      []compiledAlias
	passthrough  []*glob.Pattern
}

type compiledAlias struct {
	match *glob.Pattern
	rule  config.AliasRule
}

func buildProviderIndex(cfg *config.Config, cat *catalog.Catalog) map[string]*providerIndex {
	out := make(map[string]*providerIndex, len(cfg.Providers))
	for id, p := range cfg.Providers {
		if p == nil {
			continue
		}
		pi := &providerIndex{local: p.Local}
		if status, reason, checked, ok := cat.ProviderHealth(id); ok {
			pi.hasHealth, pi.status, pi.statusReason, pi.lastChecked = true, string(status), reason, checked
		}
		if ids, ok := cat.DiscoveredModelIDs(id); ok {
			pi.hasDiscovery, pi.discovered = true, ids
		}
		if slots, ok := cat.ProviderSlots(id); ok {
			pi.hasSlots, pi.slots = true, slots
		}
		for _, a := range p.Aliases {
			if g, err := glob.Compile(a.Match); err == nil {
				pi.aliases = append(pi.aliases, compiledAlias{match: g, rule: a})
			}
		}
		for _, pat := range p.Passthrough {
			if g, err := glob.Compile(pat); err == nil {
				pi.passthrough = append(pi.passthrough, g)
			}
		}
		out[id] = pi
	}
	return out
}

func buildProviders(cfg *config.Config, pidx map[string]*providerIndex) []ProviderView {
	ids := make([]string, 0, len(cfg.Providers))
	for id := range cfg.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	out := make([]ProviderView, 0, len(ids))
	for _, id := range ids {
		p := cfg.Providers[id]
		if p == nil {
			continue
		}
		view := ProviderView{
			ID:               id,
			Type:             p.Type,
			Dialect:          p.Dialect,
			Local:            p.Local,
			Discover:         p.Discover,
			BaseURL:          sanitizeURLForView(p.BaseURL),
			DiscoverInterval: p.DiscoverInterval.Duration.String(),
			Keys:             len(p.Keys),
			Passthrough:      p.Passthrough,
		}
		for _, a := range p.Aliases {
			view.Aliases = append(view.Aliases, AliasView{Match: a.Match, As: a.As})
		}
		if pi := pidx[id]; pi != nil {
			if pi.hasHealth {
				view.Status = pi.status
				view.StatusReason = pi.statusReason
				if !pi.lastChecked.IsZero() {
					t := pi.lastChecked
					view.LastChecked = &t
				}
			}
			if pi.hasDiscovery {
				view.DiscoveredCount = len(pi.discovered)
			}
			if pi.hasSlots {
				view.Slots = &SlotView{Total: pi.slots.Total, Busy: pi.slots.Busy, UpdatedAt: pi.slots.UpdatedAt}
			}
		}
		out = append(out, view)
	}
	return out
}

// sanitizeURLForView strips userinfo and query from a provider URL before it
// goes into the state document. Config validation permits userinfo in
// base_url, and the dashboard promises that no secret is ever surfaced: the
// raw value must not reach every allow-listed dashboard user for the lifetime
// of their cookie.
func sanitizeURLForView(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "(unparseable url)"
	}
	if parsed.User != nil {
		parsed.User = nil
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

// buildModels assembles every real model entry plus "hidden" discovered models
// that are not surfaced downstream and not referenced by routing config.
func buildModels(cfg *config.Config, cat *catalog.Catalog, referenced map[string]struct{}, metricsIdx *metricsIndex, pidx map[string]*providerIndex) []ModelView {
	entries := cat.ListAll()
	byID := make(map[string]*ModelView, len(entries))

	for _, e := range entries {
		if e.Virtual {
			continue
		}
		mv := modelViewFromEntry(e, referenced)
		if pi := pidx[e.Provider]; pi != nil {
			if p, ok := cfg.Providers[e.Provider]; ok && p != nil {
				mv.MissingAttrs = missingCapabilities(p.Type, e.Capabilities)
			}
			modelPart := strings.TrimPrefix(e.ID, e.Provider+"/")
			mv.Passthrough = passthroughMatches(pi.passthrough, e.UpstreamID) ||
				passthroughMatches(pi.passthrough, modelPart)
		}
		mv.Metrics = metricsIdx.forModel(e.Provider, e.UpstreamID, e.ID)
		byID[e.ID] = &mv
	}

	// Virtual models (catalog registers them as exposed entries; note their
	// UpstreamID is empty, so the model name is the ID's model part).
	for _, e := range entries {
		if !e.Virtual {
			continue
		}
		mv := modelViewFromEntry(e, nil)
		mv.Aliased = false
		modelPart := strings.TrimPrefix(e.ID, e.Provider+"/")
		vp, ok := cfg.VirtualProviders[e.Provider]
		if !ok || vp == nil {
			byID[e.ID] = &mv
			continue
		}
		if model, ok := vp.Models[modelPart]; ok && model != nil {
			mv.LocalCapable = virtualModelLocalCapable(e.ID, model, cfg, map[string]bool{})
		}
		byID[e.ID] = &mv
	}

	// Hidden discovered models: listed upstream but not exposed downstream and
	// not referenced by any routing config. Hidden by default in the UI.
	out := make([]ModelView, 0, len(byID))
	for _, mv := range byID {
		out = append(out, *mv)
	}
	provIDs := make([]string, 0, len(cfg.Providers))
	for id := range cfg.Providers {
		provIDs = append(provIDs, id)
	}
	sort.Strings(provIDs)
	for _, pid := range provIDs {
		pi := pidx[pid]
		if pi == nil || !pi.hasDiscovery {
			continue
		}
		for _, uid := range pi.discovered {
			canonical := pid + "/" + uid
			if _, exists := byID[canonical]; exists {
				continue
			}
			status, reason, checked := catalog.StatusUnknown, "", time.Time{}
			if pi.hasHealth {
				status, reason, checked = catalog.HealthStatus(pi.status), pi.statusReason, pi.lastChecked
			}
			mv := ModelView{
				ID:         canonical,
				Provider:   pid,
				UpstreamID: uid,
				Local:      pi.local,
				Exposed:    false,
				Visible:    false,
				Status:     string(status),
			}
			if alias, isAliased := aliasFor(pi.aliases, uid); isAliased {
				mv.Aliased = true
				mv.StatusReason = fmt.Sprintf("absorbed by alias %q (addressed via the alias name)", alias)
			} else if reason != "" {
				mv.StatusReason = reason
			} else {
				mv.StatusReason = "discovered upstream; not exposed downstream, not aliased, not referenced by routing"
			}
			if !checked.IsZero() {
				mv.LastChecked = &checked
			}
			mv.Metrics = metricsIdx.forModel(pid, uid, canonical)
			out = append(out, mv)
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func modelViewFromEntry(e *catalog.ModelEntry, referenced map[string]struct{}) ModelView {
	_, isReferenced := referenced[e.ID]
	modelPart := strings.TrimPrefix(e.ID, e.Provider+"/")
	// An alias entry is registered under the alias name while UpstreamID is the
	// raw upstream model; direct entries always have modelPart == UpstreamID.
	aliased := modelPart != e.UpstreamID
	exposed := e.Exposed
	return ModelView{
		ID:           e.ID,
		Provider:     e.Provider,
		UpstreamID:   e.UpstreamID,
		Local:        e.Local,
		Virtual:      e.Virtual,
		Exposed:      exposed,
		Visible:      e.Virtual || exposed || aliased || isReferenced,
		Aliased:      aliased,
		Referenced:   isReferenced,
		Status:       string(e.Status),
		StatusReason: e.StatusReason,
		Capabilities: e.Capabilities,
		LastChecked:  lastCheckedPtr(e.LastChecked),
	}
}

func lastCheckedPtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func buildRoutingView(cfg *config.Config) RoutingView {
	rv := RoutingView{
		CatchAll:          cfg.Routing.CatchAll,
		MaxNestingDepth:   cfg.Server.MaxNestingDepth,
		ResponseModelMode: cfg.Server.ResponseModelMode,
		Sessions: SessionsView{
			Enabled:          cfg.Sessions.Enabled,
			TTL:              cfg.Sessions.TTL.Duration.String(),
			MaxEntries:       cfg.Sessions.MaxEntries,
			EscalationPolicy: cfg.Sessions.EscalationPolicy,
		},
	}
	for i, rule := range cfg.Routing.Rules {
		scope := "all"
		if !rule.Scope.All && len(rule.Scope.Keys) > 0 {
			scope = strings.Join(rule.Scope.Keys, ",")
		} else if !rule.Scope.All {
			scope = "(none)"
		}
		rv.Rules = append(rv.Rules, RuleView{
			Order: i + 1, Name: rule.Name, Scope: scope, When: rule.When, Target: rule.Target,
		})
	}
	keyIDs := make([]string, 0, len(cfg.VirtualKeys))
	for id := range cfg.VirtualKeys {
		keyIDs = append(keyIDs, id)
	}
	sort.Strings(keyIDs)
	for _, id := range keyIDs {
		vk := cfg.VirtualKeys[id]
		if vk == nil {
			continue
		}
		rv.VirtualKeys = append(rv.VirtualKeys, VirtualKeyView{
			ID:             id,
			Name:           vk.Name,
			AllowedModels:  vk.AllowedModels,
			ForceLocalOnly: vk.ForceLocalOnly,
			DebugLogging:   vk.DebugLogging,
		})
	}
	return rv
}

// buildVirtualModels renders the effective routing rules of every virtual model,
// flagging routes that carry a live control-plane override.
func buildVirtualModels(cfg *config.Config, cat *catalog.Catalog, overridden map[string]bool) []VirtualModelView {
	type keyed struct {
		id string
		vm *config.VirtualModel
	}
	var list []keyed
	for vpName, vp := range cfg.VirtualProviders {
		if vp == nil {
			continue
		}
		for mName, vm := range vp.Models {
			if vm == nil {
				continue
			}
			list = append(list, keyed{id: vpName + "/" + mName, vm: vm})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].id < list[j].id })

	out := make([]VirtualModelView, 0, len(list))
	for _, k := range list {
		view := VirtualModelView{
			ID:                k.id,
			Type:              k.vm.Type,
			ResponseModelMode: k.vm.ResponseModelMode,
			LocalCapable:      virtualModelLocalCapable(k.id, k.vm, cfg, map[string]bool{}),
		}
		switch k.vm.Type {
		case "simple":
			r := routeView(k.vm.Route, overridden[k.id+"#"])
			view.Route = r
			view.Summary = renderRouteSummary("route", r)
		case "complex":
			view.Classifier = routeView(k.vm.Classifier, overridden[k.id+"#classifier"])
			view.CatchAll = routeView(k.vm.CatchAll, overridden[k.id+"#catch_all"])
			var lines []string
			if clf := view.Classifier; clf != nil {
				lines = append(lines, renderRouteSummary("classifier", clf)...)
			}
			for _, cls := range k.vm.Classes {
				cv := ClassView{
					Name:       cls.Name,
					Signals:    cls.Signals,
					Examples:   cls.Examples,
					Route:      routeView(cls.Route, overridden[k.id+"#"+cls.Name]),
					Overridden: overridden[k.id+"#"+cls.Name],
				}
				if cv.Route != nil {
					lines = append(lines, renderRouteSummary("class "+cls.Name, cv.Route)...)
				}
				view.Classes = append(view.Classes, cv)
			}
			if ca := view.CatchAll; ca != nil {
				lines = append(lines, renderRouteSummary("catch_all", ca)...)
			}
			view.Summary = lines
		}
		out = append(out, view)
	}
	return out
}

func routeView(r *config.RouteSpec, overridden bool) *RouteView {
	if r == nil {
		return nil
	}
	rv := &RouteView{
		Target:        r.Target,
		LocalFallback: r.LocalFallback,
		Overridden:    overridden,
	}
	for _, fb := range r.Fallbacks {
		rv.Fallbacks = append(rv.Fallbacks, FallbackView{Target: fb.Target, Weight: fb.Weight})
	}
	return rv
}

// renderRouteSummary produces the compact human-readable "rendered routing
// rules" lines for one route block (used when a virtual model is expanded).
func renderRouteSummary(label string, r *RouteView) []string {
	if r == nil {
		return nil
	}
	lines := []string{fmt.Sprintf("%s: %s", label, r.Target)}
	if r.Overridden {
		lines = append(lines, fmt.Sprintf("%s: [live control-plane override active]", label))
	}
	for i, fb := range r.Fallbacks {
		prefix := "fallback"
		if len(r.Fallbacks) > 1 {
			prefix = fmt.Sprintf("fallback[%d]", i+1)
		}
		lines = append(lines, fmt.Sprintf("%s (%d%%): %s", prefix, fb.Weight, fb.Target))
	}
	if r.LocalFallback != "" {
		lines = append(lines, fmt.Sprintf("local_fallback: %s", r.LocalFallback))
	}
	return lines
}

// virtualModelLocalCapable reports whether a `:local-only` request for this
// virtual model still has a usable route onto a local: true provider.
//
// It mirrors the router's static rules — pruneRouteForLocalOnly (target kept if
// local, explicit local_fallback promoted, remaining local weighted fallbacks
// kept) plus virtualModelReachable (a complex model needs a surviving
// classifier AND a surviving class or catch_all) — but deliberately omits the
// router's live health / circuit-breaker / capability checks: the badge
// describes the configured shape and must not flicker with provider health, and
// evaluating the live path would mean running a classifier call per virtual
// model per dashboard refresh.
//
// It is NOT a claim that requests to this model stay on-prem: without
// `:local-only` the model routes to its configured primary, which may well be a
// cloud model. The UI renders it as LOCAL-CAPABLE for exactly that reason.
func virtualModelLocalCapable(vmID string, vm *config.VirtualModel, cfg *config.Config, visited map[string]bool) bool {
	if visited[vmID] {
		return false // cycle along the current path; static validation also rejects these
	}
	visited[vmID] = true
	defer delete(visited, vmID)

	localReal := makeLocalRealPred(cfg)
	if vm.Type == "complex" {
		if !routeRetainsLocalTarget(vm.Classifier, localReal, cfg, visited) {
			return false
		}
		if routeRetainsLocalTarget(vm.CatchAll, localReal, cfg, visited) {
			return true
		}
		for _, cls := range vm.Classes {
			if routeRetainsLocalTarget(cls.Route, localReal, cfg, visited) {
				return true
			}
		}
		return false
	}
	return routeRetainsLocalTarget(vm.Route, localReal, cfg, visited)
}

// makeLocalRealPred matches router.isTargetLocal: a real target is local when
// its provider is declared local: true.
func makeLocalRealPred(cfg *config.Config) func(string) bool {
	return func(target string) bool {
		ref, err := config.ParseModelRef(target)
		if err != nil {
			return false
		}
		p, ok := cfg.Providers[ref.Provider]
		return ok && p != nil && p.Local
	}
}

// routeRetainsLocalTarget reports whether one route keeps at least one local
// target after :local-only pruning, resolving nested virtual models through the
// shared visited set so a virtual cycle terminates instead of recursing.
func routeRetainsLocalTarget(route *config.RouteSpec, localReal func(string) bool, cfg *config.Config, visited map[string]bool) bool {
	if route == nil {
		return false
	}
	check := func(t string) bool {
		if t == "" {
			return false
		}
		if localReal(t) {
			return true
		}
		ref, err := config.ParseModelRef(t)
		if err != nil {
			return false
		}
		vp, isVirtual := cfg.VirtualProviders[ref.Provider]
		if !isVirtual || vp == nil {
			return false
		}
		model, ok := vp.Models[ref.Model]
		if !ok || model == nil {
			return false
		}
		return virtualModelLocalCapable(t, model, cfg, visited)
	}
	if check(route.Target) {
		return true
	}
	if check(route.LocalFallback) {
		return true
	}
	for _, fb := range route.Fallbacks {
		if check(fb.Target) {
			return true
		}
	}
	return false
}

// missingCapabilities lists the nil (unknown) capability attributes for a model
// with each attribute classified as auto-discoverable for the provider type or
// manual-config-only.
func missingCapabilities(providerType string, caps *config.Capabilities) []AttrGap {
	discoverable := func(name string) bool {
		switch providerType {
		case "llamacpp", "strata":
			return name == "vision" || name == "context_window" || name == "max_input_tokens"
		case "vllm":
			return name == "context_window" || name == "max_input_tokens"
		default:
			return false
		}
	}
	// isNil reports whether the boxed capability value is absent.
	// NOTE: a typed nil (*bool / *int) boxed into any is NOT a nil interface,
	// so switch on the concrete type instead of comparing to nil.
	isNil := func(v any) bool {
		switch x := v.(type) {
		case nil:
			return true
		case *bool:
			return x == nil
		case *int:
			return x == nil
		default:
			return false
		}
	}

	fields := []struct {
		name string
		get  func(*config.Capabilities) any
	}{
		{"vision", func(c *config.Capabilities) any { return c.Vision }},
		{"tools", func(c *config.Capabilities) any { return c.Tools }},
		{"structured_outputs", func(c *config.Capabilities) any { return c.StructuredOutputs }},
		{"reasoning", func(c *config.Capabilities) any { return c.Reasoning }},
		{"context_window", func(c *config.Capabilities) any { return c.ContextWindow }},
		{"max_input_tokens", func(c *config.Capabilities) any { return c.MaxInputTokens }},
		{"max_output_tokens", func(c *config.Capabilities) any { return c.MaxOutputTokens }},
	}

	var out []AttrGap
	for _, f := range fields {
		if isNil(f.get(caps)) {
			out = append(out, AttrGap{Name: f.name, Discoverable: discoverable(f.name)})
		}
	}
	return out
}

func passthroughMatches(compiled []*glob.Pattern, value string) bool {
	for _, g := range compiled {
		if g.Match(value) {
			return true
		}
	}
	return false
}

// aliasFor returns the alias name that absorbs the given upstream model, if any.
func aliasFor(aliases []compiledAlias, upstreamID string) (string, bool) {
	for _, a := range aliases {
		if a.match.Match(upstreamID) {
			return a.rule.As, true
		}
	}
	return "", false
}

func countProvidersHealthy(p []ProviderView) int {
	n := 0
	for _, v := range p {
		if v.Status == string(catalog.StatusHealthy) {
			n++
		}
	}
	return n
}

func countModelsHealthy(m []ModelView) int {
	n := 0
	for _, v := range m {
		if v.Status == string(catalog.StatusHealthy) {
			n++
		}
	}
	return n
}

func countModelsFailing(m []ModelView) int {
	n := 0
	for _, v := range m {
		// Only models marv exposes/routes to can make this number move: a
		// provider outage is one incident (reported on the provider row), not one
		// per discovered model behind it.
		if v.Visible && statusIsFailing(v.Status) {
			n++
		}
	}
	return n
}

func countVisible(m []ModelView, visible bool) int {
	n := 0
	for _, v := range m {
		if v.Visible == visible {
			n++
		}
	}
	return n
}
