package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
)

const (
	countTokensPath    = "/v1/messages/count_tokens"
	countTokensDialect = "anthropic"
	// countTokensMaxResponseBytes caps a token-count answer, which is a few bytes of JSON.
	countTokensMaxResponseBytes = 64 * 1024
	// maxCountTokensTimeout caps the upstream count attempt (and is the bound when
	// server.timeouts.ttft is unset). Clients usually block on the count before sending
	// the real request, and tokenising answers in well under a second, so a hung
	// upstream should give way to marv's estimate quickly rather than after a full TTFT.
	maxCountTokensTimeout = 5 * time.Second
)

// countTokensTimeout bounds the upstream count attempt: min(ttft, maxCountTokensTimeout).
func countTokensTimeout(ttft time.Duration) time.Duration {
	if ttft <= 0 || ttft > maxCountTokensTimeout {
		return maxCountTokensTimeout
	}
	return ttft
}

// Token-count header values and metric labels.
const (
	tokenCountUpstream  = "upstream"
	tokenCountEstimated = "estimated"
)

// handleCountTokens serves POST /v1/messages/count_tokens.
//
// It authenticates and resolves the model exactly like /v1/messages (virtual key,
// allowed_models, rules, catch_all, :local-only pruning) but never invokes the LLM
// classifier (a complex virtual model resolves to its catch_all) and never reads or
// writes a sticky-session pin. The request goes to the first candidate that speaks
// Anthropic natively and is not drained or circuit-broken. If there is none, or that
// upstream cannot answer (404/405, auth, 429, 5xx, timeout, malformed body), marv
// answers 200 with its own estimate. X-Marv-Token-Count says which. Upstream
// 401/402/403 also log one WARN per provider so a broken key is noticed.
//
// Count requests do not feed circuit breakers, passive health or key quarantine, do not
// raise declared_dialect_unsupported (older servers legitimately lack this route), and
// are kept out of the routing-decision ring buffer, marv_requests_total and the latency
// histograms; marv_count_tokens_total counts them instead.
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	reqID := newRequestID()

	auth, authErr := s.router.AuthenticateWithSnapshot(extractAPIKey(r))
	if authErr != nil {
		s.telemetry.RecordCountTokens("rejected", "unauthorized")
		writeJSONError(w, http.StatusUnauthorized, authErr.Error())
		return
	}

	body, ins, ok := s.readAndInspectBody(w, r)
	if !ok {
		s.telemetry.RecordCountTokens("rejected", "bad_request")
		return
	}
	estimate := ins.Capabilities.EstimatedInputTokens

	routeReq := router.Request{
		Auth:                 auth,
		RequestedModel:       ins.Model,
		Dialect:              countTokensDialect,
		RequireNativeDialect: true,
		// SessionID deliberately empty: counting never reads or writes a sticky pin.
		Headers:        lowerHeaderMap(r.Header),
		Capabilities:   ins.Capabilities,
		SkipClassifier: true,
	}
	dec, routeErr := s.router.Route(r.Context(), routeReq)
	logCount := func(source, reason string, cand *router.ResolvedTarget) {
		s.telemetry.RecordCountTokens(source, reason)
		attrs := []any{"request_id", reqID, "virtual_key", auth.VirtualKeyID, "requested_model", ins.Model, "source", source, "reason", reason}
		if dec != nil {
			attrs = append(attrs, "route_model", dec.RouteModel, "local_only", dec.LocalOnly)
		}
		if cand != nil {
			attrs = append(attrs, "upstream_provider", cand.ProviderID, "upstream_model", cand.UpstreamModel)
		}
		s.logger.Debug("count_tokens", attrs...)
	}

	if routeErr != nil {
		if countTokensRelaysRoutingError(routeErr) {
			logCount("rejected", "routing", nil)
			setMarvRouteHeaders(w.Header(), reqID, dec)
			writeJSONError(w, mapRoutingErrorStatus(routeErr), routeErr.Error())
			return
		}
		// Nothing eligible speaks Anthropic (or is healthy/capable): counting needs no
		// upstream, so answer from the estimator rather than failing the request.
		logCount(tokenCountEstimated, "no_candidate", nil)
		writeEstimatedCount(w, reqID, dec, estimate)
		return
	}

	cand, guardErr := s.pickCountTokensCandidate(r.Context(), routeReq, dec)
	if guardErr != nil {
		logCount("rejected", "local_only_guard", nil)
		setMarvRouteHeaders(w.Header(), reqID, dec)
		writeJSONError(w, http.StatusForbidden, guardErr.Error())
		return
	}
	if cand == nil {
		logCount(tokenCountEstimated, "no_candidate", nil)
		writeEstimatedCount(w, reqID, dec, estimate)
		return
	}

	rewritten, err := rewriteJSONModel(body, cand.UpstreamModel)
	if err != nil {
		logCount("rejected", "bad_request", cand)
		writeJSONError(w, http.StatusBadRequest, "failed to rewrite model field")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), countTokensTimeout(s.ttftTTL))
	defer cancel()

	upstreamURL := cand.ProviderCfg.BaseURLFor(countTokensDialect) + countTokensPath
	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL, bytes.NewReader(rewritten))
	if err != nil {
		logCount(tokenCountEstimated, "transport_error", cand)
		writeEstimatedCount(w, reqID, dec, estimate)
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	copyAnthropicHeaders(upReq.Header, r.Header)
	upKey, _ := s.catalog.SelectKeyWithIndex(cand.ProviderID)
	setUpstreamKey(upReq.Header, cand.ProviderCfg, countTokensDialect, upKey)

	upResp, err := s.nonStreamClient.Do(upReq)
	if err != nil {
		if r.Context().Err() != nil {
			logCount("aborted", "client_disconnected", cand)
			return
		}
		logCount(tokenCountEstimated, "transport_error", cand)
		writeEstimatedCount(w, reqID, dec, estimate)
		return
	}
	respBody, readErr := io.ReadAll(io.LimitReader(upResp.Body, countTokensMaxResponseBytes+1))
	upResp.Body.Close()
	if readErr != nil || len(respBody) > countTokensMaxResponseBytes {
		if r.Context().Err() != nil {
			logCount("aborted", "client_disconnected", cand)
			return
		}
		logCount(tokenCountEstimated, "invalid_response", cand)
		writeEstimatedCount(w, reqID, dec, estimate)
		return
	}

	status := upResp.StatusCode
	switch {
	case status >= 200 && status < 300:
		if !isTokenCountBody(respBody) {
			logCount(tokenCountEstimated, "invalid_response", cand)
			writeEstimatedCount(w, reqID, dec, estimate)
			return
		}
		logCount(tokenCountUpstream, "ok", cand)
	case countTokensRelaysUpstreamStatus(status):
		// The upstream understood the route and rejected the request itself: relay it so
		// the caller sees the real problem rather than a count for an invalid request.
		logCount(tokenCountUpstream, "client_error", cand)
	default:
		if isUpstreamCredentialStatus(status) {
			s.noteCountTokensCredentialFailure(cand.ProviderID, status, upstreamHost(upstreamURL))
		}
		logCount(tokenCountEstimated, "upstream_"+strconv.Itoa(status), cand)
		writeEstimatedCount(w, reqID, dec, estimate)
		return
	}

	copySafeResponseHeaders(w.Header(), upResp.Header)
	setMarvHeaders(w.Header(), reqID, cand.CanonicalID, dec)
	w.Header().Set("X-Marv-Token-Count", tokenCountUpstream)
	w.WriteHeader(status)
	_, _ = w.Write(respBody)
}

