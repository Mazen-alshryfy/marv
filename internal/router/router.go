package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cel.dev/cel-go/cel"
	"github.com/gobwas/glob"
	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/dialect"
	"github.com/mwpastore/marv/internal/store"
)

var (
	ErrUnauthorized       = errors.New("invalid or missing virtual key")
	ErrModelNotAllowed    = errors.New("model not allowed for virtual key")
	ErrModelNotFound      = errors.New("model not found")
	ErrLocalOnlyViolation = errors.New("local-only privacy constraint prohibits routing to non-local provider")
	ErrNoEligibleTarget   = errors.New("no healthy/eligible upstream target available")
	ErrRoutingLoop        = errors.New("runtime routing loop or max nesting depth exceeded")
	ErrCapabilityMismatch = errors.New("model does not satisfy request capabilities")
	ErrDialectMismatch    = errors.New("upstream provider dialect does not match endpoint dialect")
)

// AuthResult binds an authenticated virtual key to the exact immutable Snapshot
// it was validated against so auth and routing share a single snapshot view.
type AuthResult struct {
	VirtualKeyID string
	VirtualKey   *config.VirtualKey
	snapshot     *Snapshot
	compiledKey  *compiledVirtualKey
}

// Snapshot returns the immutable routing snapshot this AuthResult is pinned to.
func (a *AuthResult) Snapshot() *Snapshot {
	if a == nil {
		return nil
	}
	return a.snapshot
}

// AllowsModel reports whether the authenticated virtual key permits requesting modelID.
func (a *AuthResult) AllowsModel(modelID string) bool {
	if a == nil || a.compiledKey == nil || len(a.compiledKey.allowedModels) == 0 {
		return true
	}
	for _, g := range a.compiledKey.allowedModels {
		if g.Match(modelID) {
			return true
		}
	}
	return false
}

// Request represents an incoming inference request ready for routing.
type Request struct {
	// Auth may be pre-populated via AuthenticateWithSnapshot to avoid
	// re-authenticating against a different snapshot.
	Auth             *AuthResult
	VirtualKeySecret string
	RequestedModel   string
	// Dialect is the incoming API dialect ("openai", "anthropic" or "typesafe"), or empty to disable dialect checks.
	Dialect string
	// RequireNativeDialect restricts routing to providers that natively speak Dialect
	// (no cross-dialect translation), used by endpoints such as /v1/messages/count_tokens.
	RequireNativeDialect bool
	SessionID            string
	Headers              map[string]string
	Capabilities         catalog.RequestCapabilities
	PromptExcerpt        string
	// SkipClassifier resolves every complex virtual model straight to its catch_all
	// instead of invoking the LLM classifier (used for token counting, which must not
	// spend a classifier call). It does not affect sticky sessions: a caller that must
	// not read or write pins leaves SessionID empty.
	SkipClassifier bool
	// StateTarget is the concrete `<provider>/<model>` known to hold upstream state the
	// request continues (an OpenAI Responses API stored response or conversation), or
	// empty. That state can be served from nowhere else, so when the request would be
	// routed through a virtual model it is sent straight to this target instead: no
	// classification, no fallbacks, and sticky sessions are neither read nor written.
	// That happens only when the virtual model is configured to route to this target;
	// otherwise the request is routed as if StateTarget were empty. A request that
	// resolves to a concrete model is not redirected.
	StateTarget string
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

// DeferredFallback represents a virtual-model fallback whose resolution (including
// any LLM classification) is deferred until earlier candidates actually fail.
type DeferredFallback struct {
	TargetID   string
	Depth      int
	IsCatchAll bool
	Visited    map[string]bool
}

// PlanStep is an element of the ordered dispatch plan: either a concrete real target
// or a lazily-resolved virtual-model fallback.
type PlanStep struct {
	Target   *ResolvedTarget
	Deferred *DeferredFallback
}

// PrunedClass attributes a pre-classification prune to the exact virtual model that pruned it.
type PrunedClass struct {
	VirtualModel string `json:"virtual_model"`
	Class        string `json:"class"`
	Reason       string `json:"reason"`
}

// RouteHop records per-virtual-model trace metadata without overwriting earlier hops.
type RouteHop struct {
	VirtualModel      string        `json:"virtual_model"`
	ClassifierModel   string        `json:"classifier_model,omitempty"`
	ClassifierChoice  string        `json:"classifier_choice,omitempty"`
	ClassifierError   string        `json:"classifier_error,omitempty"`
	ClassifierLatency time.Duration `json:"classifier_latency,omitempty"`
	ClassifierStart   time.Time     `json:"-"` // when this hop's classifier loop began (trace span start)
	UsedCatchAll      bool          `json:"used_catch_all,omitempty"`
	ResponseModelMode string        `json:"response_model_mode,omitempty"`

	// ClassifierAttempts has one entry per classifier model called, in order (trace spans).
	ClassifierAttempts []ClassifierAttempt `json:"-"`
}

// Decision captures the full routing outcome and diagnostic trace.
type Decision struct {
	VirtualKeyID     string `json:"virtual_key_id"`
	RequestedModel   string `json:"requested_model"`
	BaseModel        string `json:"base_model"`
	RouteModel       string `json:"route_model,omitempty"` // config-bounded model identity for metrics
	LocalOnly        bool   `json:"local_only"`
	MatchedRule      string `json:"matched_rule,omitempty"`
	UsedTopCatchAll  bool   `json:"used_top_catch_all,omitempty"`
	SessionHit       bool   `json:"session_hit,omitempty"`
	SessionEscalated bool   `json:"session_escalated,omitempty"`
	// StateTarget is set when the request was sent straight to the target holding its
	// upstream state instead of through the virtual model it asked for (Request.StateTarget).
	StateTarget       string           `json:"state_target,omitempty"`
	EscalationReason  string           `json:"escalation_reason,omitempty"`
	VirtualPath       []string         `json:"virtual_path,omitempty"`
	PrunedClasses     []PrunedClass    `json:"pruned_classes,omitempty"`
	Hops              []RouteHop       `json:"hops,omitempty"`
	ClassifierModel   string           `json:"classifier_model,omitempty"`
	ClassifierChoice  string           `json:"classifier_choice,omitempty"`
	ClassifierError   string           `json:"classifier_error,omitempty"` // log-only, never emitted in response headers
	ClassifierLatency time.Duration    `json:"classifier_latency,omitempty"`
	UsedCatchAll      bool             `json:"used_catch_all,omitempty"`
	ResponseModelMode string           `json:"response_model_mode"`
	Candidates        []ResolvedTarget `json:"-"`
	Plan              []PlanStep       `json:"-"`
	snapshot          *Snapshot

	// internal tracking for post-dispatch sticky pin updates
	chosenVM         string
	chosenClassIndex int
	sessionFloors    map[string]string // see SessionPin.Floors; replaced, never mutated in place
	sessionKey       SessionKey
	sessionsActive   bool

	// CapabilityRejections lists targets dropped by a capability check, with the
	// source of the failing value (see capability_provenance.go).
	CapabilityRejections []CapabilityRejection `json:"capability_rejections,omitempty"`
}

// Snapshot is an immutable compiled routing table swapped atomically via atomic.Pointer.
type Snapshot struct {
	Version       uint64
	Cfg           *config.Config
	KeyBySecret   map[string]*compiledVirtualKey
	Rules         []compiledRule
	VirtualModels map[string]*config.VirtualModel
	vmDialects    map[string][]string // client dialects each virtual model serves
	celWarned     *sync.Map           // scoped per snapshot so SwapConfig resets once-per-rule CEL warnings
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
	logger     *slog.Logger
	store      *store.Store
	sessions   SessionStore // == store.Sessions
	breaker    *CircuitBreaker
	randFloat  func() float64 // injectable for deterministic weighted tests
}

// New builds a router over the default pure in-memory store.
func New(cfg *config.Config, cat *catalog.Catalog, clf Classifier) (*Router, error) {
	return NewWithStore(cfg, cat, clf, store.NewMemory(cfg.Sessions.MaxEntries, cfg.Sessions.TTL.Duration))
}

// NewWithStore builds a router whose sticky sessions and drains live in st. The
// control plane reaches st (including its route overrides) through Store.
func NewWithStore(cfg *config.Config, cat *catalog.Catalog, clf Classifier, st *store.Store) (*Router, error) {
	if err := st.Validate(); err != nil {
		return nil, err
	}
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
		logger:     slog.Default(),
		store:      st,
		sessions:   st.Sessions,
		breaker:    newCircuitBreaker(cfg.CircuitBreakers, cat, st.Drains),
		randFloat:  rand.Float64,
	}
	r.snap.Store(s)
	return r, nil
}

