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
	// Query control.State() BEFORE router.Snapshot() so any expired TTL
	// overrides purged by State() are already reflected in snap.Cfg, and reuse
	// State()'s breakers and drains instead of querying Breaker() twice.
	var (
		version        uint64
		activeSessions int
		breakers       []router.BreakerStatus
		drains         []router.DrainEntry
		overrideInfo   = make([]OverrideInfo, 0)
		overridden     = make(map[string]bool)
	)
	if d.control != nil {
		st := d.control.State()
		version = st.Version
		activeSessions = st.ActiveSessions
		breakers = st.Breakers
		drains = st.Drains
		for _, o := range st.Overrides {
			overridden[o.VirtualModel+"#"+o.ClassName] = true
			overrideInfo = append(overrideInfo, OverrideInfo{
				VirtualModel: o.VirtualModel,
				ClassName:    o.ClassName,
				Target:       o.Target,
				UpdatedAt:    o.UpdatedAt,
				ExpiresAt:    timePtr(o.ExpiresAt),
			})
		}
		sort.Slice(overrideInfo, func(i, j int) bool {
			if overrideInfo[i].VirtualModel != overrideInfo[j].VirtualModel {
				return overrideInfo[i].VirtualModel < overrideInfo[j].VirtualModel
			}
			return overrideInfo[i].ClassName < overrideInfo[j].ClassName
		})
	}

	snap := d.router.Snapshot()
	cfg := snap.Cfg
	if d.control == nil {
		version = snap.Version
		if d.router.Sessions() != nil {
			activeSessions = d.router.Sessions().Len()
		}
		breakers = d.router.Breaker().Snapshot()
		drains = d.router.Breaker().ListDrains()
	}

	referenced := make(map[string]struct{})
	for _, ref := range cfg.ReferencedRealModels() {
		referenced[ref.String()] = struct{}{}
	}

	breakersOpen := 0
	for _, b := range breakers {
		if b.State == router.BreakerOpen {
			breakersOpen++
		}
	}

	metricsIdx := extractMetrics(d.telemetry)
	pidx := buildProviderIndex(cfg, d.catalog)
	providers := buildProviders(cfg, pidx)
	virtualModels, vmLocalCapable := buildVirtualModels(snap, overridden)
	vmDialects := make(map[string][]string, len(virtualModels))
	for _, vm := range virtualModels {
		vmDialects[vm.ID] = vm.Dialects
	}
	models := buildModels(cfg, d.catalog, referenced, metricsIdx, pidx, vmLocalCapable, vmDialects)

	// Capability gaps: real models with unknown (nil) capability attributes.
	gaps := make([]ModelCapabilityGap, 0)
	provEngineByID := make(map[string]string, len(cfg.Providers))
	for id, p := range cfg.Providers {
		if p != nil {
			provEngineByID[id] = p.Endpoint.Engine
		}
	}
	for i := range models {
		m := &models[i]
		if m.Virtual {
			continue
		}
		tableAttrs := tableFilledCapabilities(m.CapabilitySources)
		if len(m.MissingAttrs) == 0 && len(tableAttrs) == 0 {
			continue
		}
		gaps = append(gaps, ModelCapabilityGap{
			ID:           m.ID,
			Provider:     m.Provider,
			Engine:       provEngineByID[m.Provider],
			MissingAttrs: m.MissingAttrs,
			TableAttrs:   tableAttrs,
		})
	}

	// Health views (failing entries only; healthy/unknown noise stays in the
	// models tab). Model rows are limited to models marv actually routes or
	// exposes: a provider outage is reported once on the provider row, not
	// duplicated onto every discovered model behind it (which for a gateway
	// provider means hundreds of rows of noise per incident).
	health := HealthView{
		Providers: make([]ProviderHealthView, 0),
		Models:    make([]ModelHealthView, 0),
		Breakers:  make([]BreakerInfo, 0, len(breakers)),
		Drains:    make([]DrainInfo, 0, len(drains)),
		Overrides: overrideInfo,
	}
	for _, p := range providers {
		if statusIsFailing(p.Status) {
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
	for _, b := range breakers {
		health.Breakers = append(health.Breakers, BreakerInfo{
			Scope: b.Scope, State: string(b.State), Reason: b.Reason,
			InFlight: b.InFlight, ConsecutiveErrors: b.ConsecutiveErrors,
			SlowTTFTStreak: b.SlowTTFTStreak, OpenUntil: timePtr(b.OpenUntil),
		})
	}
	for _, dr := range drains {
		health.Drains = append(health.Drains, DrainInfo{
			Target: dr.Target, Reason: dr.Reason, CreatedAt: dr.CreatedAt, ExpiresAt: timePtr(dr.ExpiresAt),
		})
	}
	sort.Slice(health.Models, func(i, j int) bool { return health.Models[i].ID < health.Models[j].ID })
	sort.Slice(health.Breakers, func(i, j int) bool { return health.Breakers[i].Scope < health.Breakers[j].Scope })
	sort.Slice(health.Drains, func(i, j int) bool { return health.Drains[i].Target < health.Drains[j].Target })

	marvVer := d.buildVersion
	if marvVer == "" {
		marvVer = develBuildVersion
	}
	ov := Overview{
		Version:          version,
		MarvVersion:      marvVer,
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
		GeneratedAt:    d.now().UTC(),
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
// deliberately excludes StatusUnknown: a provider or model that has not been
// probed yet (e.g. before the first discovery sweep) is not an incident, and
// counting it here would light up the health cards on every fresh start.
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
	hasQueue     bool
	queue        catalog.QueueStats
	aliases      []compiledAlias
	aliasNames   map[string]struct{}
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
		pi := &providerIndex{
			local:      p.Local,
			aliasNames: make(map[string]struct{}, len(p.Aliases)),
		}
		if status, reason, checked, ok := cat.ProviderHealth(id); ok {
			pi.hasHealth, pi.status, pi.statusReason, pi.lastChecked = true, string(status), reason, checked
		}
		if ids, ok := cat.DiscoveredModelIDs(id); ok {
			pi.hasDiscovery, pi.discovered = true, ids
		}
		if slots, ok := cat.ProviderSlots(id); ok {
			pi.hasSlots, pi.slots = true, slots
		}
		if q, ok := cat.ProviderQueue(id); ok {
			pi.hasQueue, pi.queue = true, q
		}
		for _, a := range p.Aliases {
			pi.aliasNames[a.As] = struct{}{}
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
			Engine:           p.Endpoint.Engine,
			Dialects:         append([]string{}, p.Endpoint.Dialects...),
			Local:            p.Local,
			Discover:         p.Discover,
			BaseURL:          sanitizeURLForView(p.Endpoint.BaseURL),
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
				view.LastChecked = timePtr(pi.lastChecked)
			}
			if pi.hasDiscovery {
				view.DiscoveredCount = len(pi.discovered)
			}
			if pi.hasSlots {
				view.Slots = &SlotView{Total: pi.slots.Total, Busy: pi.slots.Busy, UpdatedAt: pi.slots.UpdatedAt}
			}
			if pi.hasQueue {
				view.Queue = &QueueView{Waiting: pi.queue.Waiting, Running: pi.queue.Running, UpdatedAt: pi.queue.UpdatedAt}
			}
		}
		out = append(out, view)
	}
	return out
}