// pickCountTokensCandidate walks the dispatch plan (resolving deferred virtual-model
// fallbacks, which never classify because routeReq.SkipClassifier is set) and returns the
// first concrete target that speaks Anthropic natively and is not drained, saturated or
// circuit-broken. It returns (nil, nil) when there is none. A :local-only decision whose
// candidate is not local returns an error: the same hard pre-egress guard as inference.
func (s *Server) pickCountTokensCandidate(ctx context.Context, routeReq router.Request, dec *router.Decision) (*router.ResolvedTarget, error) {
	queue := append([]router.PlanStep(nil), dec.Plan...)
	breaker := s.router.Breaker()
	for len(queue) > 0 {
		step := queue[0]
		queue = queue[1:]
		if step.Deferred != nil {
			expanded, err := s.router.ResolveDeferred(ctx, routeReq, dec, step.Deferred)
			if err != nil {
				continue
			}
			queue = append(expanded, queue...)
			continue
		}
		if step.Target == nil || step.Target.ProviderCfg == nil {
			continue
		}
		cand := step.Target
		// HARD PRE-EGRESS PRIVACY INVARIANT (defense-in-depth, spec §2.7).
		if dec.LocalOnly && (!cand.Local || !cand.ProviderCfg.Local) {
			return nil, errors.New("pre-egress local-only invariant violation")
		}
		if !cand.ProviderCfg.Speaks(countTokensDialect) {
			continue
		}
		if breaker != nil {
			if ok, _ := breaker.Allow(cand.CanonicalID, cand.ProviderID, cand.ProviderCfg); !ok {
				continue
			}
		}
		return cand, nil
	}
	return nil, nil
}

