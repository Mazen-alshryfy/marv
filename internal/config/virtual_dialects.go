package config

import (
	"fmt"
	"sort"
	"strings"
)

// What a virtual model serves follows from what its targets can serve:
//
//   - a chat model (openai or anthropic provider) serves both chat dialects, which
//     translate into each other, and typesafe, since a /v1/systemone request can be
//     translated for a chat model;
//   - a TypeSafe model serves typesafe only: it answers questions and cannot chat.
//
// A virtual model serves the dialects that every one of its targets can serve, so no
// target is ever dead weight. A complex virtual model never serves typesafe, because a
// /v1/systemone request has no prompt to classify.
//
// `dialects` on a virtual model, or on its virtual provider as the default for its
// models, narrows that to the dialects it is meant for; it cannot add one.

// allDialects is every client dialect, in the order they are reported.
var allDialects = []string{"openai", "anthropic", DialectTypeSafe}

// dialectOrder sorts a dialect list the way it is reported.
var dialectOrder = map[string]int{"openai": 0, "anthropic": 1, DialectTypeSafe: 2}

// normalizeDialects lowercases, trims, de-duplicates and orders a declared list.
func normalizeDialects(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, d := range in {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	sort.SliceStable(out, func(i, j int) bool { return dialectOrder[out[i]] < dialectOrder[out[j]] })
	return out
}

// lookupVirtualModel finds a virtual model and its provider by canonical ID.
func (c *Config) lookupVirtualModel(fullID string) (*VirtualProvider, *VirtualModel) {
	if c == nil {
		return nil, nil
	}
	ref, err := ParseModelRef(fullID)
	if err != nil {
		return nil, nil
	}
	vp := c.VirtualProviders[ref.Provider]
	if vp == nil {
		return nil, nil
	}
	return vp, vp.Models[ref.Model]
}

// declaredVirtualModelDialects returns the dialects declared for a virtual model: its own
// list, else its provider's, else nil.
func declaredVirtualModelDialects(vp *VirtualProvider, vm *VirtualModel) []string {
	if vm != nil {
		if d := normalizeDialects(vm.Dialects); len(d) > 0 {
			return d
		}
	}
	if vp != nil {
		if d := normalizeDialects(vp.Dialects); len(d) > 0 {
			return d
		}
	}
	return nil
}

// servingRoutes returns the routes that can serve a request to vm. The classifier route
// is not one of them: it is called by marv, in its own dialect, whatever the client speaks.
func servingRoutes(vm *VirtualModel) []*RouteSpec {
	if vm == nil {
		return nil
	}
	routes := []*RouteSpec{vm.Route, vm.CatchAll}
	for _, cls := range vm.Classes {
		routes = append(routes, cls.Route)
	}
	return routes
}

// routeTargets lists the targets a route names: primary, fallbacks and local fallback.
func routeTargets(r *RouteSpec) []string {
	if r == nil {
		return nil
	}
	out := []string{r.Target}
	for _, fb := range r.Fallbacks {
		out = append(out, fb.Target)
	}
	return append(out, r.LocalFallback)
}

// targetDialects returns the dialects a route target can serve (see the rules above); a
// virtual model answers for itself. ok is false for a target that cannot be resolved;
// reference validation reports those.
func (c *Config) targetDialects(target string, visiting map[string]bool) (dialects []string, ok bool) {
	ref, err := ParseModelRef(target)
	if err != nil {
		return nil, false
	}
	if p, isReal := c.Providers[ref.Provider]; isReal {
		if p == nil {
			return nil, false
		}
		if p.PrimaryDialect() == DialectTypeSafe {
			return []string{DialectTypeSafe}, true
		}
		return allDialects, true
	}
	if _, vm := c.lookupVirtualModel(ref.String()); vm == nil {
		return nil, false
	}
	return c.virtualModelDialects(ref.String(), visiting), true
}

// virtualModelCapableDialects returns the dialects every serving target of vm can serve,
// less typesafe for a complex model.
func (c *Config) virtualModelCapableDialects(fullID string, vm *VirtualModel, visiting map[string]bool) []string {
	if visiting[fullID] {
		return allDialects // a cycle; validation reports it
	}
	visiting[fullID] = true
	defer delete(visiting, fullID)

	capable := map[string]bool{}
	for _, d := range allDialects {
		capable[d] = vm.Type != "complex" || d != DialectTypeSafe
	}
	for _, r := range servingRoutes(vm) {
		for _, t := range routeTargets(r) {
			if t == "" {
				continue
			}
			d, ok := c.targetDialects(t, visiting)
			if !ok {
				continue
			}
			for _, name := range allDialects {
				capable[name] = capable[name] && containsString(d, name)
			}
		}
	}
	out := []string{}
	for _, d := range allDialects {
		if capable[d] {
			out = append(out, d)
		}
	}
	return out
}

// VirtualModelDialects returns the client dialects a virtual model serves, in the order
// openai, anthropic, typesafe: the dialects all its targets can serve, narrowed to the
// declared list (its own, else its provider's) when there is one. It is nil for an ID
// that is not a virtual model.
func (c *Config) VirtualModelDialects(fullID string) []string {
	return c.virtualModelDialects(fullID, map[string]bool{})
}

func (c *Config) virtualModelDialects(fullID string, visiting map[string]bool) []string {
	vp, vm := c.lookupVirtualModel(fullID)
	if vm == nil {
		return nil
	}
	capable := c.virtualModelCapableDialects(fullID, vm, visiting)
	declared := declaredVirtualModelDialects(vp, vm)
	if declared == nil {
		return capable
	}
	out := []string{}
	for _, d := range declared {
		if containsString(capable, d) {
			out = append(out, d)
		}
	}
	return out
}

// VirtualModelDeclaresDialect reports whether the virtual model (or its virtual provider)
// lists the dialect in `dialects`, as opposed to merely being able to serve it.
func (c *Config) VirtualModelDeclaresDialect(fullID, dialect string) bool {
	vp, vm := c.lookupVirtualModel(fullID)
	return vm != nil && containsString(declaredVirtualModelDialects(vp, vm), dialect)
}

// validateVirtualDialects checks the `dialects` declarations, and that every virtual
// model serves some dialect and every dialect it declares.
func validateVirtualDialects(cfg *Config) []error {
	var errs []error
	checkDeclared := func(ctx string, raw []string) {
		// Written but empty says nothing: on a model it would quietly fall back to the
		// provider's list. Leave the key out to inherit.
		if raw != nil && len(normalizeDialects(raw)) == 0 {
			errs = append(errs, fmt.Errorf("%s: must not be empty (omit it to use the default)", ctx))
		}
		for _, v := range normalizeDialects(raw) {
			if !knownDialect(v) {
				errs = append(errs, fmt.Errorf("%s: unknown dialect %q (expected openai, anthropic or typesafe)", ctx, v))
			}
		}
	}

	vpNames := make([]string, 0, len(cfg.VirtualProviders))
	for name := range cfg.VirtualProviders {
		vpNames = append(vpNames, name)
	}
	sort.Strings(vpNames)
	for _, vpName := range vpNames {
		vp := cfg.VirtualProviders[vpName]
		if vp == nil {
			continue
		}
		checkDeclared(fmt.Sprintf("virtual provider %q: dialects", vpName), vp.Dialects)
		mNames := make([]string, 0, len(vp.Models))
		for name := range vp.Models {
			mNames = append(mNames, name)
		}
		sort.Strings(mNames)
		for _, mName := range mNames {
			vm := vp.Models[mName]
			if vm == nil {
				continue
			}
			fullID := vpName + "/" + mName
			checkDeclared(fmt.Sprintf("virtual model %q: dialects", fullID), vm.Dialects)
			errs = append(errs, validateVirtualModelTargets(cfg, fullID, vp, vm)...)
		}
	}
	return errs
}

// targetsNotServing lists vm's serving targets that cannot serve dialect.
func targetsNotServing(cfg *Config, fullID string, vm *VirtualModel, dialect string) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range servingRoutes(vm) {
		for _, t := range routeTargets(r) {
			if t == "" || seen[t] {
				continue
			}
			seen[t] = true
			if d, ok := cfg.targetDialects(t, map[string]bool{fullID: true}); ok && !containsString(d, dialect) {
				out = append(out, t)
			}
		}
	}
	return out
}