// SetLogger configures the structured logger used for CEL and routing warnings.
func (r *Router) SetLogger(logger *slog.Logger) {
	if logger != nil {
		r.logger = logger
	}
}

// Breaker returns the router's live circuit-breaker & drain controller.
func (r *Router) Breaker() *CircuitBreaker {
	return r.breaker
}

// stateTargetError replaces the reason a state target could not be used with one that
// keeps its kind (and so its HTTP status) but names no upstream provider or model.
func stateTargetError(err error) error {
	if errors.Is(err, ErrLocalOnlyViolation) {
		return fmt.Errorf("%w: the request continues state held by a non-local target", ErrLocalOnlyViolation)
	}
	kind := ErrNoEligibleTarget
	for _, k := range []error{ErrDialectMismatch, ErrCapabilityMismatch, ErrModelNotFound} {
		if errors.Is(err, k) {
			kind = k
			break
		}
	}
	return fmt.Errorf("%w: the request continues state held by a target that cannot serve this request, and no other target holds that state", kind)
}

// virtualModelRoutesTo reports whether target is a concrete target the virtual model is
// configured to route to: its own route, catch_all and classes (primary, fallbacks and
// local fallback), and those of any virtual model they name, within
// server.max_nesting_depth. Classifier routes do not count: they serve the classifier,
// not the request. It says nothing about health or eligibility.
func (s *Snapshot) virtualModelRoutesTo(vmID, target string) bool {
	if s == nil || s.Cfg == nil || target == "" {
		return false
	}
	if _, targetIsVM := s.VirtualModels[target]; targetIsVM {
		return false
	}
	visited := map[string]bool{}
	var walkVM func(id string, depth int) bool
	walkRoute := func(route *config.RouteSpec, depth int) bool {
		if route == nil {
			return false
		}
		ids := []string{route.Target, route.LocalFallback}
		for _, fb := range route.Fallbacks {
			ids = append(ids, fb.Target)
		}
		for _, id := range ids {
			if id == "" {
				continue
			}
			if id == target {
				return true
			}
			if _, isVM := s.VirtualModels[id]; isVM && walkVM(id, depth) {
				return true
			}
		}
		return false
	}
	walkVM = func(id string, depth int) bool {
		vm := s.VirtualModels[id]
		if vm == nil || visited[id] || depth > s.Cfg.Server.MaxNestingDepth {
			return false
		}
		visited[id] = true
		if walkRoute(vm.Route, depth+1) || walkRoute(vm.CatchAll, depth+1) {
			return true
		}
		for _, cls := range vm.Classes {
			if walkRoute(cls.Route, depth+1) {
				return true
			}
		}
		return false
	}
	return walkVM(vmID, 0)
}

// ResponseStates returns the store that maps Responses API state to the upstream holding it.
func (r *Router) ResponseStates() store.ResponseStateStore {
	if r == nil || r.store == nil {
		return nil
	}
	return r.store.ResponseStates
}

// Store returns the runtime state store shared with the control plane.
func (r *Router) Store() *store.Store {
	return r.store
}

// Sessions returns the router's sticky session store.
func (r *Router) Sessions() SessionStore {
	return r.sessions
}

// Snapshot returns the current immutable routing snapshot (lock-free).
func (r *Router) Snapshot() *Snapshot {
	return r.snap.Load()
}

// SwapConfig validates, compiles, and atomically swaps in a new routing snapshot.
// Note: SwapConfig updates the Router's routing snapshot only; the Catalog, proxy
// transports, and admin HTTP mux continue using the config they were built with.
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
	vmDialects := make(map[string][]string, len(vms))
	for id := range vms {
		vmDialects[id] = cfg.VirtualModelDialects(id)
	}

	return &Snapshot{
		Version:       version,
		Cfg:           cfg,
		KeyBySecret:   keyBySecret,
		Rules:         rules,
		VirtualModels: vms,
		vmDialects:    vmDialects,
		celWarned:     &sync.Map{},
	}, nil
}

// Authenticate validates a downstream virtual key secret and returns its ID and config.
func (r *Router) Authenticate(secret string) (string, *config.VirtualKey, error) {
	auth, err := r.AuthenticateWithSnapshot(secret)
	if err != nil {
		return "", nil, err
	}
	return auth.VirtualKeyID, auth.VirtualKey, nil
}

// AuthenticateWithSnapshot validates a downstream virtual key secret against the
// current immutable snapshot and returns an AuthResult pinned to that snapshot.
func (r *Router) AuthenticateWithSnapshot(secret string) (*AuthResult, error) {
	s := r.snap.Load()
	if len(s.KeyBySecret) == 0 {
		if !s.Cfg.Server.AllowAnonymous {
			return nil, ErrUnauthorized
		}
		cvk := &compiledVirtualKey{id: "anonymous", cfg: &config.VirtualKey{Name: "anonymous"}}
		return &AuthResult{
			VirtualKeyID: cvk.id,
			VirtualKey:   cvk.cfg,
			snapshot:     s,
			compiledKey:  cvk,
		}, nil
	}
	cvk, ok := s.KeyBySecret[secret]
	if !ok {
		return nil, ErrUnauthorized
	}
	return &AuthResult{
		VirtualKeyID: cvk.id,
		VirtualKey:   cvk.cfg,
		snapshot:     s,
		compiledKey:  cvk,
	}, nil
}

