package router

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync/atomic"
	"time"

	"cel.dev/cel-go/cel"
	"github.com/gobwas/glob"
	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
)

var (
	ErrUnauthorized       = errors.New("invalid or missing virtual key")
	ErrModelNotAllowed    = errors.New("model not allowed for virtual key")
	ErrModelNotFound      = errors.New("model not found")
	ErrLocalOnlyViolation = errors.New("local-only privacy constraint prohibits routing to non-local provider")
	ErrNoEligibleTarget   = errors.New("no healthy/eligible upstream target available")
	ErrRoutingLoop        = errors.New("runtime routing loop or max nesting depth exceeded")
)

// Request represents an incoming inference request ready for routing.
type Request struct {
	VirtualKeySecret string
	RequestedModel   string
	Headers          map[string]string
	Capabilities     catalog.RequestCapabilities
	PromptExcerpt    string
}

// ResolvedTarget is a concrete upstream real model to attempt during dispatch.
type ResolvedTarget struct {
	CanonicalID   string
	ProviderID    string
	UpstreamModel string // actual model ID sent upstream (resolved through aliases)
	Local         bool
	ProviderCfg   *config.ProviderConfig
	IsCatchAll    bool
}

// Decision captures the full routing outcome and diagnostic trace.
type Decision struct {
	VirtualKeyID      string           `json:"virtual_key_id"`
	RequestedModel    string           `json:"requested_model"`
	BaseModel         string           `json:"base_model"`
	LocalOnly         bool             `json:"local_only"`
	MatchedRule       string           `json:"matched_rule,omitempty"`
	UsedTopCatchAll   bool             `json:"used_top_catch_all,omitempty"`
	VirtualPath       []string         `json:"virtual_path,omitempty"`
	PrunedClasses     []string         `json:"pruned_classes,omitempty"`
	ClassifierModel   string           `json:"classifier_model,omitempty"`
	ClassifierChoice  string           `json:"classifier_choice,omitempty"`
	ClassifierLatency time.Duration    `json:"classifier_latency,omitempty"`
	UsedCatchAll      bool             `json:"used_catch_all,omitempty"`
	ResponseModelMode string           `json:"response_model_mode"`
	Candidates        []ResolvedTarget `json:"-"`
}

// Snapshot is an immutable compiled routing table swapped atomically via atomic.Pointer.
type Snapshot struct {
	Version       uint64
	Cfg           *config.Config
	KeyBySecret   map[string]*compiledVirtualKey
	Rules         []compiledRule
	VirtualModels map[string]*config.VirtualModel
}

type compiledVirtualKey struct {
	id            string
	cfg           *config.VirtualKey
	allowedModels []*glob.Pattern
}

type compiledRule struct {
	cfg     config.RoutingRule
	program cel.Program
}

// Router resolves incoming requests against the current immutable Snapshot and live Catalog.
type Router struct {
	snap       atomic.Pointer[Snapshot]
	catalog    *catalog.Catalog
	classifier Classifier
	randFloat  func() float64 // injectable for deterministic weighted tests
}

func New(cfg *config.Config, cat *catalog.Catalog, clf Classifier) (*Router, error) {
	s, err := compileSnapshot(cfg, 1)
	if err != nil {
		return nil, err
	}
	if clf == nil {
		clf = NewHTTPClassifier(cat, cfg.Server.Timeouts.Classifier.Duration)
	}
	r := &Router{
		catalog:    cat,
		classifier: clf,
		randFloat:  rand.Float64,
	}
	r.snap.Store(s)
	return r, nil
}

// Snapshot returns the current immutable routing snapshot (lock-free).
func (r *Router) Snapshot() *Snapshot {
	return r.snap.Load()
}

// SwapConfig validates, compiles, and atomically swaps in a new routing snapshot.
func (r *Router) SwapConfig(cfg *config.Config) error {
	if err := config.Validate(cfg); err != nil {
		return err
	}
	prev := r.snap.Load()
	next, err := compileSnapshot(cfg, prev.Version+1)
	if err != nil {
		return err
	}
	r.snap.Store(next)
	return nil
}

