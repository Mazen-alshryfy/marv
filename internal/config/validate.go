package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"cel.dev/cel-go/cel"
	"github.com/gobwas/glob"
	"github.com/mwpastore/marv/internal/thinking"
)

// Validate performs full static validation on a decoded Config, including:
// - Schema & required fields
// - Glob & CEL expression compilation
// - Fallback weight sum == 100
// - local_fallback locality enforcement (must reference a local: true provider)
// - Disallowing simple virtual models as direct targets inside virtual models
// - Full DFS cycle detection & max_nesting_depth enforcement
func Validate(cfg *Config) error {
	var errs []error

	if cfg.Version != 2 {
		errs = append(errs, fmt.Errorf("unsupported config version %d (expected 2)", cfg.Version))
	}
	if cfg.Server.MaxNestingDepth < 1 {
		errs = append(errs, fmt.Errorf("server.max_nesting_depth must be >= 1"))
	}
	if cfg.Server.ResponseModelMode != "requested" && cfg.Server.ResponseModelMode != "upstream" {
		errs = append(errs, fmt.Errorf("server.response_model_mode must be 'requested' or 'upstream', got %q", cfg.Server.ResponseModelMode))
	}
	if cfg.Server.AdminListen != "" && !IsLoopbackListenAddr(cfg.Server.AdminListen) && strings.TrimSpace(cfg.Server.AdminKey) == "" {
		errs = append(errs, fmt.Errorf("server.admin_key is required when server.admin_listen (%q) is not bound to loopback", cfg.Server.AdminListen))
	}
	if cfg.ControlPlane.IsAnyEnabled() && strings.TrimSpace(cfg.Server.AdminKey) == "" {
		errs = append(errs, fmt.Errorf("server.admin_key is required whenever control_plane (rest_enabled or mcp_enabled) is enabled"))
	}
	if err := validateDashboard(cfg.Dashboard, cfg.HasPlaceholderEnv); err != nil {
		errs = append(errs, err)
	}
	if cfg.Telemetry.OTLP.Enabled {
		ep := strings.TrimSpace(cfg.Telemetry.OTLP.Endpoint)
		if ep == "" {
			errs = append(errs, fmt.Errorf("telemetry.otlp.endpoint is required when telemetry.otlp.enabled is true"))
		} else if parsed, err := url.Parse(ep); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			// The value is not echoed: it may carry a token.
			errs = append(errs, errors.New("telemetry.otlp.endpoint must be a valid http:// or https:// URL"))
		} else if parsed.User != nil {
			errs = append(errs, errors.New("telemetry.otlp.endpoint must not contain userinfo credentials; put them in telemetry.otlp.headers"))
		}
	}
	if r := cfg.Telemetry.OTLP.SampleRatio; r != nil && !(*r >= 0 && *r <= 1) {
		errs = append(errs, fmt.Errorf("telemetry.otlp.sample_ratio must be between 0 and 1, got %v", *r))
	}
	if cfg.Sessions.EscalationPolicy != "" && cfg.Sessions.EscalationPolicy != "high_water_mark" && cfg.Sessions.EscalationPolicy != "reclassify_on_trigger" {
		errs = append(errs, fmt.Errorf("sessions.escalation_policy must be 'high_water_mark' or 'reclassify_on_trigger', got %q", cfg.Sessions.EscalationPolicy))
	}
	errs = append(errs, validateQueueDepth("circuit_breakers.default", cfg.CircuitBreakers.Default, nil)...)
	for poolName, pol := range cfg.CircuitBreakers.Pools {
		errs = append(errs, validateQueueDepth(fmt.Sprintf("circuit_breakers.pools.%s", poolName), cfg.CircuitBreakers.Default, &pol)...)
	}
	if len(cfg.VirtualKeys) == 0 && !cfg.Server.AllowAnonymous {
		errs = append(errs, fmt.Errorf("no virtual_keys configured; define at least one virtual_key or set server.allow_anonymous: true to explicitly allow unauthenticated access"))
	}

	// Validate providers.
	if len(cfg.Providers) == 0 {
		errs = append(errs, fmt.Errorf("at least one provider must be defined"))
	}
	for id, p := range cfg.Providers {
		if !providerIDPattern.MatchString(id) {
			errs = append(errs, fmt.Errorf("provider %q has invalid ID characters", id))
		}
		if p == nil {
			errs = append(errs, fmt.Errorf("provider %q must not be empty", id))
			continue
		}
		errs = append(errs, ValidateCapabilities(fmt.Sprintf("provider %q: default_capabilities", id), p.DefaultCapabilities)...)
		for m, mv := range p.Models {
			if mv == nil {
				continue
			}
			errs = append(errs, ValidateCapabilities(fmt.Sprintf("provider %q: models.%s.capabilities", id, m), mv.Capabilities)...)
		}
		ep := p.Endpoint
		if ep.Engine != "" && ep.Engine != EngineLlamaCpp && ep.Engine != EngineVLLM && ep.Engine != EngineOllaya {
			errs = append(errs, fmt.Errorf("provider %q: unsupported endpoint.engine %q (expected 'llamacpp', 'vllm' or 'ollaya')", id, ep.Engine))
		}
		if ep.Engine == EngineOllaya && len(ep.Dialects) > 0 && ep.Dialects[0] != DialectTypeSafe {
			// Ollaya serves no chat API: discovery and inference would both hit endpoints it lacks.
			errs = append(errs, fmt.Errorf("provider %q: endpoint.engine 'ollaya' serves only the 'typesafe' dialect (got endpoint.dialects %v)", id, ep.Dialects))
		}
		if len(ep.Dialects) == 0 {
			errs = append(errs, fmt.Errorf("provider %q: endpoint.dialects must not be empty", id))
		}
		seenDialects := make(map[string]bool, len(ep.Dialects))
		for _, d := range ep.Dialects {
			if !knownDialect(d) {
				errs = append(errs, fmt.Errorf("provider %q: unsupported entry %q in endpoint.dialects (expected 'openai', 'anthropic' or 'typesafe')", id, d))
			}
			if d == DialectTypeSafe && len(ep.Dialects) > 1 {
				// A TypeSafe server serves no chat API, and marv cannot translate to or
				// from its dialect, so it is never one of several.
				errs = append(errs, fmt.Errorf("provider %q: dialect 'typesafe' cannot be combined with other dialects (got %v)", id, ep.Dialects))
			}
			if seenDialects[d] {
				errs = append(errs, fmt.Errorf("provider %q: duplicate entry %q in endpoint.dialects", id, d))
			}
			seenDialects[d] = true
		}
		primaryDialect := p.PrimaryDialect()
		for d, u := range ep.DialectBaseURLs {
			if !seenDialects[d] {
				errs = append(errs, fmt.Errorf("provider %q: endpoint.dialect_base_urls has an entry for %q, which is not listed in endpoint.dialects", id, d))
			}
			if d == primaryDialect && primaryDialect != "" {
				// Discovery, health probes and classifier calls use base_url, so an override
				// here would send primary-dialect inference to a host none of them watch.
				errs = append(errs, fmt.Errorf("provider %q: endpoint.dialect_base_urls must not override the primary dialect %q; set endpoint.base_url instead", id, d))
			}
			parsed, err := url.Parse(u)
			if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
				errs = append(errs, fmt.Errorf("provider %q: invalid endpoint.dialect_base_urls[%q] %q (expected http:// or https:// URL)", id, d, u))
				continue
			}
			// A local provider's privacy guarantee rests on base_url being the one vetted host.
			// Another port on that host is fine; another host needs an explicit opt-out.
			if p.Local && !ep.DialectBaseURLsAllowRemote {
				if base, berr := url.Parse(ep.BaseURL); berr == nil && base.Host != "" &&
					(parsed.Scheme != base.Scheme || !strings.EqualFold(parsed.Hostname(), base.Hostname())) {
					errs = append(errs, fmt.Errorf("provider %q: endpoint.dialect_base_urls[%q] %q must use the same scheme and host as endpoint.base_url %q because the provider is local (:local-only requests would be sent there); set endpoint.dialect_base_urls_allow_remote: true to permit it", id, d, u, ep.BaseURL))
				}
			}
		}
		for d, style := range ep.DialectAuth {
			if !seenDialects[d] {
				errs = append(errs, fmt.Errorf("provider %q: endpoint.dialect_auth has an entry for %q, which is not listed in endpoint.dialects", id, d))
			}
			if style != AuthStyleBearer && style != AuthStyleXAPIKey && style != AuthStyleBoth {
				errs = append(errs, fmt.Errorf("provider %q: invalid endpoint.dialect_auth[%q] %q (expected 'bearer', 'x-api-key' or 'both')", id, d, style))
			}
		}
		if strings.TrimSpace(ep.BaseURL) == "" {
			errs = append(errs, fmt.Errorf("provider %q: endpoint.base_url is required", id))
		} else if parsed, err := url.Parse(ep.BaseURL); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			errs = append(errs, fmt.Errorf("provider %q: invalid endpoint.base_url %q (expected http:// or https:// URL)", id, ep.BaseURL))
		}
		for i, k := range p.Keys {
			if strings.TrimSpace(k) == "" {
				errs = append(errs, fmt.Errorf("provider %q: keys[%d] must not be empty (omit 'keys' for keyless providers)", id, i))
			}
		}
		for _, pat := range p.Passthrough {
			if _, err := glob.Compile(pat); err != nil {
				errs = append(errs, fmt.Errorf("provider %q: invalid passthrough glob %q: %w", id, pat, err))
			}
		}
		for i, a := range p.Aliases {
			if a.Match == "" || a.As == "" {
				errs = append(errs, fmt.Errorf("provider %q: alias[%d] requires both 'match' and 'as'", id, i))
				continue
			}
			if _, err := glob.Compile(a.Match); err != nil {
				errs = append(errs, fmt.Errorf("provider %q: invalid alias glob %q: %w", id, a.Match, err))
			}
		}
	}

	// Check namespace collisions between real and virtual providers.
	for vpName, vp := range cfg.VirtualProviders {
		if !providerIDPattern.MatchString(vpName) {
			errs = append(errs, fmt.Errorf("virtual provider %q has invalid ID characters", vpName))
		}
		if _, clash := cfg.Providers[vpName]; clash {
			errs = append(errs, fmt.Errorf("virtual provider %q collides with real provider of the same name", vpName))
		}
		if vp == nil {
			errs = append(errs, fmt.Errorf("virtual provider %q must not be empty", vpName))
		}
	}

	// Validate virtual keys.
	seenKeySecrets := make(map[string]string)
	for id, vk := range cfg.VirtualKeys {
		if strings.EqualFold(id, "all") {
			errs = append(errs, fmt.Errorf("virtual_keys.%s: virtual key ID 'all' is reserved for routing rule scope", id))
		}
		if vk == nil || strings.TrimSpace(vk.Key) == "" {
			errs = append(errs, fmt.Errorf("virtual_keys.%s: key must not be empty", id))
			continue
		}
		if prev, dup := seenKeySecrets[vk.Key]; dup {
			errs = append(errs, fmt.Errorf("virtual_keys.%s: duplicate secret key shared with %q", id, prev))
		}
		seenKeySecrets[vk.Key] = id
		for _, pat := range vk.AllowedModels {
			if _, err := glob.Compile(pat); err != nil {
				errs = append(errs, fmt.Errorf("virtual_keys.%s: invalid allowed_models glob %q: %w", id, pat, err))
			}
		}
	}

	// Build virtual model index for reference validation & cycle detection.
	vmIndex := make(map[string]*VirtualModel)
	for vpName, vp := range cfg.VirtualProviders {
		if vp == nil {
			continue
		}
		for mName, vm := range vp.Models {
			fullID := vpName + "/" + mName
			if vm == nil {
				errs = append(errs, fmt.Errorf("virtual model %q must not be empty", fullID))
				continue
			}
			vmIndex[fullID] = vm
		}
	}

	// Helper: validate a target reference string.
	validateTarget := func(ctx string, raw string, allowSimpleVirtual bool) {
		ref, err := ParseModelRef(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", ctx, err))
			return
		}
		if _, isReal := cfg.Providers[ref.Provider]; isReal {
			return
		}
		vm, isVirtual := vmIndex[ref.String()]
		if !isVirtual {
			errs = append(errs, fmt.Errorf("%s: unknown provider or virtual model %q", ctx, raw))
			return
		}
		if vm.Type == "simple" && !allowSimpleVirtual {
			errs = append(errs, fmt.Errorf("%s: cannot reference simple virtual model %q as a target (use YAML anchor/alias on its route block instead)", ctx, raw))
		}
	}

	// Helper: validate local_fallback (must point to a local: true real provider).
	validateLocalFallback := func(ctx string, raw string) {
		if raw == "" {
			return
		}
		ref, err := ParseModelRef(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s.local_fallback: %w", ctx, err))
			return
		}
		p, isReal := cfg.Providers[ref.Provider]
		if !isReal {
			errs = append(errs, fmt.Errorf("%s.local_fallback: %q must reference a real local provider", ctx, raw))
			return
		}
		if !p.Local {
			errs = append(errs, fmt.Errorf("%s.local_fallback: provider %q has local=false; local_fallback must point to a local: true provider", ctx, ref.Provider))
		}
	}

	// Helper: validate a RouteSpec.
	validateRoute := func(ctx string, r *RouteSpec, allowSimpleVirtual bool) {
		if r == nil || strings.TrimSpace(r.Target) == "" {
			errs = append(errs, fmt.Errorf("%s: target is required", ctx))
			return
		}
		validateTarget(ctx+".target", r.Target, allowSimpleVirtual)
		validateLocalFallback(ctx, r.LocalFallback)
		if len(r.Fallbacks) > 0 {
			sum := 0
			for i, fb := range r.Fallbacks {
				fbCtx := fmt.Sprintf("%s.fallbacks[%d]", ctx, i)
				validateTarget(fbCtx, fb.Target, allowSimpleVirtual)
				if fb.Weight <= 0 {
					errs = append(errs, fmt.Errorf("%s: weight must be > 0, got %d", fbCtx, fb.Weight))
				}
				sum += fb.Weight
			}
			if sum != 100 {
				errs = append(errs, fmt.Errorf("%s.fallbacks: weights must sum to 100, got %d", ctx, sum))
			}
		}
	}

	// Validate top-level routing rules & catch_all.
	celEnv, err := NewRoutingCELEnv()
	if err != nil {
		return fmt.Errorf("init CEL environment: %w", err)
	}
	for i, rule := range cfg.Routing.Rules {
		rCtx := fmt.Sprintf("routing.rules[%d](%s)", i, rule.Name)
		if rule.When == "" {
			errs = append(errs, fmt.Errorf("%s: 'when' CEL expression is required", rCtx))
		} else if err := ValidateCELExpr(celEnv, rule.When); err != nil {
			errs = append(errs, fmt.Errorf("%s: invalid CEL expression %q: %w", rCtx, rule.When, err))
		}
		if !rule.Scope.All {
			for _, vkID := range rule.Scope.Keys {
				if _, ok := cfg.VirtualKeys[vkID]; !ok {
					errs = append(errs, fmt.Errorf("%s: scope references unknown virtual key %q", rCtx, vkID))
				}
			}
		}
		validateTarget(rCtx+".target", rule.Target, true)
	}
	if cfg.Routing.CatchAll != "" {
		validateTarget("routing.catch_all", cfg.Routing.CatchAll, true)
	}

	// Validate virtual models.
	for fullID, vm := range vmIndex {
		if vm.ResponseModelMode != "" && vm.ResponseModelMode != "requested" && vm.ResponseModelMode != "upstream" {
			errs = append(errs, fmt.Errorf("virtual model %q: response_model_mode must be 'requested' or 'upstream'", fullID))
		}
		errs = append(errs, ValidateCapabilities(fmt.Sprintf("virtual model %q: capabilities", fullID), vm.Capabilities)...)
		switch vm.Type {
		case "simple":
			validateRoute(fullID+".route", vm.Route, false)
			if vm.CapabilitiesFrom != "" {
				validateCapabilitiesFrom(fullID, vm, nil, cfg.Providers, vmIndex, &errs)
			}
		case "complex":
			if vm.Classifier == nil || vm.Classifier.Target == "" {
				errs = append(errs, fmt.Errorf("virtual model %q: complex model requires classifier.target", fullID))
			} else {
				validateRoute(fullID+".classifier", vm.Classifier, false)
			}
			if vm.CatchAll == nil || vm.CatchAll.Target == "" {
				errs = append(errs, fmt.Errorf("virtual model %q: complex model requires catch_all.target", fullID))
			} else {
				validateRoute(fullID+".catch_all", vm.CatchAll, false)
			}
			if len(vm.Classes) < 2 {
				errs = append(errs, fmt.Errorf("virtual model %q: complex model requires at least 2 classes (n > 1), got %d", fullID, len(vm.Classes)))
			}
			seenClassNames := make(map[string]struct{})
			for i, cls := range vm.Classes {
				cCtx := fmt.Sprintf("%s.classes[%d]", fullID, i)
				if strings.TrimSpace(cls.Name) == "" {
					errs = append(errs, fmt.Errorf("%s: name is required", cCtx))
				} else {
					if cls.Name == "bail_out" || cls.Name == "catch_all" {
						errs = append(errs, fmt.Errorf("%s: class name %q is reserved", cCtx, cls.Name))
					}
					if strings.ContainsRune(cls.Name, '/') {
						errs = append(errs, fmt.Errorf("%s: class name %q must not contain '/'", cCtx, cls.Name))
					}
					if _, dup := seenClassNames[cls.Name]; dup {
						errs = append(errs, fmt.Errorf("%s: duplicate class name %q", cCtx, cls.Name))
					}
					seenClassNames[cls.Name] = struct{}{}
				}
				if len(cls.Signals) == 0 {
					errs = append(errs, fmt.Errorf("%s(%s): at least one signal is required", cCtx, cls.Name))
				}
				if len(cls.Examples) == 0 {
					errs = append(errs, fmt.Errorf("%s(%s): at least one example is required", cCtx, cls.Name))
				}
				validateRoute(cCtx+".route", cls.Route, false)
			}
			if vm.CapabilitiesFrom != "" {
				validateCapabilitiesFrom(fullID, vm, seenClassNames, cfg.Providers, vmIndex, &errs)
			}
		default:
			errs = append(errs, fmt.Errorf("virtual model %q: invalid type %q (expected 'simple' or 'complex')", fullID, vm.Type))
		}
	}

	// Static DFS cycle detection & max nesting depth over virtual model DAG.
	if err := validateDAG(vmIndex, cfg.Server.MaxNestingDepth); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, validateCapabilitiesCycles(vmIndex)...)
	errs = append(errs, validateVirtualDialects(cfg)...)

	return errors.Join(errs...)
}

