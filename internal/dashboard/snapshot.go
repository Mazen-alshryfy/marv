package dashboard

import (
	"fmt"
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

	metricsByKey := extractMetrics(d.telemetry)

	providers := buildProviders(cfg, d.catalog)
	models := buildModels(cfg, d.catalog, referenced, metricsByKey)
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

	// Health views (failing entries only; healthy/unknown noise stays in the models tab).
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
		if m.Status != string(catalog.StatusHealthy) {
			health.Models = append(health.Models, ModelHealthView{
				ID: m.ID, Status: m.Status, StatusReason: m.StatusReason, LastChecked: m.LastChecked,
			})
		}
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

func buildProviders(cfg *config.Config, cat *catalog.Catalog) []ProviderView {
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
			BaseURL:          p.BaseURL,
			DiscoverInterval: p.DiscoverInterval.Duration.String(),
			Keys:             len(p.Keys),
			Passthrough:      p.Passthrough,
		}
		for _, a := range p.Aliases {
			view.Aliases = append(view.Aliases, AliasView{Match: a.Match, As: a.As})
		}
		if status, reason, checked, ok := cat.ProviderHealth(id); ok {
			view.Status = string(status)
			view.StatusReason = reason
			if !checked.IsZero() {
				t := checked
				view.LastChecked = &t
			}
		}
		if ids, ok := cat.DiscoveredModelIDs(id); ok {
			view.DiscoveredCount = len(ids)
		}
		if slots, ok := cat.ProviderSlots(id); ok {
			view.Slots = &SlotView{Total: slots.Total, Busy: slots.Busy, UpdatedAt: slots.UpdatedAt}
		}
		out = append(out, view)
	}
	return out
}

// buildModels assembles every real model entry plus "hidden" discovered models
// that are not surfaced downstream and not referenced by routing config.
func buildModels(cfg *config.Config, cat *catalog.Catalog, referenced map[string]struct{}, metricsByKey map[string]*ModelMetrics) []ModelView {
	entries := cat.ListAll()
	byID := make(map[string]*ModelView, len(entries))

	for _, e := range entries {
		if e.Virtual {
			continue
		}
		mv := modelViewFromEntry(e, referenced)
		if p, ok := cfg.Providers[e.Provider]; ok && p != nil {
			mv.MissingAttrs = missingCapabilities(p.Type, e.Capabilities)
			modelPart := strings.TrimPrefix(e.ID, e.Provider+"/")
			mv.Passthrough = passthroughMatches(p.Passthrough, e.UpstreamID) ||
				passthroughMatches(p.Passthrough, modelPart)
		}
		if m, ok := metricsByKey[metricsKey(e.Provider, e.UpstreamID)]; ok {
			mv.Metrics = m
		}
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
			mv.FullyLocal = virtualModelFullyLocal(e.ID, model, cfg)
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
		p, ok := cfg.Providers[pid]
		if !ok || p == nil {
			continue
		}
		discovered, ok := cat.DiscoveredModelIDs(pid)
		if !ok {
			continue
		}
		for _, uid := range discovered {
			canonical := pid + "/" + uid
			if _, exists := byID[canonical]; exists {
				continue
			}
			status, reason, checked := catalog.StatusUnknown, "", time.Time{}
			if s, r, c, ok := cat.ProviderHealth(pid); ok {
				status, reason, checked = s, r, c
			}
			last := checked
			mv := ModelView{
				ID:         canonical,
				Provider:   pid,
				UpstreamID: uid,
				Local:      p.Local,
				Exposed:    false,
				Visible:    false,
				Status:     string(status),
			}
			switch {
			case anyGlobMatches(p.Aliases, uid):
				mv.Aliased = true
				mv.StatusReason = fmt.Sprintf("absorbed by alias %q (addressed via the alias name)", aliasAsFor(p.Aliases, uid))
			case reason != "":
				mv.StatusReason = reason
			default:
				mv.StatusReason = "discovered upstream; not exposed downstream, not aliased, not referenced by routing"
			}
			if !last.IsZero() {
				mv.LastChecked = &last
			}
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
			FullyLocal:        virtualModelFullyLocal(k.id, k.vm, cfg),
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

// virtualModelFullyLocal reports whether a virtual model can complete a request
// using ONLY local: true providers (i.e. its `:local-only` pruning leaves a
// usable route). Simple: the pruned route retains a target. Complex: BOTH the
// classifier and the catch_all retain local targets (any class that survives
// pruning is locally eligible by construction; classes that do not survive are
// pruned to catch_all, and classifier failures also fall through to catch_all).
func virtualModelFullyLocal(vmID string, vm *config.VirtualModel, cfg *config.Config) bool {
	localReal := makeLocalRealPred(cfg)
	if vm.Type == "simple" {
		return routeHasLocalTarget(vm.Route, localReal, cfg, map[string]bool{})
	}
	clf := routeHasLocalTarget(vm.Classifier, localReal, cfg, map[string]bool{})
	ca := routeHasLocalTarget(vm.CatchAll, localReal, cfg, map[string]bool{})
	return clf && ca
}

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

// routeHasLocalTarget reports whether the route (after :local-only pruning
// semantics) retains at least one local target, following nested virtual models
// recursively with cycle protection.
func routeHasLocalTarget(route *config.RouteSpec, localReal func(string) bool, cfg *config.Config, visited map[string]bool) bool {
	if route == nil || route.Target == "" {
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
		if !ok || model == nil || visited[t] {
			return false
		}
		visited[t] = true
		defer delete(visited, t)
		return virtualModelFullyLocal(t, model, cfg)
	}
	return check(route.Target) ||
		(route.LocalFallback != "" && check(route.LocalFallback)) ||
		func() bool {
			for _, fb := range route.Fallbacks {
				if check(fb.Target) {
					return true
				}
			}
			return false
		}()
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

func passthroughMatches(passthrough []string, value string) bool {
	for _, pat := range passthrough {
		if globMatches(pat, value) {
			return true
		}
	}
	return false
}

func globMatches(pattern, value string) bool {
	g, err := glob.Compile(pattern)
	if err != nil {
		return false
	}
	return g.Match(value)
}

func anyGlobMatches(aliases []config.AliasRule, upstreamID string) bool {
	for _, a := range aliases {
		if globMatches(a.Match, upstreamID) {
			return true
		}
	}
	return false
}

func aliasAsFor(aliases []config.AliasRule, upstreamID string) string {
	for _, a := range aliases {
		if globMatches(a.Match, upstreamID) {
			return a.As
		}
	}
	return ""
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
		if v.Status == string(catalog.StatusUnhealthy) ||
			v.Status == string(catalog.StatusRateLimited) ||
			v.Status == string(catalog.StatusAmbiguous) {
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