func compileSnapshot(cfg *config.Config, version uint64) (*Snapshot, error) {
	celEnv, err := config.NewRoutingCELEnv()
	if err != nil {
		return nil, err
	}

	keyBySecret := make(map[string]*compiledVirtualKey, len(cfg.VirtualKeys))
	for id, vk := range cfg.VirtualKeys {
		cvk := &compiledVirtualKey{id: id, cfg: vk}
		for _, pat := range vk.AllowedModels {
			g, err := glob.Compile(pat)
			if err != nil {
				return nil, fmt.Errorf("compile allowed_models %q: %w", pat, err)
			}
			cvk.allowedModels = append(cvk.allowedModels, g)
		}
		keyBySecret[vk.Key] = cvk
	}

	rules := make([]compiledRule, 0, len(cfg.Routing.Rules))
	for _, rule := range cfg.Routing.Rules {
		ast, iss := celEnv.Compile(rule.When)
		if iss != nil && iss.Err() != nil {
			return nil, fmt.Errorf("compile rule %q: %w", rule.Name, iss.Err())
		}
		prg, err := celEnv.Program(ast)
		if err != nil {
			return nil, fmt.Errorf("program rule %q: %w", rule.Name, err)
		}
		rules = append(rules, compiledRule{cfg: rule, program: prg})
	}

	vms := make(map[string]*config.VirtualModel)
	for vpName, vp := range cfg.VirtualProviders {
		if vp == nil {
			continue
		}
		for mName, vm := range vp.Models {
			vms[vpName+"/"+mName] = vm
		}
	}

	return &Snapshot{
		Version:       version,
		Cfg:           cfg,
		KeyBySecret:   keyBySecret,
		Rules:         rules,
		VirtualModels: vms,
	}, nil
}

// Authenticate validates a downstream virtual key secret and returns its ID and config.
func (r *Router) Authenticate(secret string) (string, *config.VirtualKey, error) {
	s := r.snap.Load()
	if len(s.KeyBySecret) == 0 {
		return "anonymous", &config.VirtualKey{Name: "anonymous"}, nil
	}
	cvk, ok := s.KeyBySecret[secret]
	if !ok {
		return "", nil, ErrUnauthorized
	}
	return cvk.id, cvk.cfg, nil
}