const (
	// MinSessionSecretBytes is the minimum decoded entropy required for
	// dashboard.session_secret.
	MinSessionSecretBytes = 32
	// MinDashboardSessionTTL is the shortest permitted dashboard.session_ttl
	// (matching the Unix-second resolution of cookie EXP/IAT claims).
	MinDashboardSessionTTL = time.Second
	// MaxDashboardSessionTTL is the longest permitted dashboard.session_ttl (7d).
	MaxDashboardSessionTTL = 7 * 24 * time.Hour
)

// ValidateCapabilityLevels validates the configured thinking_levels set:
// every entry must name a canonical thinking level (see internal/thinking for
// the scale), the list may not be empty (omit it to leave the set unknown), and
// it must carry at least one level other than "none" — a none-only set declares
// no usable level, yet suppresses translation's default clamp. Valid sets are
// normalized in place (case-folded, deduplicated, trimmed, sorted on the scale)
// so everything downstream — /v1/models marv_capabilities included — sees the
// clean ordered set rather than the raw YAML text.
func ValidateCapabilityLevels(path string, caps *Capabilities) []error {
	if caps == nil || caps.ThinkingLevels == nil {
		return nil
	}
	normalized, err := thinking.Normalize(caps.ThinkingLevels)
	if err != nil {
		return []error{fmt.Errorf("%s: %w", path, err)}
	}
	// Side-effect free on every failure path: caps keeps its original slice so a
	// rejected struct stays byte-for-byte rejected (and re-validating it reproduces
	// the same errors). Only an accepted set replaces the raw YAML text.
	if len(normalized) == 0 {
		return []error{fmt.Errorf("%s: thinking_levels must not be empty (omit it to leave the level set unknown)", path)}
	}
	for _, l := range normalized {
		if l != "none" {
			caps.ThinkingLevels = normalized
			return nil
		}
	}
	return []error{fmt.Errorf("%s: thinking_levels must include at least one level other than \"none\" (a none-only set declares no usable level)", path)}
}