// sanitizeURLForView strips userinfo, query, and fragment from a provider URL
// before it goes into the state document. Config validation permits userinfo
// in base_url, and the dashboard promises that no secret is ever surfaced: the
// raw value must not reach allow-listed dashboard users.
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

// buildModels assembles every real and virtual model entry plus "hidden"
// discovered models that are not surfaced downstream and not referenced by
// routing config.
func buildModels(
	cfg *config.Config,
	cat *catalog.Catalog,
	referenced map[string]struct{},
	metricsIdx *metricsIndex,
	pidx map[string]*providerIndex,
	vmLocalCapable map[string]bool,
	vmDialects map[string][]string,
) []ModelView {
	entries := cat.ListAll()
	byID := make(map[string]*ModelView, len(entries))

	for _, e := range entries {
		if e.Virtual {
			continue
		}
		pi := pidx[e.Provider]
		mv := modelViewFromEntry(e, referenced, pi)
		if pi != nil {
			if p, ok := cfg.Providers[e.Provider]; ok && p != nil {
				mv.MissingAttrs = missingCapabilities(p.Endpoint.Engine, e.Capabilities)
			}
			modelPart := strings.TrimPrefix(e.ID, e.Provider+"/")
			if mv.Aliased {
				mv.Passthrough = passthroughMatches(pi.passthrough, modelPart)
			} else {
				// A variant exposed by inheriting its glob-named base's exposure has no
				// passthrough pattern of its own; it is still listed via passthrough.
				// Local-discovery providers list everything upstream serves, so a
				// locally discovered variant must not wear the badge.
				localDiscover := false
				if p, ok := cfg.Providers[e.Provider]; ok && p != nil {
					localDiscover = p.Local && p.Discover
				}
				mv.Passthrough = passthroughMatches(pi.passthrough, e.UpstreamID) ||
					(!localDiscover && e.Exposed && e.VariantOf != "")
			}
		}
		mv.Metrics = metricsIdx.forModel(e.Provider, e.UpstreamID, e.ID)
		byID[e.ID] = &mv
	}

	// Virtual models (catalog registers them as exposed entries; their
	// LocalCapable flag is pre-computed once via router.Snapshot).
	for _, e := range entries {
		if !e.Virtual {
			continue
		}
		mv := modelViewFromEntry(e, nil, nil)
		mv.Aliased = false
		mv.LocalCapable = vmLocalCapable[e.ID]
		mv.Dialects = vmDialects[e.ID]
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
				ID:          canonical,
				Provider:    pid,
				UpstreamID:  uid,
				Local:       pi.local,
				Exposed:     false,
				Visible:     false,
				Status:      string(status),
				LastChecked: timePtr(checked),
			}
			if alias, isAliased := aliasFor(pi.aliases, uid); isAliased {
				mv.Aliased = true
				mv.StatusReason = fmt.Sprintf("absorbed by alias %q (addressed via the alias name)", alias)
				// Do not attach duplicate upstream metrics onto an absorbed raw
				// row: the visible alias row already carries them.
			} else {
				if reason != "" {
					mv.StatusReason = reason
				} else {
					mv.StatusReason = "discovered upstream; not exposed downstream, not aliased, not referenced by routing"
				}
				mv.Metrics = metricsIdx.forModel(pid, uid, canonical)
			}
			out = append(out, mv)
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func modelViewFromEntry(e *catalog.ModelEntry, referenced map[string]struct{}, pi *providerIndex) ModelView {
	_, isReferenced := referenced[e.ID]
	modelPart := strings.TrimPrefix(e.ID, e.Provider+"/")
	aliased := false
	if !e.Virtual {
		if pi != nil {
			// Check configured alias names rather than modelPart != UpstreamID:
			// a 0-hit failing alias has UpstreamID == a.As, and must remain
			// classified as aliased+visible so operators see it when broken.
			_, aliased = pi.aliasNames[modelPart]
		}
		if !aliased {
			aliased = modelPart != e.UpstreamID
		}
	}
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
		LastChecked:  timePtr(e.LastChecked),

		CapabilitySources: e.CapSources,
		CapabilitiesFrom:  e.CapabilitiesFrom,
	}
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func buildRoutingView(cfg *config.Config) RoutingView {
	rv := RoutingView{
		Rules:             make([]RuleView, 0, len(cfg.Routing.Rules)),
		CatchAll:          cfg.Routing.CatchAll,
		MaxNestingDepth:   cfg.Server.MaxNestingDepth,
		ResponseModelMode: cfg.Server.ResponseModelMode,
		Sessions: SessionsView{
			Enabled:          cfg.Sessions.Enabled,
			TTL:              cfg.Sessions.TTL.Duration.String(),
			MaxEntries:       cfg.Sessions.MaxEntries,
			EscalationPolicy: cfg.Sessions.EscalationPolicy,
		},
		VirtualKeys: make([]VirtualKeyView, 0, len(cfg.VirtualKeys)),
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
// flagging routes that carry a live control-plane override, and computes each
// model's `:local-only` reachability once via router.Snapshot.
func buildVirtualModels(snap *router.Snapshot, overridden map[string]bool) ([]VirtualModelView, map[string]bool) {
	cfg := snap.Cfg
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
	localCapable := make(map[string]bool, len(list))
	for _, k := range list {
		lc := snap.VirtualModelLocalCapable(k.id)
		localCapable[k.id] = lc
		view := VirtualModelView{
			ID:                k.id,
			Type:              k.vm.Type,
			ResponseModelMode: k.vm.ResponseModelMode,
			LocalCapable:      lc,
			Dialects:          append([]string{}, snap.VirtualModelDialects(k.id)...),
			CapabilitiesFrom:  k.vm.ResolveCapabilitiesTarget(),
			Summary:           make([]string, 0),
		}
		switch k.vm.Type {
		case "simple":
			r := routeView(k.vm.Route, overridden[k.id+"#"])
			view.Route = r
			if lines := renderRouteSummary("route", r); lines != nil {
				view.Summary = lines
			}
		case "complex":
			view.Classifier = routeView(k.vm.Classifier, overridden[k.id+"#classifier"])
			view.CatchAll = routeView(k.vm.CatchAll, overridden[k.id+"#catch_all"])
			lines := make([]string, 0)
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
	return out, localCapable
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
		if v.Visible && v.Status == string(catalog.StatusHealthy) {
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