// Route executes the full routing pipeline and returns an ordered list of upstream candidates.
func (r *Router) Route(ctx context.Context, req Request) (*Decision, error) {
	s := r.snap.Load()

	// 1. Authenticate Virtual Key.
	var cvk *compiledVirtualKey
	if len(s.KeyBySecret) > 0 {
		var ok bool
		cvk, ok = s.KeyBySecret[req.VirtualKeySecret]
		if !ok {
			return nil, ErrUnauthorized
		}
	} else {
		cvk = &compiledVirtualKey{id: "anonymous", cfg: &config.VirtualKey{}}
	}

	// 2. Parse requested model + strict right-hand `:local-only` modifier.
	baseModel, localOnly, err := config.ParseRequestedModel(req.RequestedModel)
	if err != nil {
		return nil, err
	}
	if cvk.cfg.ForceLocalOnly {
		localOnly = true
	}

	dec := &Decision{
		VirtualKeyID:      cvk.id,
		RequestedModel:    req.RequestedModel,
		BaseModel:         baseModel,
		LocalOnly:         localOnly,
		ResponseModelMode: s.Cfg.Server.ResponseModelMode,
	}

	// 3. Enforce per-key allowed_models policy (matched against baseModel).
	if len(cvk.allowedModels) > 0 {
		allowed := false
		for _, g := range cvk.allowedModels {
			if g.Match(baseModel) {
				allowed = true
				break
			}
		}
		if !allowed {
			return dec, fmt.Errorf("%w: %q", ErrModelNotAllowed, baseModel)
		}
	}

	// 4. Evaluate top-level CEL routing rules (first match wins).
	targetID := ""
	headers := req.Headers
	if headers == nil {
		headers = map[string]string{}
	}
	for _, cr := range s.Rules {
		if !cr.cfg.Scope.Matches(cvk.id) {
			continue
		}
		out, _, err := cr.program.Eval(map[string]any{
			"model":       baseModel,
			"virtual_key": cvk.id,
			"headers":     headers,
			"local_only":  localOnly,
		})
		if err != nil {
			continue
		}
		if matched, ok := out.Value().(bool); ok && matched {
			dec.MatchedRule = cr.cfg.Name
			targetID = cr.cfg.Target
			break
		}
	}

	// 5. If no rule matched: check if baseModel is a known exposed real or virtual model;
	// otherwise apply top-level routing.catch_all (spec v0.3).
	if targetID == "" {
		if _, isVM := s.VirtualModels[baseModel]; isVM {
			targetID = baseModel
		} else if r.catalog.IsKnownExposedModel(baseModel) {
			targetID = baseModel
		} else if s.Cfg.Routing.CatchAll != "" {
			targetID = s.Cfg.Routing.CatchAll
			dec.UsedTopCatchAll = true
		} else {
			return dec, fmt.Errorf("%w: %q", ErrModelNotFound, baseModel)
		}
	}

	// 6. Resolve target (real or virtual DAG) with visited-set and max_nesting_depth guard.
	visited := make(map[string]bool)
	candidates, err := r.resolveTarget(ctx, s, targetID, req, dec, visited, 0, false)
	if err != nil {
		return dec, err
	}
	if len(candidates) == 0 {
		if dec.LocalOnly {
			return dec, fmt.Errorf("%w: no local target available for %q", ErrLocalOnlyViolation, req.RequestedModel)
		}
		return dec, fmt.Errorf("%w: %q", ErrNoEligibleTarget, targetID)
	}

	// Final defense-in-depth invariant: NEVER return a non-local target when LocalOnly is set!
	if dec.LocalOnly {
		for _, c := range candidates {
			if !c.Local {
				return dec, fmt.Errorf("%w: invariant guard blocked non-local target %q", ErrLocalOnlyViolation, c.CanonicalID)
			}
		}
	}

	dec.Candidates = candidates
	return dec, nil
}

func (r *Router) resolveTarget(
	ctx context.Context,
	s *Snapshot,
	targetID string,
	req Request,
	dec *Decision,
	visited map[string]bool,
	depth int,
	isCatchAll bool,
) ([]ResolvedTarget, error) {
	if vm, isVM := s.VirtualModels[targetID]; isVM {
		if visited[targetID] {
			return nil, fmt.Errorf("%w: cycle at %q", ErrRoutingLoop, targetID)
		}
		if depth > s.Cfg.Server.MaxNestingDepth {
			return nil, fmt.Errorf("%w: exceeded depth %d at %q", ErrRoutingLoop, s.Cfg.Server.MaxNestingDepth, targetID)
		}
		visited[targetID] = true
		defer delete(visited, targetID)

		dec.VirtualPath = append(dec.VirtualPath, targetID)
		if vm.ResponseModelMode != "" {
			dec.ResponseModelMode = vm.ResponseModelMode
		}

		switch vm.Type {
		case "simple":
			return r.resolveRouteSpec(ctx, s, vm.Route, req, dec, visited, depth+1, isCatchAll)
		case "complex":
			return r.resolveComplex(ctx, s, targetID, vm, req, dec, visited, depth)
		default:
			return nil, fmt.Errorf("unknown virtual model type %q", vm.Type)
		}
	}

	// Concrete real model `<provider>/<model>`.
	rt, err := r.resolveRealTarget(s, targetID, dec.LocalOnly, isCatchAll)
	if err != nil {
		return nil, err
	}
	// Fail-open capability check on real target unless it's a catch-all escape hatch.
	if !isCatchAll {
		if err := r.checkTargetCapabilities(rt.CanonicalID, req.Capabilities); err != nil {
			return nil, err
		}
	}
	return []ResolvedTarget{rt}, nil
}