// Route executes the routing pipeline and returns an ordered dispatch plan
// (concrete candidates plus any lazily-deferred virtual-model fallbacks).
func (r *Router) Route(ctx context.Context, req Request) (*Decision, error) {
	// 1. Authenticate Virtual Key (reusing pinned snapshot when supplied).
	auth := req.Auth
	if auth == nil {
		var err error
		auth, err = r.AuthenticateWithSnapshot(req.VirtualKeySecret)
		if err != nil {
			return nil, err
		}
	}
	s := auth.snapshot
	cvk := auth.compiledKey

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
		snapshot:          s,
		chosenClassIndex:  -1,
	}

	// 2b. Fail-closed modifier check (§2.7): if baseModel has a trailing `:suffix`
	// and is NOT an explicitly known virtual or catalog model (so `ollama/llama3:8b`,
	// `prov/model:local` and exposed serving-tier variants like `openrouter/foo:free`
	// still work when actually known), reject with 400 rather than letting a typo'd
	// `:local-onyl` / `:lcoal-only` / `:local-only:` fall through to CEL rules or
	// `routing.catch_all`.
	_, isKnownVM := s.VirtualModels[baseModel]
	isKnownExposed := r.catalog.IsKnownExposedModel(baseModel)
	if !isKnownVM && !isKnownExposed {
		if suffix, hasColon := config.HasTrailingColonSuffix(baseModel); hasColon {
			return dec, fmt.Errorf("%w: unrecognized modifier suffix %q in %q (':suffix' IDs must be an exposed model in /v1/models; supported modifier: ':local-only')", config.ErrUnknownModifier, suffix, req.RequestedModel)
		}
	}

	// 3. Enforce per-key allowed_models policy (matched against baseModel prior to rule/catch_all rewriting).
	if !auth.AllowsModel(baseModel) {
		return dec, fmt.Errorf("%w: %q", ErrModelNotAllowed, baseModel)
	}

	// 3.5 Sticky session lookup (strictly scoped by VirtualKey + BaseModel + LocalOnly + hashed SessionID).
	// A sticky pin is treated as a *preference* inside the normal routing pipeline — NEVER as a
	// short-circuit that skips top-level rules, fallbacks, ResponseModelMode, or live route updates.
	var sessKey SessionKey
	var preferredPin *SessionPin
	var escalatedPin *SessionPin
	// A request sent to the target holding its upstream state (StateTarget) says nothing
	// about where the session belongs, so it neither reads nor writes a pin.
	sessionsActive := s.Cfg.Sessions.Enabled && req.SessionID != "" && r.sessions != nil && req.StateTarget == ""
	if sessionsActive {
		sessKey = SessionKey{
			VirtualKeyID: cvk.id,
			BaseModel:    baseModel,
			LocalOnly:    localOnly,
			SessionID:    NormalizeSessionID(req.SessionID),
		}
		dec.sessionKey = sessKey
		dec.sessionsActive = true
		if pin, ok := r.sessions.Get(sessKey); ok {
			dec.sessionFloors = pin.Floors
			if pinOK, reason := r.validateStickyPin(s, pin, req, localOnly); pinOK {
				pCopy := pin
				preferredPin = &pCopy
			} else {
				dec.SessionEscalated = true
				dec.EscalationReason = reason
				pCopy := pin
				escalatedPin = &pCopy
			}
		}
	}

	// 4. Evaluate top-level CEL routing rules (first match wins) BEFORE applying sticky preference
	// so per-request rules (header overrides, policies) always take effect on every turn.
	targetID := ""
	headers := req.Headers
	if headers == nil {
		headers = map[string]string{}
	}
	for i, cr := range s.Rules {
		if !cr.cfg.Scope.Matches(cvk.id) {
			continue
		}
		out, _, err := cr.program.Eval(map[string]any{
			"model":       baseModel,
			"virtual_key": cvk.id,
			"headers":     headers,
			"local_only":  localOnly,
			"dialect":     req.Dialect,
		})
		if err != nil {
			warnKey := fmt.Sprintf("%d:%s", i, cr.cfg.Name)
			if s.celWarned != nil {
				if _, loaded := s.celWarned.LoadOrStore(warnKey, struct{}{}); !loaded {
					r.logger.Warn("CEL routing rule evaluation error (logged once per rule)",
						"rule", cr.cfg.Name, "expr", cr.cfg.When, "error", err.Error())
				}
			}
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
		if isKnownVM {
			targetID = baseModel
		} else if isKnownExposed {
			targetID = baseModel
		} else if s.Cfg.Routing.CatchAll != "" {
			targetID = s.Cfg.Routing.CatchAll
			dec.UsedTopCatchAll = true
		} else {
			return dec, fmt.Errorf("%w: %q", ErrModelNotFound, baseModel)
		}
	}
	dec.RouteModel = targetID

	// 5a. The routed model has to serve the request's dialect. A virtual model serves the
	// dialects it declares or its targets imply (config.VirtualModelDialects), so a
	// request in another dialect is a mismatch, as for a concrete model, rather than a
	// virtual model with nothing eligible. The top-level catch_all is for unknown models
	// of the dialect it serves: an unknown model on an endpoint it cannot serve stays
	// unknown instead of being reported as a mismatch with a model the client never named.
	if req.Dialect != "" {
		_, isVM := s.VirtualModels[targetID]
		serves := isVM && slices.Contains(s.vmDialects[targetID], req.Dialect)
		if !isVM {
			serves = r.isTargetDialectCompatible(s, targetID, req.Dialect, req.RequireNativeDialect)
		}
		switch {
		case serves:
		case dec.UsedTopCatchAll:
			return dec, fmt.Errorf("%w: %q", ErrModelNotFound, baseModel)
		case isVM && targetID == baseModel:
			return dec, fmt.Errorf("%w: virtual model %q serves %s, endpoint expects %q", ErrDialectMismatch, targetID, strings.Join(s.vmDialects[targetID], " and "), req.Dialect)
		case isVM:
			// Reached through a routing rule: do not name a model the client did not.
			return dec, fmt.Errorf("%w: the model this request is routed to does not serve the %q dialect", ErrDialectMismatch, req.Dialect)
		}
		// A concrete model that cannot serve the dialect is reported by resolveTarget.
	}

	// 5b. Upstream-held state decides the target of a request that would otherwise go
	// through a virtual model, but only among the targets that virtual model is
	// configured to route to: state never widens what a requested model can reach, and
	// a request that switches to a virtual model without that target is not quietly
	// sent back to the old one. The usual checks on a concrete target still apply
	// (local-only, dialect, capabilities), and a failure is final: there is nowhere
	// else the state could be served from.
	if vm, isVM := s.VirtualModels[targetID]; isVM && req.StateTarget != "" && s.virtualModelRoutesTo(targetID, req.StateTarget) {
		if vm.ResponseModelMode != "" {
			dec.ResponseModelMode = vm.ResponseModelMode
		}
		dec.StateTarget = req.StateTarget
		plan, err := r.resolveTarget(ctx, s, req.StateTarget, req, dec, map[string]bool{}, 0, false, nil, nil)
		if err == nil {
			err = enforceLocalOnlyPlan(dec.LocalOnly, plan)
		}
		if err != nil {
			// The error text reaches the client, which asked for a virtual model and
			// must not learn the concrete target from it; dec.StateTarget and this log
			// line carry it for the operator.
			r.logger.Info("request cannot be sent to the target holding its state",
				"state_target", req.StateTarget, "route_model", targetID, "error", err.Error())
			return dec, stateTargetError(err)
		}
		dec.Plan = plan
		dec.Candidates = concreteCandidates(plan)
		return dec, nil
	}

	// 6. Resolve target (real or virtual DAG) with visited-set and max_nesting_depth guard.
	visited := make(map[string]bool)
	plan, err := r.resolveTarget(ctx, s, targetID, req, dec, visited, 0, false, preferredPin, escalatedPin)
	if err != nil {
		return dec, err
	}
	if len(plan) == 0 {
		if dec.LocalOnly {
			return dec, fmt.Errorf("%w: no local target available for %q", ErrLocalOnlyViolation, req.RequestedModel)
		}
		return dec, fmt.Errorf("%w: %q", ErrNoEligibleTarget, targetID)
	}

	// Apply sticky preference for non-complex plans (simple VMs / catch_all):
	// promote the pinned target to index 0 ONLY if it is still a member of the resolved plan.
	// If a top-level rule or live route update moved the route off the pinned target, it stops matching naturally.
	if preferredPin != nil && !dec.SessionHit {
		if promoted, matched := promotePinnedTarget(plan, preferredPin.TargetID); matched {
			plan = promoted
			dec.SessionHit = true
		}
	}

	// Queue-saturated candidates go last (after any sticky promotion: a saturated pin was
	// already escalated by validateStickyPin, so this only reorders, never drops).
	plan = r.demoteQueueSaturated(plan)

	// Final defense-in-depth invariant: NEVER return a non-local concrete target when LocalOnly is set!
	if err := enforceLocalOnlyPlan(dec.LocalOnly, plan); err != nil {
		return dec, err
	}

	dec.Plan = plan
	dec.Candidates = concreteCandidates(plan)
	return dec, nil
}