// countTokensRelaysRoutingError reports whether a routing error is a policy or request
// error the caller must see (same status as /v1/messages) rather than a lack of eligible
// targets, which the estimator can answer.
func countTokensRelaysRoutingError(err error) bool {
	return errors.Is(err, router.ErrUnauthorized) ||
		errors.Is(err, router.ErrModelNotAllowed) ||
		errors.Is(err, router.ErrLocalOnlyViolation) ||
		errors.Is(err, router.ErrModelNotFound) ||
		errors.Is(err, config.ErrUnknownModifier)
}

// countTokensRelaysUpstreamStatus reports whether an upstream status means the request
// itself is invalid. Everything else that is not 2xx (404/405 for a missing route,
// 401/402/403 for marv's own credentials, 408/429/5xx/529 for availability) falls back
// to the estimate.
func countTokensRelaysUpstreamStatus(status int) bool {
	return status == http.StatusBadRequest ||
		status == http.StatusRequestEntityTooLarge ||
		status == http.StatusUnprocessableEntity
}

func isUpstreamCredentialStatus(status int) bool {
	return isKeyAuthStatus(status) || status == http.StatusForbidden
}

// noteCountTokensCredentialFailure warns once per provider when the upstream rejects
// marv's own credentials on a count request. The count still falls back to the estimate
// and this route still feeds no passive health or key quarantine, so without the warning
// a broken key would only show up as silently estimated counts. Never logs the key or body.
func (s *Server) noteCountTokensCredentialFailure(providerID string, status int, host string) {
	if _, seen := s.countAuthWarned.LoadOrStore(providerID, struct{}{}); seen {
		return
	}
	s.logger.Warn("count_tokens_upstream_auth_failed",
		"provider", providerID,
		"status", status,
		"upstream_host", host,
		"hint", "the upstream rejected marv's key for this provider on /v1/messages/count_tokens; counts fall back to marv's estimate until the key is fixed (logged once per provider)",
	)
}

func isTokenCountBody(b []byte) bool {
	var v struct {
		InputTokens *int `json:"input_tokens"`
	}
	return json.Unmarshal(b, &v) == nil && v.InputTokens != nil && *v.InputTokens >= 0
}

func writeEstimatedCount(w http.ResponseWriter, reqID string, dec *router.Decision, n int) {
	if n < 0 {
		n = 0
	}
	setMarvRouteHeaders(w.Header(), reqID, dec)
	w.Header().Set("X-Marv-Token-Count", tokenCountEstimated)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]int{"input_tokens": n})
}