func (r *Router) resolveComplex(
	ctx context.Context,
	s *Snapshot,
	vmID string,
	vm *config.VirtualModel,
	req Request,
	dec *Decision,
	visited map[string]bool,
	depth int,
) ([]ResolvedTarget, error) {
	// 1. Resolve classifier target (honoring :local-only + local_fallback -> fail closed if none!).
	clfCandidates, err := r.resolveRouteSpec(ctx, s, vm.Classifier, req, dec, visited, depth+1, true)
	clfAvailable := err == nil && len(clfCandidates) > 0
	if dec.LocalOnly && !clfAvailable {
		return nil, fmt.Errorf("%w: complex model %q has no healthy local classifier", ErrLocalOnlyViolation, vmID)
	}

	// 2. Pre-classification candidate pruning (spec v0.3):
	//    - Capabilities (fail-open): checked on class PRIMARY target ONLY.
	//    - Health: class survives if primary is healthy OR at least one fallback is BOTH healthy AND capable.
	//    - :local-only: non-local targets pruned first (promoting local_fallback if present).
	var surviving []config.ClassConfig
	for _, cls := range vm.Classes {
		ok, reason := r.classEligibleForClassification(s, cls, req, dec.LocalOnly, visited, depth+1)
		if !ok {
			dec.PrunedClasses = append(dec.PrunedClasses, fmt.Sprintf("%s:%s", cls.Name, reason))
			continue
		}
		surviving = append(surviving, cls)
	}

	// 3. Branch on surviving class count:
	//    - 0 surviving -> skip classifier, route directly to catch_all (never capability-checked!).
	//    - 1 surviving -> ALWAYS 2-way classify (sole class vs bail_out -> catch_all).
	//    - >=2 surviving -> classify across surviving classes + bail_out -> catch_all.
	if len(surviving) == 0 {
		dec.UsedCatchAll = true
		return r.resolveRouteSpec(ctx, s, vm.CatchAll, req, dec, visited, depth+1, true)
	}

	if !clfAvailable {
		// Non-local-only mode: classifier unavailable -> fall back to catch_all.
		dec.UsedCatchAll = true
		return r.resolveRouteSpec(ctx, s, vm.CatchAll, req, dec, visited, depth+1, true)
	}

	clfTarget := clfCandidates[0]
	dec.ClassifierModel = clfTarget.CanonicalID

	clfCtx, cancel := context.WithTimeout(ctx, s.Cfg.Server.Timeouts.Classifier.Duration)
	start := time.Now()
	choice, clfErr := r.classifier.Classify(clfCtx, clfTarget, req.PromptExcerpt, surviving)
	dec.ClassifierLatency = time.Since(start)
	cancel()

	if clfErr != nil || choice == BailOutClass {
		if clfErr != nil {
			dec.ClassifierChoice = "error:" + clfErr.Error()
		} else {
			dec.ClassifierChoice = BailOutClass
		}
		dec.UsedCatchAll = true
		return r.resolveRouteSpec(ctx, s, vm.CatchAll, req, dec, visited, depth+1, true)
	}

	dec.ClassifierChoice = choice
	for _, cls := range surviving {
		if cls.Name == choice {
			cands, err := r.resolveRouteSpec(ctx, s, cls.Route, req, dec, visited, depth+1, false)
			if err != nil || len(cands) == 0 {
				// Defensive recovery: if the chosen class somehow fails resolution, fall back to catch_all.
				dec.UsedCatchAll = true
				return r.resolveRouteSpec(ctx, s, vm.CatchAll, req, dec, visited, depth+1, true)
			}
			return cands, nil
		}
	}

	dec.UsedCatchAll = true
	return r.resolveRouteSpec(ctx, s, vm.CatchAll, req, dec, visited, depth+1, true)
}