// CommitSessionPin writes (or refreshes) the sticky session pin AFTER an upstream candidate
// actually served the request, ensuring failed primaries never get pinned over the fallback
// that actually holds the KV cache.
func (r *Router) CommitSessionPin(dec *Decision, actualTargetID string) {
	if r == nil || r.sessions == nil || dec == nil || !dec.sessionsActive {
		return
	}
	if actualTargetID == "" || len(dec.VirtualPath) == 0 {
		return
	}
	r.sessions.Set(dec.sessionKey, SessionPin{
		TargetID:       actualTargetID,
		VirtualModelID: dec.chosenVM,
		ClassName:      dec.ClassifierChoice,
		ClassIndex:     dec.chosenClassIndex,
		UpdatedAt:      time.Now(),
		Floors:         dec.sessionFloors,
	})
}

func promotePinnedTarget(plan []PlanStep, targetID string) ([]PlanStep, bool) {
	if targetID == "" {
		return plan, false
	}
	for i, st := range plan {
		if st.Target != nil && st.Target.CanonicalID == targetID {
			if i == 0 {
				return plan, true
			}
			out := make([]PlanStep, 0, len(plan))
			out = append(out, st)
			out = append(out, plan[:i]...)
			out = append(out, plan[i+1:]...)
			return out, true
		}
	}
	return plan, false
}

// ResolveDeferred lazily resolves a deferred virtual-model fallback when earlier
// candidates in dec.Plan have failed prior to first byte.
func (r *Router) ResolveDeferred(ctx context.Context, req Request, dec *Decision, df *DeferredFallback) ([]PlanStep, error) {
	if dec == nil || df == nil {
		return nil, ErrNoEligibleTarget
	}
	s := dec.snapshot
	if s == nil {
		s = r.snap.Load()
	}
	visited := copyVisited(df.Visited)
	steps, err := r.resolveTarget(ctx, s, df.TargetID, req, dec, visited, df.Depth, df.IsCatchAll, nil, nil)
	if err != nil {
		return nil, err
	}
	if err := enforceLocalOnlyPlan(dec.LocalOnly, steps); err != nil {
		return nil, err
	}
	return r.demoteQueueSaturated(steps), nil
}

// demoteQueueSaturated stably moves concrete candidates whose provider's request queue is
// latched saturated (vLLM /metrics, see CircuitBreaker.QueueSaturated) behind every other
// step, deferred fallbacks included. They stay in the plan, so a saturated server is still
// used when nothing ahead of it can serve the request: queue saturation spills traffic over
// to alternatives but never sheds it.
func (r *Router) demoteQueueSaturated(plan []PlanStep) []PlanStep {
	if r.breaker == nil || len(plan) < 2 {
		return plan
	}
	var head, tail []PlanStep
	for _, st := range plan {
		if st.Target != nil {
			if sat, _ := r.breaker.QueueSaturated(st.Target.ProviderID, st.Target.ProviderCfg); sat {
				tail = append(tail, st)
				continue
			}
		}
		head = append(head, st)
	}
	if len(tail) == 0 || len(head) == 0 {
		return plan
	}
	return append(head, tail...)
}

func enforceLocalOnlyPlan(localOnly bool, plan []PlanStep) error {
	if !localOnly {
		return nil
	}
	for _, st := range plan {
		if st.Target != nil && !st.Target.Local {
			return fmt.Errorf("%w: invariant guard blocked non-local target %q", ErrLocalOnlyViolation, st.Target.CanonicalID)
		}
	}
	return nil
}

func concreteCandidates(plan []PlanStep) []ResolvedTarget {
	var out []ResolvedTarget
	for _, st := range plan {
		if st.Target != nil {
			out = append(out, *st.Target)
		}
	}
	return out
}

func copyVisited(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for k, v := range in {
		if v {
			out[k] = true
		}
	}
	return out
}