// ValidateCapabilities validates one capabilities block: thinking_levels (see
// ValidateCapabilityLevels) plus the request-form and Responses API fields.
// thinking_form and output_limit_field must name a known form, and every
// hosted_tools entry must be a tool type ([a-z0-9_]) other than "function" and
// "custom", which are client-executed and never need declaring. Accepted
// values are normalized in place (trimmed, lowercased; hosted_tools also
// deduplicated and sorted); a rejected field is left as written.
func ValidateCapabilities(path string, caps *Capabilities) []error {
	if caps == nil {
		return nil
	}
	errs := ValidateCapabilityLevels(path, caps)
	if caps.ThinkingForm != "" {
		switch f := strings.ToLower(strings.TrimSpace(caps.ThinkingForm)); f {
		case ThinkingFormAdaptive, ThinkingFormManual, ThinkingFormNone:
			caps.ThinkingForm = f
		default:
			errs = append(errs, fmt.Errorf("%s: thinking_form %q must be %q, %q or %q", path, caps.ThinkingForm, ThinkingFormAdaptive, ThinkingFormManual, ThinkingFormNone))
		}
	}
	if caps.OutputLimitField != "" {
		switch f := strings.ToLower(strings.TrimSpace(caps.OutputLimitField)); f {
		case OutputLimitMaxTokens, OutputLimitMaxCompletionTokens:
			caps.OutputLimitField = f
		default:
			errs = append(errs, fmt.Errorf("%s: output_limit_field %q must be %q or %q", path, caps.OutputLimitField, OutputLimitMaxTokens, OutputLimitMaxCompletionTokens))
		}
	}
	if caps.HostedTools != nil {
		normalized := make([]string, 0, len(*caps.HostedTools))
		ok := true
		for _, raw := range *caps.HostedTools {
			t := strings.ToLower(strings.TrimSpace(raw))
			switch {
			case !hostedToolTypeRe.MatchString(t):
				errs = append(errs, fmt.Errorf("%s: hosted_tools entry %q is not a tool type (letters, digits and underscores)", path, raw))
				ok = false
			case t == "function" || t == "custom":
				errs = append(errs, fmt.Errorf("%s: hosted_tools entry %q is not a hosted tool: function and custom tools run on the client and need no declaration", path, raw))
				ok = false
			case !slices.Contains(normalized, t):
				normalized = append(normalized, t)
			}
		}
		if ok {
			slices.Sort(normalized)
			caps.HostedTools = &normalized
		}
	}
	return errs
}