func (r *Router) classEligibleForClassification(
	s *Snapshot,
	cls config.ClassConfig,
	req Request,
	localOnly bool,
	visited map[string]bool,
	depth int,
) (bool, string) {
	pruned := pruneRouteForLocalOnly(s, cls.Route, localOnly)
	if pruned == nil || pruned.Target == "" {
		return false, "pruned_local_only"
	}

	// Primary target: if it's a nested complex virtual model, check request-scoped DAG reachability.
	if nestedVM, isVM := s.VirtualModels[pruned.Target]; isVM {
		if visited[pruned.Target] || depth > s.Cfg.Server.MaxNestingDepth {
			return false, "cycle_or_depth"
		}
		if r.virtualModelReachable(s, pruned.Target, nestedVM, req, localOnly, visited, depth) {
			return true, ""
		}
		// Check if any fallback is healthy AND capable.
		if r.hasHealthyCapableFallback(s, pruned, req, localOnly) {
			return true, ""
		}
		return false, "nested_unreachable"
	}

	// Primary target is a real model:
	// Rule A: Capabilities checked on PRIMARY target only (fail-open).
	if err := r.checkTargetCapabilities(pruned.Target, req.Capabilities); err != nil {
		return false, "capability:" + err.Error()
	}

	// Rule B: Health checked on PRIMARY OR at least one healthy+capable fallback.
	if r.isTargetHealthy(pruned.Target) {
		return true, ""
	}
	if r.hasHealthyCapableFallback(s, pruned, req, localOnly) {
		return true, ""
	}
	return false, "unhealthy"
}

func (r *Router) virtualModelReachable(
	s *Snapshot,
	vmID string,
	vm *config.VirtualModel,
	req Request,
	localOnly bool,
	visited map[string]bool,
	depth int,
) bool {
	if visited[vmID] || depth > s.Cfg.Server.MaxNestingDepth {
		return false
	}
	visited[vmID] = true
	defer delete(visited, vmID)

	if vm.Type == "complex" {
		if localOnly {
			clf := pruneRouteForLocalOnly(s, vm.Classifier, true)
			if clf == nil || clf.Target == "" || !r.isTargetHealthy(clf.Target) {
				return false
			}
		}
		for _, cls := range vm.Classes {
			if ok, _ := r.classEligibleForClassification(s, cls, req, localOnly, visited, depth+1); ok {
				return true
			}
		}
		// Catch-all is never capability-checked, only local-only & health checked.
		ca := pruneRouteForLocalOnly(s, vm.CatchAll, localOnly)
		return ca != nil && ca.Target != "" && r.isTargetHealthy(ca.Target)
	}
	pruned := pruneRouteForLocalOnly(s, vm.Route, localOnly)
	return pruned != nil && pruned.Target != "" && r.isTargetHealthy(pruned.Target)
}

func (r *Router) hasHealthyCapableFallback(s *Snapshot, route *config.RouteSpec, req Request, localOnly bool) bool {
	for _, fb := range route.Fallbacks {
		if localOnly && !r.isTargetLocal(s, fb.Target) {
			continue
		}
		if !r.isTargetHealthy(fb.Target) {
			continue
		}
		if err := r.checkTargetCapabilities(fb.Target, req.Capabilities); err != nil {
			continue
		}
		return true
	}
	return false
}