func (r *Router) validateStickyPin(s *Snapshot, pin SessionPin, req Request, localOnly bool) (bool, string) {
	if pin.TargetID == "" {
		return false, "empty_pin"
	}
	if localOnly && !r.isTargetLocal(s, pin.TargetID) {
		return false, "local_only_privacy"
	}
	if !r.isTargetDialectCompatible(s, pin.TargetID, req.Dialect, req.RequireNativeDialect) {
		return false, "dialect_mismatch"
	}
	if !r.isTargetAvailable(s, pin.TargetID) {
		return false, "target_unavailable_or_saturated"
	}
	if r.isTargetQueueSaturated(s, pin.TargetID) {
		return false, "target_queue_saturated"
	}
	if err := r.checkTargetCapabilities(pin.TargetID, req.Capabilities); err != nil {
		return false, "capability_escalation:" + err.Error()
	}
	return true, ""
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
	preferredPin *SessionPin,
	escalatedPin *SessionPin,
) ([]PlanStep, error) {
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
			dec.Hops = append(dec.Hops, RouteHop{
				VirtualModel:      targetID,
				ResponseModelMode: vm.ResponseModelMode,
			})
			return r.resolveRouteSpec(ctx, s, vm.Route, req, dec, visited, depth+1, isCatchAll, false, req.Dialect, preferredPin, escalatedPin)
		case "complex":
			return r.resolveComplex(ctx, s, targetID, vm, req, dec, visited, depth, preferredPin, escalatedPin)
		default:
			return nil, fmt.Errorf("unknown virtual model type %q", vm.Type)
		}
	}

	// Concrete real model `<provider>/<model>`.
	rt, err := r.resolveRealTarget(s, targetID, dec.LocalOnly, isCatchAll)
	if err != nil {
		return nil, err
	}
	if !providerCompatibleWithDialect(rt.ProviderCfg, req.Dialect, req.RequireNativeDialect) {
		return nil, fmt.Errorf("%w: model %q speaks %v, endpoint expects %q", ErrDialectMismatch, rt.CanonicalID, rt.ProviderCfg.Endpoint.Dialects, req.Dialect)
	}
	// Fail-open capability check on real target unless it's a catch-all escape hatch.
	if !isCatchAll {
		if err := r.checkTargetCapabilitiesFor(dec, rt.CanonicalID, req.Capabilities); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrCapabilityMismatch, err)
		}
	}
	return []PlanStep{{Target: &rt}}, nil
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
	preferredPin *SessionPin,
	escalatedPin *SessionPin,
) ([]PlanStep, error) {
	hop := RouteHop{
		VirtualModel:      vmID,
		ResponseModelMode: vm.ResponseModelMode,
	}

	// Classification disabled for this request: take the catch_all, the documented route
	// when no classification is available (still :local-only pruned, never capability-checked).
	if req.SkipClassifier {
		hop.UsedCatchAll = true
		dec.Hops = append(dec.Hops, hop)
		dec.UsedCatchAll = true
		return r.resolveRouteSpec(ctx, s, vm.CatchAll, req, dec, visited, depth+1, true, false, req.Dialect, nil, nil)
	}

	// 0. Sticky preference fast-path for complex virtual models:
	// If this session has a valid pin for a class in this VM, AND that class is still eligible
	// AND its current resolved plan still contains the pinned target (so live route updates win!),
	// skip the classifier call while keeping the full fallback plan and VM ResponseModelMode!
	if preferredPin != nil && preferredPin.VirtualModelID == vmID && preferredPin.ClassName != "" {
		for i, cls := range vm.Classes {
			if cls.Name != preferredPin.ClassName {
				continue
			}
			if ok, _ := r.classEligibleForClassification(s, cls, req, dec.LocalOnly, visited, depth+1, nil); ok {
				steps, err := r.resolveRouteSpec(ctx, s, cls.Route, req, dec, visited, depth+1, false, false, req.Dialect, preferredPin, escalatedPin)
				if err == nil && len(steps) > 0 {
					if promoted, matched := promotePinnedTarget(steps, preferredPin.TargetID); matched {
						hop.ClassifierChoice = cls.Name
						dec.ClassifierChoice = cls.Name
						dec.chosenVM = vmID
						dec.chosenClassIndex = i
						dec.recordClassFloor(vmID, cls.Name)
						dec.SessionHit = true
						dec.Hops = append(dec.Hops, hop)
						return promoted, nil
					}
				}
			}
			break
		}
	}

	// 1. Resolve classifier targets (honoring :local-only + local_fallback -> fail closed if none!).
	// Classifiers skip request capability checks and dialect filtering, but MUST honor drains
	// and circuit breakers (forClassifier=true prevents sending drained targets as a fallback).
	clfPlan, err := r.resolveRouteSpec(ctx, s, vm.Classifier, req, dec, visited, depth+1, false, true, "", nil, nil)
	clfCandidates := concreteCandidates(r.demoteQueueSaturated(clfPlan))
	clfAvailable := err == nil && len(clfCandidates) > 0
	if dec.LocalOnly && !clfAvailable {
		return nil, fmt.Errorf("%w: complex model %q has no healthy local classifier", ErrLocalOnlyViolation, vmID)
	}

	// High-water-mark floor: under high_water_mark (the default, so unset counts too), never
	// classify a session below the class it last reached in this complex virtual model, whether
	// or not this turn was triggered. reclassify_on_trigger offers every eligible class instead.
	// Note: classes are ordered from smallest/cheapest to largest/most capable per spec §2.8.
	minClassIdx := -1
	if s.Cfg.Sessions.EscalationPolicy != "reclassify_on_trigger" {
		minClassIdx = classFloorIndex(vm, dec.sessionFloors[vmID])
	}

	// 2. Pre-classification candidate pruning (spec v0.3):
	//    - Capabilities (fail-open): checked on class PRIMARY target ONLY.
	//    - Health + dialect + circuit breaker: class survives if primary is usable OR at least one fallback is usable+capable.
	//    - :local-only: non-local targets pruned first (promoting local_fallback if present).
	type indexedClass struct {
		idx int
		cfg config.ClassConfig
	}
	var survivingIdx []indexedClass
	var surviving []config.ClassConfig
	for i, cls := range vm.Classes {
		if minClassIdx >= 0 && i < minClassIdx {
			dec.PrunedClasses = append(dec.PrunedClasses, PrunedClass{
				VirtualModel: vmID,
				Class:        cls.Name,
				Reason:       "high_water_mark",
			})
			continue
		}
		ok, reason := r.classEligibleForClassification(s, cls, req, dec.LocalOnly, visited, depth+1, dec)
		if !ok {
			dec.PrunedClasses = append(dec.PrunedClasses, PrunedClass{
				VirtualModel: vmID,
				Class:        cls.Name,
				Reason:       reason,
			})
			continue
		}
		survivingIdx = append(survivingIdx, indexedClass{idx: i, cfg: cls})
		surviving = append(surviving, cls)
	}

	// 3. Branch on surviving class count:
	//    - 0 surviving -> skip classifier, route directly to catch_all (never capability-checked!).
	//    - 1 surviving -> ALWAYS 2-way classify (sole class vs bail_out -> catch_all).
	//    - >=2 surviving -> classify across surviving classes + bail_out -> catch_all.
	if len(surviving) == 0 {
		hop.UsedCatchAll = true
		dec.Hops = append(dec.Hops, hop)
		dec.UsedCatchAll = true
		return r.resolveRouteSpec(ctx, s, vm.CatchAll, req, dec, visited, depth+1, true, false, req.Dialect, nil, nil)
	}

	if !clfAvailable {
		hop.UsedCatchAll = true
		dec.Hops = append(dec.Hops, hop)
		dec.UsedCatchAll = true
		return r.resolveRouteSpec(ctx, s, vm.CatchAll, req, dec, visited, depth+1, true, false, req.Dialect, nil, nil)
	}

	// Try healthy, non-drained classifier candidates under ONE shared classifier timeout budget
	// and circuit-breaker Acquire/Release so draining a host quiets classifier traffic completely.
	var choice string
	var clfErr error
	clfCtx, cancel := context.WithTimeout(ctx, s.Cfg.Server.Timeouts.Classifier.Duration)
	clfStart := time.Now()
	for _, clfTarget := range clfCandidates {
		if clfCtx.Err() != nil {
			if clfErr == nil {
				clfErr = clfCtx.Err()
			}
			break
		}
		var clfTok AcquireToken
		if r.breaker != nil {
			var ok bool
			var reason string
			clfTok, ok, reason, _ = r.breaker.AcquireTokenWithRetryAfter(clfTarget.CanonicalID, clfTarget.ProviderID, clfTarget.ProviderCfg)
			if !ok {
				clfErr = fmt.Errorf("classifier blocked %s: %s", clfTarget.CanonicalID, reason)
				continue
			}
		}
		hop.ClassifierModel = clfTarget.CanonicalID
		dec.ClassifierModel = clfTarget.CanonicalID

		attemptStart := time.Now()
		c, err := r.classifier.Classify(clfCtx, clfTarget, dec.LocalOnly, req.PromptExcerpt, surviving)
		hop.ClassifierAttempts = append(hop.ClassifierAttempts, newClassifierAttempt(clfTarget.CanonicalID, attemptStart, err))
		if r.breaker != nil {
			if err == nil {
				r.breaker.ReleaseWithToken(clfTok, clfTarget.CanonicalID, clfTarget.ProviderID, clfTarget.ProviderCfg, 0, 0, OutcomeSuccess, "")
			} else {
				outcome := OutcomeModelError
				var ce *ClassifierError
				if errors.As(err, &ce) {
					outcome = ce.Outcome
				} else if ctx.Err() != nil {
					outcome = OutcomeAborted
				}
				r.breaker.ReleaseWithToken(clfTok, clfTarget.CanonicalID, clfTarget.ProviderID, clfTarget.ProviderCfg, 0, 0, outcome, "classifier_error")
			}
		}
		if err == nil {
			choice = c
			clfErr = nil
			break
		}
		clfErr = err
		if errors.Is(err, ErrLocalOnlyViolation) {
			cancel()
			return nil, err
		}
	}
	totalLatency := time.Since(clfStart)
	cancel()
	hop.ClassifierStart = clfStart
	hop.ClassifierLatency = totalLatency
	dec.ClassifierLatency = totalLatency

	if clfErr != nil || choice == BailOutClass {
		if clfErr != nil {
			// Fixed safe token in headers; keep raw upstream/transport error in log-only field!
			hop.ClassifierChoice = "error"
			hop.ClassifierError = clfErr.Error()
			dec.ClassifierChoice = "error"
			dec.ClassifierError = clfErr.Error()
		} else {
			hop.ClassifierChoice = BailOutClass
			dec.ClassifierChoice = BailOutClass
		}
		hop.UsedCatchAll = true
		dec.Hops = append(dec.Hops, hop)
		dec.UsedCatchAll = true
		return r.resolveRouteSpec(ctx, s, vm.CatchAll, req, dec, visited, depth+1, true, false, req.Dialect, nil, nil)
	}

	hop.ClassifierChoice = choice
	dec.ClassifierChoice = choice
	dec.Hops = append(dec.Hops, hop)

	for _, ic := range survivingIdx {
		if ic.cfg.Name == choice {
			dec.chosenVM = vmID
			dec.chosenClassIndex = ic.idx
			dec.recordClassFloor(vmID, ic.cfg.Name)
			steps, err := r.resolveRouteSpec(ctx, s, ic.cfg.Route, req, dec, visited, depth+1, false, false, req.Dialect, preferredPin, escalatedPin)
			if err != nil || len(steps) == 0 {
				dec.UsedCatchAll = true
				return r.resolveRouteSpec(ctx, s, vm.CatchAll, req, dec, visited, depth+1, true, false, req.Dialect, nil, nil)
			}
			return steps, nil
		}
	}

	dec.UsedCatchAll = true
	return r.resolveRouteSpec(ctx, s, vm.CatchAll, req, dec, visited, depth+1, true, false, req.Dialect, nil, nil)
}