func validateVirtualModelTargets(cfg *Config, fullID string, vp *VirtualProvider, vm *VirtualModel) []error {
	var errs []error
	capable := cfg.virtualModelCapableDialects(fullID, vm, map[string]bool{})
	if len(capable) == 0 {
		// Only TypeSafe targets rule out the chat dialects, so some target is a TypeSafe
		// model and something else rules out typesafe.
		typeSafeTargets := targetsNotServing(cfg, fullID, vm, "openai")
		if vm.Type == "complex" {
			return []error{fmt.Errorf("virtual model %q: a complex virtual model cannot use TypeSafe targets (%s): they answer only /v1/systemone requests, which a complex model does not serve because they have no prompt to classify",
				fullID, strings.Join(typeSafeTargets, ", "))}
		}
		return []error{fmt.Errorf("virtual model %q serves no dialect: its TypeSafe targets (%s) answer only typesafe requests and its targets %s do not serve typesafe",
			fullID, strings.Join(typeSafeTargets, ", "), strings.Join(targetsNotServing(cfg, fullID, vm, DialectTypeSafe), ", "))}
	}
	for _, d := range declaredVirtualModelDialects(vp, vm) {
		if !knownDialect(d) || containsString(capable, d) {
			continue
		}
		if d == DialectTypeSafe && vm.Type == "complex" {
			errs = append(errs, fmt.Errorf("virtual model %q: a complex virtual model cannot serve the typesafe dialect (a /v1/systemone request has no prompt to classify); use type: simple", fullID))
			continue
		}
		errs = append(errs, fmt.Errorf("virtual model %q declares the %s dialect, but these targets cannot serve it: %s",
			fullID, d, strings.Join(targetsNotServing(cfg, fullID, vm, d), ", ")))
	}
	return errs
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