// resolveRouteSpec converts a RouteSpec into an ordered slice of concrete upstream candidates:
// primary first (if healthy & capable, or unchecked if catch_all), followed by weighted fallbacks.
func (r *Router) resolveRouteSpec(
	ctx context.Context,
	s *Snapshot,
	route *config.RouteSpec,
	req Request,
	dec *Decision,
	visited map[string]bool,
	depth int,
	isCatchAll bool,
) ([]ResolvedTarget, error) {
	pruned := pruneRouteForLocalOnly(s, route, dec.LocalOnly)
	if pruned == nil || pruned.Target == "" {
		if dec.LocalOnly {
			return nil, fmt.Errorf("%w: route has no local target", ErrLocalOnlyViolation)
		}
		return nil, ErrNoEligibleTarget
	}

	var out []ResolvedTarget

	// Try primary target first.
	if _, isVM := s.VirtualModels[pruned.Target]; isVM {
		cands, err := r.resolveTarget(ctx, s, pruned.Target, req, dec, visited, depth, isCatchAll)
		if err == nil {
			out = append(out, cands...)
		}
	} else {
		if rt, err := r.resolveRealTarget(s, pruned.Target, dec.LocalOnly, isCatchAll); err == nil {
			capOK := isCatchAll || r.checkTargetCapabilities(rt.CanonicalID, req.Capabilities) == nil
			if capOK && r.isTargetHealthy(rt.CanonicalID) {
				out = append(out, rt)
			}
		}
	}

	// Append eligible fallbacks ordered by weighted random draw without replacement.
	var eligibleFB []config.FallbackTarget
	for _, fb := range pruned.Fallbacks {
		if _, isVM := s.VirtualModels[fb.Target]; isVM {
			eligibleFB = append(eligibleFB, fb)
			continue
		}
		if !r.isTargetHealthy(fb.Target) {
			continue
		}
		if !isCatchAll && r.checkTargetCapabilities(fb.Target, req.Capabilities) != nil {
			continue
		}
		eligibleFB = append(eligibleFB, fb)
	}

	orderedFB := r.weightedOrder(eligibleFB)
	for _, fb := range orderedFB {
		if _, isVM := s.VirtualModels[fb.Target]; isVM {
			if cands, err := r.resolveTarget(ctx, s, fb.Target, req, dec, visited, depth, isCatchAll); err == nil {
				out = append(out, cands...)
			}
			continue
		}
		if rt, err := r.resolveRealTarget(s, fb.Target, dec.LocalOnly, isCatchAll); err == nil {
			out = append(out, rt)
		}
	}

	// For catch_all, even if health check hasn't marked primary healthy yet, send it along
	// so the upstream error (if any) surfaces verbatim downstream per spec v0.3!
	if isCatchAll && len(out) == 0 {
		if _, isVM := s.VirtualModels[pruned.Target]; !isVM {
			if rt, err := r.resolveRealTarget(s, pruned.Target, dec.LocalOnly, true); err == nil {
				out = append(out, rt)
			}
		}
	}

	if len(out) == 0 {
		if dec.LocalOnly {
			return nil, fmt.Errorf("%w: all local candidates unavailable", ErrLocalOnlyViolation)
		}
		return nil, ErrNoEligibleTarget
	}
	return out, nil
}

// pruneRouteForLocalOnly strips all non-local targets when localOnly is true,
// promoting `local_fallback` cleanly when present.
func pruneRouteForLocalOnly(s *Snapshot, route *config.RouteSpec, localOnly bool) *config.RouteSpec {
	if route == nil {
		return nil
	}
	if !localOnly {
		return route
	}

	isLocalTarget := func(target string) bool {
		if target == "" {
			return false
		}
		if _, isVM := s.VirtualModels[target]; isVM {
			// Virtual models are pruned recursively at evaluation time.
			return true
		}
		ref, err := config.ParseModelRef(target)
		if err != nil {
			return false
		}
		p, ok := s.Cfg.Providers[ref.Provider]
		return ok && p.Local
	}

	out := &config.RouteSpec{}
	if isLocalTarget(route.Target) {
		out.Target = route.Target
	}

	// Keep any local fallbacks.
	var localFBs []config.FallbackTarget
	for _, fb := range route.Fallbacks {
		if isLocalTarget(fb.Target) {
			localFBs = append(localFBs, fb)
		}
	}

	// Promote explicit `local_fallback` when primary was pruned (or add as first local fallback).
	if route.LocalFallback != "" && isLocalTarget(route.LocalFallback) {
		if out.Target == "" {
			out.Target = route.LocalFallback
		} else if route.LocalFallback != out.Target {
			localFBs = append([]config.FallbackTarget{{Target: route.LocalFallback, Weight: 100}}, localFBs...)
		}
	}

	// If primary was pruned and no local_fallback existed, promote first local fallback if any.
	if out.Target == "" && len(localFBs) > 0 {
		out.Target = localFBs[0].Target
		localFBs = localFBs[1:]
	}

	out.Fallbacks = localFBs
	return out
}