func (r *Router) classEligibleForClassification(
	s *Snapshot,
	cls config.ClassConfig,
	req Request,
	localOnly bool,
	visited map[string]bool,
	depth int,
	dec *Decision, // records a capability rejection when non-nil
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
		if r.hasHealthyCapableFallback(s, pruned, req, localOnly) {
			return true, ""
		}
		return false, "nested_unreachable"
	}

	// Primary target is a real model:
	// Rule A: Capabilities checked on PRIMARY target only (fail-open).
	if err := r.checkTargetCapabilitiesFor(dec, pruned.Target, req.Capabilities); err != nil {
		return false, "capability:" + err.Error()
	}

	// Rule B: Dialect & Availability (health + circuit breaker + drains) checked on PRIMARY
	// OR at least one healthy+capable+compatible fallback.
	if r.isTargetDialectCompatible(s, pruned.Target, req.Dialect, req.RequireNativeDialect) && r.isTargetAvailable(s, pruned.Target) {
		return true, ""
	}
	if r.hasHealthyCapableFallback(s, pruned, req, localOnly) {
		return true, ""
	}
	if !r.isTargetDialectCompatible(s, pruned.Target, req.Dialect, req.RequireNativeDialect) {
		return false, "dialect_mismatch"
	}
	return false, "unhealthy_or_circuit_open"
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
			if clf == nil || clf.Target == "" || !r.hasAnyAvailableTarget(s, clf, "", false) {
				return false
			}
		}
		for _, cls := range vm.Classes {
			if ok, _ := r.classEligibleForClassification(s, cls, req, localOnly, visited, depth+1, nil); ok {
				return true
			}
		}
		// Catch-all is never capability-checked, only local-only & availability checked.
		ca := pruneRouteForLocalOnly(s, vm.CatchAll, localOnly)
		return ca != nil && ca.Target != "" && r.hasAnyAvailableTarget(s, ca, req.Dialect, req.RequireNativeDialect)
	}
	pruned := pruneRouteForLocalOnly(s, vm.Route, localOnly)
	return pruned != nil && pruned.Target != "" && r.hasAnyAvailableTarget(s, pruned, req.Dialect, req.RequireNativeDialect)
}

func (r *Router) hasAnyAvailableTarget(s *Snapshot, pruned *prunedRoute, reqDialect string, requireNative bool) bool {
	if pruned == nil {
		return false
	}
	check := func(t string) bool {
		if t == "" {
			return false
		}
		if _, isVM := s.VirtualModels[t]; isVM {
			return true
		}
		return r.isTargetDialectCompatible(s, t, reqDialect, requireNative) && r.isTargetAvailable(s, t)
	}
	if check(pruned.Target) || check(pruned.PriorityFallback) {
		return true
	}
	for _, fb := range pruned.Fallbacks {
		if check(fb.Target) {
			return true
		}
	}
	return false
}

func (r *Router) hasHealthyCapableFallback(s *Snapshot, route *prunedRoute, req Request, localOnly bool) bool {
	check := func(target string) bool {
		if target == "" {
			return false
		}
		if _, isVM := s.VirtualModels[target]; isVM {
			return true
		}
		if localOnly && !r.isTargetLocal(s, target) {
			return false
		}
		if !r.isTargetDialectCompatible(s, target, req.Dialect, req.RequireNativeDialect) {
			return false
		}
		if !r.isTargetAvailable(s, target) {
			return false
		}
		if err := r.checkTargetCapabilities(target, req.Capabilities); err != nil {
			return false
		}
		return true
	}
	if check(route.PriorityFallback) {
		return true
	}
	for _, fb := range route.Fallbacks {
		if check(fb.Target) {
			return true
		}
	}
	return false
}