var hostedToolTypeRe = regexp.MustCompile(`^[a-z0-9]+(_[a-z0-9]+)*$`)

// validateDashboard checks the opt-in read-only SSO admin dashboard config.
// All checks fail closed: an enabled dashboard requires an explicit public
// origin, GitHub OAuth credentials, a high-entropy session-encryption secret,
// bounded session_ttl, and at least one explicit allow-list entry.
func validateDashboard(d DashboardConfig, hasPlaceholderEnv bool) error {
	var errs []error

	if strings.TrimSpace(d.BaseURL) != "" {
		parsed, err := url.Parse(d.BaseURL)
		switch {
		case err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "":
			errs = append(errs, fmt.Errorf("dashboard.base_url must be an absolute http:// or https:// URL, got %q", d.BaseURL))
		case parsed.User != nil:
			errs = append(errs, errors.New("dashboard.base_url must not contain userinfo credentials"))
		case parsed.RawQuery != "" || parsed.Fragment != "":
			errs = append(errs, errors.New("dashboard.base_url must be an origin without a query or fragment"))
		case strings.TrimSuffix(parsed.Path, "/") != "":
			errs = append(errs, fmt.Errorf("dashboard.base_url must be an origin without a path (marv serves the dashboard at %s://<host>/dashboard/), got path %q", parsed.Scheme, parsed.Path))
		case parsed.Scheme == "http" && !isLoopbackHost(parsed.Hostname()):
			errs = append(errs, fmt.Errorf("dashboard.base_url %q uses http:// for a non-loopback host, which would send the dashboard session cookie in clear text; use https://", d.BaseURL))
		}
	}
	if d.Enabled || d.SessionTTL.Duration != 0 {
		switch {
		case d.SessionTTL.Duration < MinDashboardSessionTTL:
			errs = append(errs, fmt.Errorf("dashboard.session_ttl must be >= %s, got %s", MinDashboardSessionTTL, d.SessionTTL.Duration))
		case d.SessionTTL.Duration > MaxDashboardSessionTTL:
			errs = append(errs, fmt.Errorf("dashboard.session_ttl must be <= %s (7d), got %s", MaxDashboardSessionTTL, d.SessionTTL.Duration))
		}
	}
	if len(d.AllowedUsers)+len(d.AllowedOrgs) == 0 && d.Enabled {
		errs = append(errs, errors.New("dashboard.enabled requires at least one entry in dashboard.allowed_users or dashboard.allowed_orgs"))
	}
	for i, u := range d.AllowedUsers {
		if strings.TrimSpace(u) == "" {
			errs = append(errs, fmt.Errorf("dashboard.allowed_users[%d] must not be empty", i))
		}
	}
	for i, o := range d.AllowedOrgs {
		if strings.TrimSpace(o) == "" {
			errs = append(errs, fmt.Errorf("dashboard.allowed_orgs[%d] must not be empty", i))
		}
	}
	if d.Enabled {
		if strings.TrimSpace(d.BaseURL) == "" {
			errs = append(errs, errors.New("dashboard.base_url is required when dashboard.enabled (the exact public origin of the OAuth callback, e.g. https://marv.example.com)"))
		}
		if strings.TrimSpace(d.GitHub.ClientID) == "" {
			errs = append(errs, errors.New("dashboard.github.client_id is required when dashboard.enabled"))
		}
		if strings.TrimSpace(d.GitHub.ClientSecret) == "" {
			errs = append(errs, errors.New("dashboard.github.client_secret is required when dashboard.enabled"))
		}
		// The session cookie is sealed with a key derived from this secret, and
		// an unauthenticated endpoint hands out a sealed ciphertext for offline
		// guessing, so a human-chosen passphrase is not enough entropy. Require a
		// base64 value decoding to at least 32 random bytes.
		//
		// During `-validate -allow-missing-env` dry-run linting, an unresolved
		// `${env.VAR}` expands to `placeholder-VAR` (and cmd/marv refuses to
		// serve any config with HasPlaceholderEnv). Exempt only that exact
		// placeholder shape while still rejecting hardcoded invalid secrets.
		if !isEnvPlaceholderSecret(d.SessionSecret, hasPlaceholderEnv) {
			if _, err := DecodeSessionSecret(d.SessionSecret); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func isEnvPlaceholderSecret(raw string, hasPlaceholderEnv bool) bool {
	if !hasPlaceholderEnv {
		return false
	}
	trimmed := strings.TrimSpace(raw)
	return strings.HasPrefix(trimmed, "placeholder-") && len(trimmed) > len("placeholder-")
}

// DecodeSessionSecret decodes a base64 session secret (standard, URL, or raw
// variants, padded or unpadded) and enforces the minimum 32-byte entropy floor.
func DecodeSessionSecret(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("dashboard.session_secret must be a base64-encoded random secret of at least 32 bytes when dashboard.enabled (generate one with `openssl rand -base64 32` or `head -c32 /dev/urandom | base64`)")
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding,
		base64.URLEncoding, base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(raw); err == nil {
			if len(b) < MinSessionSecretBytes {
				return nil, fmt.Errorf("dashboard.session_secret must decode to at least %d bytes of entropy when dashboard.enabled (got %d); generate one with `openssl rand -base64 32`", MinSessionSecretBytes, len(b))
			}
			return b, nil
		}
	}
	return nil, errors.New("dashboard.session_secret must be a base64-encoded random secret of at least 32 bytes when dashboard.enabled (generate one with `openssl rand -base64 32` or `head -c32 /dev/urandom | base64`)")
}

// isLoopbackHost reports whether a bare hostname refers to this host only.
func isLoopbackHost(host string) bool {
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// IsLoopbackListenAddr reports whether a host:port listen address is strictly
// bound to a loopback interface (localhost, 127.0.0.0/8, or ::1).
func IsLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// NewRoutingCELEnv returns the standard CEL environment used by top-level routing rules.
func NewRoutingCELEnv() (*cel.Env, error) {
	return cel.NewEnv(
		cel.Variable("model", cel.StringType),
		cel.Variable("virtual_key", cel.StringType),
		cel.Variable("headers", cel.MapType(cel.StringType, cel.StringType)),
		cel.Variable("local_only", cel.BoolType),
		// The request's dialect: "openai" (/v1/chat/completions, /v1/responses),
		// "anthropic" (/v1/messages) or "typesafe" (/v1/systemone).
		cel.Variable("dialect", cel.StringType),
	)
}

// ValidateCELExpr compiles and type-checks a CEL expression, verifying it evaluates to bool.
func ValidateCELExpr(env *cel.Env, expr string) error {
	ast, iss := env.Compile(expr)
	if iss != nil && iss.Err() != nil {
		return iss.Err()
	}
	if ast.OutputType() != cel.BoolType {
		return fmt.Errorf("expression must evaluate to bool, got %s", ast.OutputType())
	}
	return nil
}

func validateDAG(vmIndex map[string]*VirtualModel, maxDepth int) error {
	// Collect outgoing virtual-model edges for each virtual model.
	edges := make(map[string][]string, len(vmIndex))
	addEdge := func(from, target string) {
		if _, ok := vmIndex[target]; ok {
			edges[from] = append(edges[from], target)
		}
	}
	addRouteEdges := func(from string, r *RouteSpec) {
		if r == nil {
			return
		}
		addEdge(from, r.Target)
		addEdge(from, r.LocalFallback)
		for _, fb := range r.Fallbacks {
			addEdge(from, fb.Target)
		}
	}

	for id, vm := range vmIndex {
		addRouteEdges(id, vm.Route)
		addRouteEdges(id, vm.Classifier)
		addRouteEdges(id, vm.CatchAll)
		for _, cls := range vm.Classes {
			addRouteEdges(id, cls.Route)
		}
	}

	// 0 = unvisited, 1 = on recursion stack, 2 = fully checked (memoized max depth)
	state := make(map[string]int, len(vmIndex))
	depthMemo := make(map[string]int, len(vmIndex))

	var dfs func(node string, path []string) (int, error)
	dfs = func(node string, path []string) (int, error) {
		if state[node] == 1 {
			cycle := append(append([]string(nil), path...), node)
			return 0, fmt.Errorf("routing cycle detected: %s", strings.Join(cycle, " -> "))
		}
		if state[node] == 2 {
			return depthMemo[node], nil
		}

		state[node] = 1
		path = append(path, node)
		maxChild := 0
		for _, next := range edges[node] {
			d, err := dfs(next, path)
			if err != nil {
				return 0, err
			}
			if d+1 > maxChild {
				maxChild = d + 1
			}
		}
		state[node] = 2
		depthMemo[node] = maxChild

		if maxChild > maxDepth {
			return maxChild, fmt.Errorf("virtual model %q exceeds server.max_nesting_depth (%d > %d)", node, maxChild, maxDepth)
		}
		return maxChild, nil
	}

	for id := range vmIndex {
		if state[id] == 0 {
			if _, err := dfs(id, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateQueueDepth checks the raw queue-depth fields at path, then the thresholds that
// are actually in force once defaults and gpu_pool inheritance are applied, so a close
// inherited from (or defaulted against) another level cannot end up >= open.
func validateQueueDepth(path string, def CircuitBreakerPolicy, pool *CircuitBreakerPolicy) []error {
	var errs []error
	raw := def
	if pool != nil {
		raw = *pool
	}
	if raw.QueueDepthOpen != nil && *raw.QueueDepthOpen < 0 {
		errs = append(errs, fmt.Errorf("%s.queue_depth_open must be >= 0 (0 disables), got %d", path, *raw.QueueDepthOpen))
	}
	if raw.QueueDepthClose != nil && *raw.QueueDepthClose < 0 {
		errs = append(errs, fmt.Errorf("%s.queue_depth_close must be >= 0, got %d", path, *raw.QueueDepthClose))
	}
	if len(errs) > 0 {
		return errs
	}
	open, closeAt := EffectiveQueueDepth(def, pool)
	if open > 0 && closeAt >= open {
		errs = append(errs, fmt.Errorf("%s: effective queue_depth_close (%d) must be < queue_depth_open (%d); unset values default to queue_depth_open %d and queue_depth_close = open/2", path, closeAt, open, DefaultQueueDepthOpen))
	}
	return errs
}

// validateCapabilitiesFrom checks VirtualModel.CapabilitiesFrom. Complex models
// accept "catch_all", any declared class name, or a canonical `<provider>/<model>`
// target (real or another virtual model). Simple models accept a canonical
// `<provider>/<model>` target. Self-references are rejected; indirect cycles are
// caught by validateCapabilitiesCycles.
func validateCapabilitiesFrom(
	fullID string,
	vm *VirtualModel,
	classNames map[string]struct{},
	providers map[string]*ProviderConfig,
	vmIndex map[string]*VirtualModel,
	errs *[]error,
) {
	raw := vm.CapabilitiesFrom
	if strings.TrimSpace(raw) == "" {
		*errs = append(*errs, fmt.Errorf("virtual model %q: capabilities_from must not be whitespace", fullID))
		return
	}
	if vm.Type == "complex" {
		if raw == "catch_all" {
			return
		}
		if _, ok := classNames[raw]; ok {
			return
		}
	}
	ref, err := ParseModelRef(raw)
	if err != nil {
		if vm.Type == "complex" {
			*errs = append(*errs, fmt.Errorf("virtual model %q: capabilities_from %q must be a class name, \"catch_all\", or a valid <provider>/<model> reference", fullID, raw))
		} else {
			*errs = append(*errs, fmt.Errorf("virtual model %q: capabilities_from %q must be a valid <provider>/<model> reference", fullID, raw))
		}
		return
	}
	if ref.String() == fullID {
		*errs = append(*errs, fmt.Errorf("virtual model %q: capabilities_from cannot reference itself", fullID))
		return
	}
	if _, isReal := providers[ref.Provider]; isReal {
		return
	}
	if _, isVirtual := vmIndex[ref.String()]; isVirtual {
		return
	}
	*errs = append(*errs, fmt.Errorf("virtual model %q: capabilities_from references unknown provider or virtual model %q", fullID, raw))
}

// validateCapabilitiesCycles detects every cycle in the virtual model
// capability inheritance graph (formed via default targets and/or explicit
// capabilities_from). IDs are traversed in sorted order so reported cycle paths
// are deterministic, and all independent cycles are accumulated into the
// returned error slice.
func validateCapabilitiesCycles(vmIndex map[string]*VirtualModel) []error {
	ids := make([]string, 0, len(vmIndex))
	for id := range vmIndex {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	// 0 = unvisited, 1 = on recursion stack, 2 = finished
	state := make(map[string]int, len(vmIndex))
	var errs []error

	var dfs func(node string, path []string)
	dfs = func(node string, path []string) {
		if state[node] == 1 {
			start := 0
			for i, p := range path {
				if p == node {
					start = i
					break
				}
			}
			cycle := append(append([]string(nil), path[start:]...), node)
			errs = append(errs, fmt.Errorf("virtual model %q: capability inheritance cycle detected: %s", node, strings.Join(cycle, " -> ")))
			return
		}
		if state[node] == 2 {
			return
		}
		state[node] = 1
		path = append(path, node)
		if vm := vmIndex[node]; vm != nil {
			next := vm.ResolveCapabilitiesTarget()
			if _, isVM := vmIndex[next]; isVM {
				dfs(next, path)
			}
		}
		state[node] = 2
	}

	for _, id := range ids {
		if state[id] == 0 {
			dfs(id, nil)
		}
	}
	return errs
}

// knownDialect reports whether d is a wire dialect marv can speak to an upstream.
func knownDialect(d string) bool {
	return d == "openai" || d == "anthropic" || d == DialectTypeSafe
}