func (r *Router) resolveRealTarget(s *Snapshot, canonicalID string, localOnly bool, isCatchAll bool) (ResolvedTarget, error) {
	ref, err := config.ParseModelRef(canonicalID)
	if err != nil {
		return ResolvedTarget{}, err
	}
	pCfg, ok := s.Cfg.Providers[ref.Provider]
	if !ok {
		return ResolvedTarget{}, fmt.Errorf("%w: unknown provider %q", ErrModelNotFound, ref.Provider)
	}
	if localOnly && !pCfg.Local {
		return ResolvedTarget{}, fmt.Errorf("%w: %q is non-local", ErrLocalOnlyViolation, canonicalID)
	}

	upstreamModel := ref.Model
	if entry, ok := r.catalog.Get(canonicalID); ok && entry.UpstreamID != "" {
		upstreamModel = entry.UpstreamID
	}

	return ResolvedTarget{
		CanonicalID:   canonicalID,
		ProviderID:    ref.Provider,
		UpstreamModel: upstreamModel,
		Local:         pCfg.Local,
		ProviderCfg:   pCfg,
		IsCatchAll:    isCatchAll,
	}, nil
}

func (r *Router) isTargetLocal(s *Snapshot, target string) bool {
	ref, err := config.ParseModelRef(target)
	if err != nil {
		return false
	}
	p, ok := s.Cfg.Providers[ref.Provider]
	return ok && p.Local
}

func (r *Router) isTargetHealthy(canonicalID string) bool {
	entry, ok := r.catalog.Get(canonicalID)
	if !ok {
		// Before initial discovery completes, treat configured targets as unknown->usable unless explicitly unhealthy.
		return !r.catalog.Ready()
	}
	return entry.Status == catalog.StatusHealthy || entry.Status == catalog.StatusUnknown
}

func (r *Router) checkTargetCapabilities(canonicalID string, reqCaps catalog.RequestCapabilities) error {
	entry, ok := r.catalog.Get(canonicalID)
	if !ok {
		return nil // fail-open when unknown
	}
	return catalog.CheckCapabilities(entry.Capabilities, reqCaps)
}

func (r *Router) weightedOrder(items []config.FallbackTarget) []config.FallbackTarget {
	if len(items) <= 1 {
		return items
	}
	pool := append([]config.FallbackTarget(nil), items...)
	out := make([]config.FallbackTarget, 0, len(pool))
	for len(pool) > 0 {
		total := 0
		for _, it := range pool {
			w := it.Weight
			if w <= 0 {
				w = 1
			}
			total += w
		}
		pick := r.randFloat() * float64(total)
		chosen := 0
		acc := 0.0
		for i, it := range pool {
			w := it.Weight
			if w <= 0 {
				w = 1
			}
			acc += float64(w)
			if pick < acc {
				chosen = i
				break
			}
		}
		out = append(out, pool[chosen])
		pool = append(pool[:chosen], pool[chosen+1:]...)
	}
	return out
}

// FormatRouteHeader formats a compact routing decision summary for X-Marv-Route.
func (d *Decision) FormatRouteHeader() string {
	var parts []string
	if d.MatchedRule != "" {
		parts = append(parts, "rule="+d.MatchedRule)
	}
	if d.UsedTopCatchAll {
		parts = append(parts, "top_catch_all=true")
	}
	if len(d.VirtualPath) > 0 {
		parts = append(parts, "path="+strings.Join(d.VirtualPath, "->"))
	}
	if d.ClassifierChoice != "" {
		parts = append(parts, "class="+d.ClassifierChoice)
	}
	if d.UsedCatchAll {
		parts = append(parts, "catch_all=true")
	}
	if d.LocalOnly {
		parts = append(parts, "local_only=true")
	}
	return strings.Join(parts, ";")
}