// resolveRouteSpec converts a RouteSpec into an ordered slice of PlanSteps:
// primary first (resolved immediately), followed by priority local_fallback (if any),
// followed by weighted fallbacks (concrete real models resolved immediately, virtual
// models deferred lazily unless no earlier candidate survived).
func (r *Router) resolveRouteSpec(
	ctx context.Context,
	s *Snapshot,
	route *config.RouteSpec,
	req Request,
	dec *Decision,
	visited map[string]bool,
	depth int,
	isCatchAll bool,
	forClassifier bool,
	reqDialect string,
	preferredPin *SessionPin,
	escalatedPin *SessionPin,
) ([]PlanStep, error) {
	pruned := pruneRouteForLocalOnly(s, route, dec.LocalOnly)
	if pruned == nil || pruned.Target == "" {
		if dec.LocalOnly {
			return nil, fmt.Errorf("%w: route has no local target", ErrLocalOnlyViolation)
		}
		return nil, ErrNoEligibleTarget
	}

	var out []PlanStep
	seenReal := make(map[string]struct{})
	skipCaps := isCatchAll || forClassifier

	appendReal := func(target string) {
		if _, dup := seenReal[target]; dup {
			return
		}
		rt, err := r.resolveRealTarget(s, target, dec.LocalOnly, skipCaps)
		if err != nil {
			return
		}
		if !providerCompatibleWithDialect(rt.ProviderCfg, reqDialect, req.RequireNativeDialect) {
			return
		}
		capOK := skipCaps || r.checkTargetCapabilitiesFor(dec, rt.CanonicalID, req.Capabilities) == nil
		if capOK && r.isTargetAvailable(s, rt.CanonicalID) {
			seenReal[target] = struct{}{}
			out = append(out, PlanStep{Target: &rt})
		}
	}

	// 1. Primary target (resolved eagerly because it is the active route).
	if _, isVM := s.VirtualModels[pruned.Target]; isVM {
		steps, err := r.resolveTarget(ctx, s, pruned.Target, req, dec, visited, depth, isCatchAll, preferredPin, escalatedPin)
		if err == nil {
			for _, st := range steps {
				if st.Target != nil {
					seenReal[st.Target.CanonicalID] = struct{}{}
				}
				out = append(out, st)
			}
		}
	} else {
		appendReal(pruned.Target)
	}

	// 2. Priority local_fallback (strictly FIRST among fallbacks, never shuffled).
	if pruned.PriorityFallback != "" {
		if _, isVM := s.VirtualModels[pruned.PriorityFallback]; isVM {
			if len(out) == 0 {
				if steps, err := r.resolveTarget(ctx, s, pruned.PriorityFallback, req, dec, visited, depth, isCatchAll, preferredPin, escalatedPin); err == nil {
					out = append(out, steps...)
				}
			} else {
				out = append(out, PlanStep{Deferred: &DeferredFallback{
					TargetID:   pruned.PriorityFallback,
					Depth:      depth,
					IsCatchAll: isCatchAll,
					Visited:    copyVisited(visited),
				}})
			}
		} else {
			appendReal(pruned.PriorityFallback)
		}
	}

	// 3. Weighted fallbacks: concrete real models added directly; virtual models
	// deferred lazily whenever at least one earlier candidate already exists!
	var eligibleFB []config.FallbackTarget
	for _, fb := range pruned.Fallbacks {
		if _, isVM := s.VirtualModels[fb.Target]; isVM {
			eligibleFB = append(eligibleFB, fb)
			continue
		}
		if reqDialect != "" && !r.isTargetDialectCompatible(s, fb.Target, reqDialect, req.RequireNativeDialect) {
			continue
		}
		if !r.isTargetAvailable(s, fb.Target) {
			continue
		}
		if !skipCaps && r.checkTargetCapabilitiesFor(dec, fb.Target, req.Capabilities) != nil {
			continue
		}
		eligibleFB = append(eligibleFB, fb)
	}

	orderedFB := r.weightedOrder(eligibleFB)
	for _, fb := range orderedFB {
		if _, isVM := s.VirtualModels[fb.Target]; isVM {
			if len(out) == 0 {
				// Primary produced no candidate, so resolve this fallback VM now.
				if steps, err := r.resolveTarget(ctx, s, fb.Target, req, dec, visited, depth, isCatchAll, preferredPin, escalatedPin); err == nil {
					for _, st := range steps {
						if st.Target != nil {
							seenReal[st.Target.CanonicalID] = struct{}{}
						}
						out = append(out, st)
					}
				}
			} else {
				// Defer VM fallback resolution (and its classifier call!) until needed.
				out = append(out, PlanStep{Deferred: &DeferredFallback{
					TargetID:   fb.Target,
					Depth:      depth,
					IsCatchAll: isCatchAll,
					Visited:    copyVisited(visited),
				}})
			}
			continue
		}
		appendReal(fb.Target)
	}

	// For catch_all (NOT classifier), even if health check hasn't marked primary healthy yet,
	// send it along (if dialect-compatible and NOT actively drained!) so the upstream error
	// surfaces verbatim downstream per spec v0.3.
	if isCatchAll && !forClassifier && len(out) == 0 {
		if _, isVM := s.VirtualModels[pruned.Target]; !isVM {
			if rt, err := r.resolveRealTarget(s, pruned.Target, dec.LocalOnly, true); err == nil {
				drained := r.breaker != nil && func() bool {
					d, _ := r.breaker.IsDrained(rt.CanonicalID, rt.ProviderID)
					return d
				}()
				if !drained && providerCompatibleWithDialect(rt.ProviderCfg, reqDialect, req.RequireNativeDialect) {
					out = append(out, PlanStep{Target: &rt})
				}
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

type prunedRoute struct {
	Target           string
	PriorityFallback string // promoted local_fallback kept strictly before weighted fallbacks
	Fallbacks        []config.FallbackTarget
}

// pruneRouteForLocalOnly strips all non-local targets when localOnly is true,
// promoting `local_fallback` strictly first (without shuffling or duplicating it).
func pruneRouteForLocalOnly(s *Snapshot, route *config.RouteSpec, localOnly bool) *prunedRoute {
	if route == nil {
		return nil
	}
	if !localOnly {
		return &prunedRoute{
			Target:    route.Target,
			Fallbacks: route.Fallbacks,
		}
	}

	isLocalTarget := func(target string) bool {
		if target == "" {
			return false
		}
		if _, isVM := s.VirtualModels[target]; isVM {
			return true
		}
		ref, err := config.ParseModelRef(target)
		if err != nil {
			return false
		}
		p, ok := s.Cfg.Providers[ref.Provider]
		return ok && p != nil && p.Local
	}

	out := &prunedRoute{}
	if isLocalTarget(route.Target) {
		out.Target = route.Target
	}

	// Promote explicit `local_fallback`:
	// - If primary was pruned, local_fallback becomes the primary Target.
	// - If primary survived and local_fallback differs, local_fallback becomes PriorityFallback
	//   (tried strictly first before weighted fallbacks).
	localFB := ""
	if route.LocalFallback != "" && isLocalTarget(route.LocalFallback) {
		localFB = route.LocalFallback
		if out.Target == "" {
			out.Target = localFB
		} else if localFB != out.Target {
			out.PriorityFallback = localFB
		}
	}

	// Keep remaining local fallbacks, deduplicating against Target and PriorityFallback.
	var localFBs []config.FallbackTarget
	seen := map[string]struct{}{}
	if out.Target != "" {
		seen[out.Target] = struct{}{}
	}
	if out.PriorityFallback != "" {
		seen[out.PriorityFallback] = struct{}{}
	}
	for _, fb := range route.Fallbacks {
		if !isLocalTarget(fb.Target) {
			continue
		}
		if _, dup := seen[fb.Target]; dup {
			continue
		}
		seen[fb.Target] = struct{}{}
		localFBs = append(localFBs, fb)
	}

	// If primary was pruned and no local_fallback existed, promote first local fallback if any.
	if out.Target == "" && len(localFBs) > 0 {
		out.Target = localFBs[0].Target
		localFBs = localFBs[1:]
	}

	out.Fallbacks = localFBs
	return out
}

// VirtualModelDeclaresDialect reports whether a virtual model's `dialects` (or its
// virtual provider's) lists the dialect.
func (s *Snapshot) VirtualModelDeclaresDialect(vmID, d string) bool {
	return s != nil && s.Cfg != nil && s.Cfg.VirtualModelDeclaresDialect(vmID, d)
}

// ModelDialects returns the client dialects a model can serve, in the order openai,
// anthropic, typesafe: a virtual model's own (VirtualModelDialects); for a real model,
// typesafe alone when its provider speaks that, and otherwise all three, since marv
// translates between the chat dialects and from typesafe to either. Nil when the model's
// provider is unknown.
func (s *Snapshot) ModelDialects(canonicalID string) []string {
	if s == nil || s.Cfg == nil {
		return nil
	}
	if d, isVM := s.vmDialects[canonicalID]; isVM {
		return d
	}
	ref, err := config.ParseModelRef(canonicalID)
	if err != nil {
		return nil
	}
	p := s.Cfg.Providers[ref.Provider]
	switch {
	case p == nil:
		return nil
	case p.PrimaryDialect() == config.DialectTypeSafe:
		return []string{config.DialectTypeSafe}
	}
	return []string{dialect.OpenAI, dialect.Anthropic, dialect.TypeSafe}
}

// VirtualModelDialects returns the client dialects a virtual model serves (see
// config.VirtualModelDialects), or nil for an ID that is not a virtual model. The
// returned slice must not be modified.
func (s *Snapshot) VirtualModelDialects(vmID string) []string {
	if s == nil {
		return nil
	}
	return s.vmDialects[vmID]
}

// VirtualModelLocalCapable reports whether a `:local-only` request for vmID
// still has at least one statically reachable `local: true` candidate within
// server.max_nesting_depth, applying the router's own local-only pruning rules
// (including complex models' local-classifier requirement) without evaluating
// live provider health, circuit breakers, or request capabilities.
//
// It is NOT a claim that ordinary requests stay local: without `:local-only`,
// a virtual model routes to its configured primary, which may be remote.
func (s *Snapshot) VirtualModelLocalCapable(vmID string) bool {
	if s == nil || s.Cfg == nil {
		return false
	}
	return s.virtualModelLocalCapable(vmID, make(map[string]bool), 0)
}

func (s *Snapshot) virtualModelLocalCapable(vmID string, visited map[string]bool, depth int) bool {
	vm, ok := s.VirtualModels[vmID]
	if !ok || vm == nil {
		return false
	}
	if visited[vmID] || depth > s.Cfg.Server.MaxNestingDepth {
		return false
	}
	visited[vmID] = true
	defer delete(visited, vmID)

	if vm.Type == "complex" {
		if !s.routeLocalCapable(vm.Classifier, visited, depth+1) {
			return false
		}
		if s.routeLocalCapable(vm.CatchAll, visited, depth+1) {
			return true
		}
		for _, cls := range vm.Classes {
			if s.routeLocalCapable(cls.Route, visited, depth+1) {
				return true
			}
		}
		return false
	}
	return s.routeLocalCapable(vm.Route, visited, depth+1)
}

func (s *Snapshot) routeLocalCapable(route *config.RouteSpec, visited map[string]bool, depth int) bool {
	pruned := pruneRouteForLocalOnly(s, route, true)
	if pruned == nil {
		return false
	}
	check := func(target string) bool {
		if target == "" {
			return false
		}
		if _, isVM := s.VirtualModels[target]; isVM {
			return s.virtualModelLocalCapable(target, visited, depth)
		}
		ref, err := config.ParseModelRef(target)
		if err != nil {
			return false
		}
		p, ok := s.Cfg.Providers[ref.Provider]
		return ok && p != nil && p.Local
	}
	if check(pruned.Target) || check(pruned.PriorityFallback) {
		return true
	}
	for _, fb := range pruned.Fallbacks {
		if check(fb.Target) {
			return true
		}
	}
	return false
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

func (r *Router) isTargetDialectCompatible(s *Snapshot, target string, reqDialect string, requireNative bool) bool {
	if reqDialect == "" {
		return true
	}
	ref, err := config.ParseModelRef(target)
	if err != nil {
		return false
	}
	p, ok := s.Cfg.Providers[ref.Provider]
	return ok && providerCompatibleWithDialect(p, reqDialect, requireNative)
}

func providerCompatibleWithDialect(p *config.ProviderConfig, reqDialect string, requireNative bool) bool {
	if reqDialect == "" {
		return true
	}
	if p == nil {
		return false
	}
	if p.Speaks(reqDialect) {
		return true
	}
	if requireNative {
		return false
	}
	return dialect.CanTranslate(reqDialect, p.PrimaryDialect())
}

func (r *Router) isTargetAvailable(s *Snapshot, canonicalID string) bool {
	if !r.isTargetHealthy(canonicalID) {
		return false
	}
	if r.breaker != nil {
		if ref, err := config.ParseModelRef(canonicalID); err == nil {
			pCfg := s.Cfg.Providers[ref.Provider]
			if ok, _ := r.breaker.Allow(canonicalID, ref.Provider, pCfg); !ok {
				return false
			}
		}
	}
	return true
}

// isTargetQueueSaturated reports whether a concrete target's provider queue is latched
// saturated. Sticky pins escalate on it ("sticky until saturated", spec §2.9); planning
// only demotes such targets (demoteQueueSaturated).
func (r *Router) isTargetQueueSaturated(s *Snapshot, canonicalID string) bool {
	if r.breaker == nil {
		return false
	}
	ref, err := config.ParseModelRef(canonicalID)
	if err != nil {
		return false
	}
	sat, _ := r.breaker.QueueSaturated(ref.Provider, s.Cfg.Providers[ref.Provider])
	return sat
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
	return catalog.CheckCapabilitiesWithSources(entry.Capabilities, entry.CapSources, reqCaps)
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

// FormatRouteHeader formats a compact, safe routing decision summary for X-Marv-Route.
// Upstream error bodies and internal URLs are NEVER emitted here.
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
	if d.SessionHit {
		parts = append(parts, "sticky=true")
	}
	if d.SessionEscalated {
		parts = append(parts, "escalated=true")
	}
	if d.LocalOnly {
		parts = append(parts, "local_only=true")
	}
	return strings.Join(parts, ";")
}
