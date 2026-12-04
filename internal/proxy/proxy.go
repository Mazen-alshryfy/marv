package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/control"
	"github.com/mwpastore/marv/internal/dashboard"
	"github.com/mwpastore/marv/internal/dialect"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
	"github.com/mwpastore/marv/internal/tokenest"
)

const (
	maxRequestBodyBytes  = 32 * 1024 * 1024 // 32 MiB
	maxResponseBodyBytes = 32 * 1024 * 1024 // 32 MiB
)

var (
	errStreamIdleTimeout = errors.New("upstream SSE stream idle timeout exceeded")
	errTTFTTimeout       = errors.New("upstream time-to-first-token timeout exceeded")
	errModelKeyNotFound  = errors.New("top-level model field not found")
	errDuplicateJSONKey  = errors.New("duplicate top-level JSON key")
)

// Server wires the inference data plane and isolated admin control plane.
type Server struct {
	router          *router.Router
	catalog         *catalog.Catalog
	estimator       *tokenest.Estimator
	telemetry       *telemetry.Collector
	control         *control.Manager
	dialectWarned   sync.Map // provider+dialect pairs already warned about
	countAuthWarned sync.Map // providers already warned about for a count_tokens 401/402/403
	// logger carries count_tokens logs; New sets slog.Default() and tests may replace it.
	logger          *slog.Logger
	dashboard       *dashboard.Dashboard
	streamClient    *http.Client
	nonStreamClient *http.Client
	ttftTTL         time.Duration
	ttftPer1k       time.Duration
	nonStreamTTL    time.Duration
	streamIdleTTL   time.Duration
}

// SetControlManager attaches the dynamic REST/MCP control plane to the isolated admin listener.
func (s *Server) SetControlManager(mgr *control.Manager) {
	s.control = mgr
}

// SetDashboard attaches the read-only SSO admin dashboard (paths under
// /dashboard/) to the isolated admin listener.
func (s *Server) SetDashboard(d *dashboard.Dashboard) {
	s.dashboard = d
}

// upstreamHost returns the host:port of an upstream URL for the decision record.
func upstreamHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Host
}

// noteDeclaredDialectUnsupported flags the likely cause when an upstream answers
// 404/405 to a request in a dialect it is declared to serve natively but which is
// not its primary one: the `dialects` entry is probably wrong for that server
// version. It counts every occurrence and warns once per provider and dialect.
// Primary-dialect 404s are left alone; those are ordinarily an unknown model.
func (s *Server) noteDeclaredDialectUnsupported(providerID string, p *config.ProviderConfig, dialect, upstreamURL string, status int) {
	if status != http.StatusNotFound && status != http.StatusMethodNotAllowed {
		return
	}
	if p == nil || p.Dialect == dialect {
		return
	}
	s.telemetry.RecordDeclaredDialectUnsupported(providerID, dialect, status)
	if _, seen := s.dialectWarned.LoadOrStore(providerID+"\x00"+dialect, struct{}{}); seen {
		return
	}
	slog.Warn("declared_dialect_unsupported",
		"provider", providerID,
		"dialect", dialect,
		"url", upstreamURL,
		"status", status,
		"hint", "the provider lists this dialect in `dialects` but the endpoint was not found; check that the server version serves it and that any dialect_base_urls entry is correct (an unknown model can also cause this)",
	)
}

func New(rt *router.Router, cat *catalog.Catalog, tel *telemetry.Collector) *Server {
	cfg := rt.Snapshot().Cfg
	dialFn := (&net.Dialer{
		Timeout:   cfg.Server.Timeouts.Dial.Duration,
		KeepAlive: 30 * time.Second,
	}).DialContext

	// Streaming requests enforce a token-scaled pre-commit TTFT deadline across BOTH
	// response headers AND the first SSE data event before committing status 200 downstream,
	// so ResponseHeaderTimeout stays 0 here to avoid an unscaled header-only cutoff on large prefills.
	streamTransport := &http.Transport{
		DialContext:           dialFn,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 0,
		DisableCompression:    false,
	}
	// Non-streaming requests send headers only after generation completes, so do NOT apply TTFT
	// as ResponseHeaderTimeout; rely on the much longer non_stream context budget instead.
	nonStreamTransport := &http.Transport{
		DialContext:           dialFn,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 0,
		DisableCompression:    false,
	}
	noRedirect := func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	nonStreamTTL := cfg.Server.Timeouts.NonStream.Duration
	if nonStreamTTL <= 0 {
		nonStreamTTL = 10 * time.Minute
	}
	streamIdleTTL := cfg.Server.Timeouts.StreamIdle.Duration
	if streamIdleTTL <= 0 {
		streamIdleTTL = 60 * time.Second
	}

	return &Server{
		router:          rt,
		catalog:         cat,
		estimator:       tokenest.New(),
		telemetry:       tel,
		logger:          slog.Default(),
		streamClient:    &http.Client{Transport: streamTransport, CheckRedirect: noRedirect},
		nonStreamClient: &http.Client{Transport: nonStreamTransport, CheckRedirect: noRedirect},
		ttftTTL:         cfg.Server.Timeouts.TTFT.Duration,
		ttftPer1k:       cfg.Server.Timeouts.TTFTPer1kTokens.Duration,
		nonStreamTTL:    nonStreamTTL,
		streamIdleTTL:   streamIdleTTL,
	}
}

// DataHandler returns the HTTP mux for the client-facing inference data plane.
// Also serves unauthenticated /healthz and /readyz probes so Kubernetes kubelet
// probes work without exposing the isolated admin listener.
func (s *Server) DataHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.HandleFunc("GET /v1/models", s.handleListModels)
	mux.HandleFunc("GET /v1/models/{id...}", s.handleGetModel)
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		s.handleInference(w, r, "openai", "/v1/chat/completions")
	})
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) {
		s.handleInference(w, r, "anthropic", "/v1/messages")
	})
	mux.HandleFunc("POST "+countTokensPath, s.handleCountTokens)
	return mux
}

// AdminHandler returns the HTTP mux for the isolated admin/observability listener.
func (s *Server) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	cfg := s.router.Snapshot().Cfg
	if cfg.Telemetry.Prometheus.IsEnabled() {
		mux.Handle("GET "+cfg.Telemetry.Prometheus.Path, s.telemetry.MetricsHandler())
	}
	mux.HandleFunc("GET /admin/v1/logs", s.withAdminAuth(func(w http.ResponseWriter, r *http.Request) {
		limit := 50
		if q := r.URL.Query().Get("limit"); q != "" {
			if n, err := strconv.Atoi(q); err == nil && n > 0 {
				limit = n
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ring_bytes": s.telemetry.RingBuffer().SizeBytes(),
			"entries":    s.telemetry.RingBuffer().Recent(limit),
		})
	}))
	mux.HandleFunc("GET /admin/v1/models", s.withAdminAuth(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"models": s.catalog.ListExposed(),
		})
	}))
	if s.control != nil {
		s.control.RegisterRoutes(mux, s.withAdminAuth)
	}
	// The dashboard carries its own GitHub SSO auth (it is read-only and never
	// shares the admin key or control-plane mutation surface).
	if s.dashboard != nil {
		s.dashboard.RegisterRoutes(mux)
	}
	return mux
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (s *Server) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if !s.catalog.Ready() {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"not_ready"}`))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ready"}`))
}

func (s *Server) withAdminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		adminKey := s.router.Snapshot().Cfg.Server.AdminKey
		if adminKey != "" {
			got := extractAPIKey(r)
			if subtle.ConstantTimeCompare([]byte(got), []byte(adminKey)) != 1 {
				writeJSONError(w, http.StatusUnauthorized, "invalid admin key")
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) handleInference(w http.ResponseWriter, r *http.Request, clientDialect, endpointPath string) {
	start := time.Now()
	reqID := newRequestID()

	// Authenticate once against one immutable snapshot and reuse it through routing.
	secret := extractAPIKey(r)
	auth, authErr := s.router.AuthenticateWithSnapshot(secret)
	if authErr != nil {
		writeJSONError(w, http.StatusUnauthorized, authErr.Error())
		return
	}

	body, ins, ok := s.readAndInspectBody(w, r)
	if !ok {
		return
	}
	headers := lowerHeaderMap(r.Header)

	// Only honor the namespaced X-Marv-Session-ID header (avoid generic X-Session-ID
	// collisions from unrelated proxies/SDKs); all hints are hashed in router.NormalizeSessionID.
	sessionID := headers["x-marv-session-id"]
	if sessionID == "" {
		sessionID = ins.SessionHint
	}

	routeReq := router.Request{
		Auth:           auth,
		RequestedModel: ins.Model,
		Dialect:        clientDialect,
		SessionID:      sessionID,
		Headers:        headers,
		Capabilities:   ins.Capabilities,
		PromptExcerpt:  ins.ClassifierExcerpt,
	}
	dec, routeErr := s.router.Route(r.Context(), routeReq)

	// Redact debug body if local-only is active OR if the request failed modifier parsing
	// (e.g. a typo'd `:local-onyl` where caller intended local-only privacy).
	redactDebug := auth.VirtualKey.ForceLocalOnly ||
		(dec != nil && dec.LocalOnly) ||
		errors.Is(routeErr, config.ErrUnknownModifier) ||
		strings.Contains(strings.ToLower(ins.Model), ":local")

	rec := telemetry.DecisionRecord{
		Timestamp:        start.UTC(),
		RequestID:        reqID,
		VirtualKeyID:     auth.VirtualKeyID,
		RequestedModel:   ins.Model,
		ClientDialect:    clientDialect,
		RequestBodyDebug: s.telemetry.SanitizeDebugBody(body, redactDebug, auth.VirtualKey.DebugLogging),
	}
	syncDecisionToRecord(&rec, dec)

	if routeErr != nil {
		status := mapRoutingErrorStatus(routeErr)
		rec.StatusCode = status
		rec.Error = routeErr.Error()
		rec.DurationMs = time.Since(start).Milliseconds()
		s.telemetry.RecordDecision(rec)
		setMarvRouteHeaders(w.Header(), reqID, dec)
		writeJSONError(w, status, routeErr.Error())
		return
	}

	// Execute dispatch plan lazily: concrete candidates run first; deferred virtual-model
	// fallbacks are only resolved (and classified) if earlier candidates fail pre-first-byte.
	queue := append([]router.PlanStep(nil), dec.Plan...)

	var lastErr error
	var lastRespStatus int
	var lastRespBody []byte
	var lastRespHeaders http.Header
	var lastRespDialect string
	var lastBreakerBlocked bool
	var lastBreakerRetryAfter time.Duration
	// A request-translation failure is the caller's problem only if no candidate failed
	// for a retryable reason. It therefore never displaces a retryable lastErr (transport
	// error, TTFT timeout, breaker block, ...), which keeps its 502/503/504; the 400 is
	// returned only when lastErr is still a translation failure at the end.
	// translateClientMsg is the client-facing text: dialect pair and reason, no IDs.
	var lastTranslateErr error
	var translateClientMsg string
	var lastNoTranslationErr error // candidate skipped: no translation path to its dialect
	prevCandidateID := ""
	attempts := 0

	for len(queue) > 0 {
		step := queue[0]
		queue = queue[1:]

		if step.Deferred != nil {
			expanded, expErr := s.router.ResolveDeferred(r.Context(), routeReq, dec, step.Deferred)
			syncDecisionToRecord(&rec, dec)
			if expErr != nil {
				// Record error and continue trying any remaining candidates in queue;
				// pre-egress local-only checks guard every dial.
				lastErr = expErr
				continue
			}
			// Prepend resolved steps in order so they execute before later fallbacks.
			queue = append(expanded, queue...)
			continue
		}

		if step.Target == nil {
			continue
		}
		cand := *step.Target

		if prevCandidateID != "" {
			s.telemetry.RecordFallback(prevCandidateID, cand.CanonicalID, fallbackReason(lastRespStatus, lastErr))
		}
		prevCandidateID = cand.CanonicalID

		// HARD PRE-EGRESS PRIVACY INVARIANT (defense-in-depth, spec §2.7).
		if dec.LocalOnly && (!cand.Local || cand.ProviderCfg == nil || !cand.ProviderCfg.Local) {
			rec.StatusCode = http.StatusForbidden
			rec.Error = "pre-egress local-only invariant violation"
			rec.DurationMs = time.Since(start).Milliseconds()
			s.telemetry.RecordDecision(rec)
			writeJSONError(w, http.StatusForbidden, rec.Error)
			return
		}

		// Prefer lossless same-dialect passthrough whenever the provider natively serves the
		// client's dialect; invoke cross-dialect translation only when crossing dialects.
		upstreamDialect := clientDialect
		upstreamPath := endpointPath
		if !cand.ProviderCfg.Speaks(clientDialect) {
			upstreamDialect = cand.ProviderCfg.Dialect
			if !dialect.CanTranslate(clientDialect, upstreamDialect) {
				lastErr = fmt.Errorf("cross-dialect translation (%s -> %s) unsupported for %s", clientDialect, upstreamDialect, cand.CanonicalID)
				lastNoTranslationErr = lastErr
				continue
			}
			upstreamPath = dialect.EndpointPath(upstreamDialect)
		}
		translated := upstreamDialect != clientDialect
		rec.UpstreamDialect = upstreamDialect
		rec.Translated = translated

		var rewritten []byte
		var rewriteErr error
		if translated {
			rewritten, rewriteErr = dialect.TranslateRequest(clientDialect, upstreamDialect, body, cand.UpstreamModel)
			if rewriteErr != nil {
				// Specific to this candidate's dialect: a later candidate (possibly one that
				// speaks the client's dialect natively) may still take the request unchanged.
				if lastErr == nil || lastErr == lastTranslateErr || lastErr == lastNoTranslationErr {
					lastErr = fmt.Errorf("failed to translate %s request to %s for %s: %w", clientDialect, upstreamDialect, cand.CanonicalID, rewriteErr)
					lastTranslateErr = lastErr
					translateClientMsg = fmt.Sprintf("failed to translate %s request to %s: %v", clientDialect, upstreamDialect, rewriteErr)
				}
				continue
			}
		} else {
			rewritten, rewriteErr = rewriteJSONModel(body, cand.UpstreamModel)
		}
		if rewriteErr != nil {
			rec.StatusCode = http.StatusBadRequest
			rec.Error = rewriteErr.Error()
			rec.DurationMs = time.Since(start).Milliseconds()
			s.telemetry.RecordDecision(rec)
			setMarvRouteHeaders(w.Header(), reqID, dec)
			writeJSONError(w, http.StatusBadRequest, "failed to rewrite model field")
			return
		}

		// Acquire circuit-breaker slot ONCE per candidate (outside multi-key retry loop so
		// rotating across 3 rate-limited keys on one request cannot count as 3 breaker errors).
		breaker := s.router.Breaker()
		var brkTok router.AcquireToken
		if breaker != nil {
			var ok bool
			var reason string
			var retryAfter time.Duration
			brkTok, ok, reason, retryAfter = breaker.AcquireTokenWithRetryAfter(cand.CanonicalID, cand.ProviderID, cand.ProviderCfg)
			if !ok {
				lastErr = fmt.Errorf("circuit breaker blocked %s: %s", cand.CanonicalID, reason)
				lastBreakerBlocked = true
				if retryAfter > lastBreakerRetryAfter {
					lastBreakerRetryAfter = retryAfter
				}
				continue
			}
		}
		released := false
		releaseBreaker := func(ttft time.Duration, outcome router.ReleaseOutcome, failReason string) {
			if breaker != nil && !released {
				released = true
				breaker.ReleaseWithToken(brkTok, cand.CanonicalID, cand.ProviderID, cand.ProviderCfg, ttft, ins.Capabilities.EstimatedInputTokens, outcome, failReason)
			}
		}

		// For multi-key providers, allow rotating past a freshly-quarantined 401/402
		// or rate-limited 429 key on the same candidate before abandoning the candidate.
		maxKeyTries := 1
		if n := len(cand.ProviderCfg.Keys); n > 1 {
			maxKeyTries = n
			if maxKeyTries > 3 {
				maxKeyTries = 3
			}
		}

		candOutcome := router.OutcomeNeutral
		candFailReason := ""

		for keyTry := 0; keyTry < maxKeyTries; keyTry++ {
			attempts++
			rec.Attempts = attempts

			attemptCtx, attemptCancel := s.attemptContext(r.Context(), ins.Stream)
			upstreamURL := cand.ProviderCfg.BaseURLFor(upstreamDialect) + upstreamPath
			// Record where this attempt is really sent and which wire dialect it speaks:
			// a provider may serve a second dialect from a different URL, or require translation.
			rec.UpstreamDialect = upstreamDialect
			rec.Translated = translated
			rec.UpstreamHost = upstreamHost(upstreamURL)
			upReq, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, upstreamURL, bytes.NewReader(rewritten))
			if err != nil {
				attemptCancel()
				candOutcome = router.OutcomeTransportError
				candFailReason = "request_build_error"
				lastErr = err
				break
			}
			upReq.Header.Set("Content-Type", "application/json")
			if accept := r.Header.Get("Accept"); accept != "" {
				upReq.Header.Set("Accept", accept)
			}
			if upstreamDialect == dialect.Anthropic {
				if translated {
					upReq.Header.Set("anthropic-version", "2023-06-01")
				} else {
					copyAnthropicHeaders(upReq.Header, r.Header)
				}
			}
			// Inject upstream key (or strip completely for keyless providers).
			upKey, keyIdx := s.catalog.SelectKeyWithIndex(cand.ProviderID)
			setUpstreamKey(upReq.Header, cand.ProviderCfg, upstreamDialect, upKey)

			client := s.nonStreamClient
			if ins.Stream {
				client = s.streamClient
			}

			attemptStart := time.Now()
			// For streaming requests, enforce a token-scaled pre-commit TTFT timer spanning
			// BOTH response headers AND the first SSE event so slow first tokens fail pre-commit
			// and can fall back cleanly instead of emitting a 200 with an empty body.
			var ttft *ttftDeadline
			if ins.Stream && s.ttftTTL > 0 {
				ttftBudget := router.EffectiveTTFTBudget(s.ttftTTL, s.ttftPer1k, ins.Capabilities.EstimatedInputTokens)
				ttft = newTTFTDeadline(ttftBudget, attemptCancel)
			}
			// stopTTFTTimer disarms the deadline and reports whether it had already fired
			// (in which case the attempt context is cancelled and must not be committed).
			stopTTFTTimer := func() bool { return ttft.Stop() }

			upResp, err := client.Do(upReq)
			if err != nil {
				ttftFired := stopTTFTTimer()
				attemptCancel()
				// If downstream client disconnected, abort immediately without falling back
				// and release the breaker as OutcomeAborted (neither success nor failure).
				if r.Context().Err() != nil {
					releaseBreaker(0, router.OutcomeAborted, "")
					rec.StatusCode = 499
					rec.Error = "client disconnected"
					rec.DurationMs = time.Since(start).Milliseconds()
					s.telemetry.RecordDecision(rec)
					return
				}
				if ttftFired {
					candOutcome = router.OutcomeModelError
					candFailReason = "ttft_timeout"
					lastErr = errTTFTTimeout
				} else {
					s.catalog.RecordTransportError(cand.ProviderID, cand.UpstreamModel, keyIdx, err)
					candOutcome = router.OutcomeTransportError
					candFailReason = "transport_error"
					lastErr = err
				}
				break
			}

			// 404/405 are relayed as-is, so this is the only place a wrongly declared dialect shows up.
			s.noteDeclaredDialectUnsupported(cand.ProviderID, cand.ProviderCfg, upstreamDialect, upstreamURL, upResp.StatusCode)

			// Pre-first-byte retryable status check (401/402/408/429/5xx/529).
			if isRetryableStatus(upResp.StatusCode) {
				stopTTFTTimer()
				errBody, _ := io.ReadAll(io.LimitReader(upResp.Body, 256*1024))
				retryAfter := catalog.ParseRetryAfterHeader(upResp.Header)
				respHeaders := upResp.Header.Clone()
				upResp.Body.Close()
				attemptCancel()

				s.catalog.RecordPassiveFailure(cand.ProviderID, cand.UpstreamModel, keyIdx, upResp.StatusCode, retryAfter)
				lastRespStatus = upResp.StatusCode
				lastRespBody = errBody
				lastRespHeaders = respHeaders
				lastRespDialect = upstreamDialect
				lastErr = fmt.Errorf("upstream HTTP %d", upResp.StatusCode)

				// 429/401/402 are owned by the catalog (Retry-After + key quarantine) and do NOT feed
				// the circuit breaker. 5xx/529/408 feed ONLY the model scope (OutcomeModelError).
				if isKeyAuthStatus(upResp.StatusCode) || upResp.StatusCode == http.StatusTooManyRequests {
					candOutcome = router.OutcomeNeutral
					candFailReason = ""
					if keyTry+1 < maxKeyTries {
						continue
					}
				} else {
					candOutcome = router.OutcomeModelError
					candFailReason = strconv.Itoa(upResp.StatusCode)
				}
				break
			}

			isSSE := strings.Contains(strings.ToLower(upResp.Header.Get("Content-Type")), "text/event-stream")
			if isSSE {
				reader := bufio.NewReaderSize(upResp.Body, 32*1024)
				rewriteModel := ""
				if upResp.StatusCode >= 200 && upResp.StatusCode < 300 && dec.ResponseModelMode == "requested" {
					rewriteModel = dec.RequestedModel
				}

				if translated {
					tr, trErr := dialect.NewStreamTranslator(upstreamDialect, clientDialect, rewriteModel, clientWantsStreamUsage(clientDialect, body))
					if trErr != nil {
						stopTTFTTimer()
						upResp.Body.Close()
						attemptCancel()
						candOutcome = router.OutcomeModelError
						candFailReason = "stream_translator_error"
						lastErr = trErr
						break
					}
					sseReader := dialect.NewSSEReader(reader, 2*1024*1024)
					initialFrames, firstDataTTFT, firstContentTTFT, preErr := readInitialTranslatedSSE(sseReader, tr, attemptStart)
					ttftFired := stopTTFTTimer()
					if preErr == nil && ttftFired {
						preErr = errTTFTTimeout
					}
					if preErr != nil {
						upResp.Body.Close()
						attemptCancel()
						if r.Context().Err() != nil {
							releaseBreaker(0, router.OutcomeAborted, "")
							rec.StatusCode = 499
							rec.Error = "client disconnected"
							rec.DurationMs = time.Since(start).Milliseconds()
							s.telemetry.RecordDecision(rec)
							return
						}
						var upErr *dialect.UpstreamError
						switch {
						case ttftFired:
							candOutcome = router.OutcomeModelError
							candFailReason = "ttft_timeout"
							lastErr = errTTFTTimeout
						case errors.As(preErr, &upErr):
							// The upstream reported an error before any content: nothing has
							// been written downstream, so fall back like any pre-commit failure.
							candOutcome = router.OutcomeModelError
							candFailReason = "upstream_stream_error"
							lastErr = preErr
						default:
							s.catalog.RecordTransportError(cand.ProviderID, cand.UpstreamModel, keyIdx, preErr)
							candOutcome = router.OutcomeModelError
							candFailReason = "empty_stream"
							lastErr = preErr
						}
						break
					}

					// First translated SSE frame arrived — commit boundary reached!
					if upResp.StatusCode >= 200 && upResp.StatusCode < 300 {
						s.catalog.RecordSuccess(cand.ProviderID, cand.UpstreamModel, keyIdx)
						s.router.CommitSessionPin(dec, cand.CanonicalID)
					}
					rec.UpstreamProvider = cand.ProviderID
					rec.UpstreamModel = cand.UpstreamModel
					rec.StatusCode = upResp.StatusCode

					copySafeResponseHeaders(w.Header(), upResp.Header)
					w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
					setMarvHeaders(w.Header(), reqID, cand.CanonicalID, dec)
					w.Header().Set("Cache-Control", "no-cache")
					w.Header().Set("X-Accel-Buffering", "no")
					w.WriteHeader(upResp.StatusCode)

					finalTTFT, streamErr := s.streamTranslatedSSE(r.Context(), attemptCancel, attemptStart, w, sseReader, tr, clientDialect, initialFrames, firstDataTTFT, firstContentTTFT)
					upResp.Body.Close()
					attemptCancel()

					if finalTTFT > 0 {
						rec.TTFTMs = finalTTFT.Milliseconds()
					}
					if streamErr != nil {
						if r.Context().Err() != nil {
							releaseBreaker(finalTTFT, router.OutcomeAborted, "")
							rec.StatusCode = 499
							rec.Error = "client disconnected mid-stream"
						} else {
							releaseBreaker(finalTTFT, router.OutcomeModelError, "stream_error")
							rec.StatusCode = http.StatusBadGateway
							rec.Error = streamErr.Error()
							s.catalog.RecordTransportError(cand.ProviderID, cand.UpstreamModel, keyIdx, streamErr)
						}
					} else {
						releaseBreaker(finalTTFT, router.OutcomeSuccess, "")
					}
					rec.DurationMs = time.Since(start).Milliseconds()
					s.telemetry.RecordDecision(rec)
					return
				}

				// Hold downstream commit until the first SSE `data:` line arrives within the pre-commit
				// TTFT deadline so a stalled first token can still fall back cleanly instead of writing
				// HTTP 200 with an empty body!
				initialLines, firstDataTTFT, firstContentTTFT, preErr := readInitialSSEEvent(reader, attemptStart, clientDialect)
				// If the deadline fired in the instant between the first event arriving and the
				// timer being disarmed, the attempt context is already cancelled: treat it as a
				// pre-commit timeout rather than committing a 200 on a dead stream.
				ttftFired := stopTTFTTimer()
				if preErr == nil && ttftFired {
					preErr = errTTFTTimeout
				}

				if preErr != nil {
					upResp.Body.Close()
					attemptCancel()
					if r.Context().Err() != nil {
						releaseBreaker(0, router.OutcomeAborted, "")
						rec.StatusCode = 499
						rec.Error = "client disconnected"
						rec.DurationMs = time.Since(start).Milliseconds()
						s.telemetry.RecordDecision(rec)
						return
					}
					if ttftFired {
						candOutcome = router.OutcomeModelError
						candFailReason = "ttft_timeout"
						lastErr = errTTFTTimeout
					} else {
						s.catalog.RecordTransportError(cand.ProviderID, cand.UpstreamModel, keyIdx, preErr)
						candOutcome = router.OutcomeModelError
						candFailReason = "empty_stream"
						lastErr = preErr
					}
					break
				}

				// First SSE event arrived — commit boundary reached!
				if upResp.StatusCode >= 200 && upResp.StatusCode < 300 {
					s.catalog.RecordSuccess(cand.ProviderID, cand.UpstreamModel, keyIdx)
					s.router.CommitSessionPin(dec, cand.CanonicalID)
				}
				rec.UpstreamProvider = cand.ProviderID
				rec.UpstreamModel = cand.UpstreamModel
				rec.StatusCode = upResp.StatusCode

				copySafeResponseHeaders(w.Header(), upResp.Header)
				setMarvHeaders(w.Header(), reqID, cand.CanonicalID, dec)
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("X-Accel-Buffering", "no")
				w.WriteHeader(upResp.StatusCode)

				// Flush buffered initial lines and stream the remainder strictly under stream_idle.
				finalTTFT, streamErr := s.streamSSE(r.Context(), attemptCancel, attemptStart, w, reader, initialLines, firstDataTTFT, firstContentTTFT, rewriteModel, clientDialect)
				upResp.Body.Close()
				attemptCancel()

				if finalTTFT > 0 {
					rec.TTFTMs = finalTTFT.Milliseconds()
				}

				if streamErr != nil {
					if r.Context().Err() != nil {
						releaseBreaker(finalTTFT, router.OutcomeAborted, "")
						rec.StatusCode = 499
						rec.Error = "client disconnected mid-stream"
					} else {
						releaseBreaker(finalTTFT, router.OutcomeModelError, "stream_error")
						rec.StatusCode = http.StatusBadGateway
						rec.Error = streamErr.Error()
						s.catalog.RecordTransportError(cand.ProviderID, cand.UpstreamModel, keyIdx, streamErr)
					}
				} else {
					releaseBreaker(finalTTFT, router.OutcomeSuccess, "")
				}
				rec.DurationMs = time.Since(start).Milliseconds()
				s.telemetry.RecordDecision(rec)
				return
			}

			// Non-SSE response: stop streaming TTFT timer (if any) and read with strict error + size-cap verification.
			// Nothing has been written downstream yet, so a deadline that fired just as headers
			// arrived is still a clean pre-commit timeout.
			if stopTTFTTimer() {
				upResp.Body.Close()
				attemptCancel()
				candOutcome = router.OutcomeModelError
				candFailReason = "ttft_timeout"
				lastErr = errTTFTTimeout
				break
			}
			rec.UpstreamProvider = cand.ProviderID
			rec.UpstreamModel = cand.UpstreamModel
			rec.StatusCode = upResp.StatusCode

			// Non-SSE response: read with strict error + size-cap verification BEFORE writing status 200!
			respBody, readErr := io.ReadAll(io.LimitReader(upResp.Body, maxResponseBodyBytes+1))
			upResp.Body.Close()
			attemptCancel()

			if readErr != nil || len(respBody) > maxResponseBodyBytes {
				if r.Context().Err() != nil {
					releaseBreaker(0, router.OutcomeAborted, "")
					rec.StatusCode = 499
					rec.Error = "client disconnected"
					rec.DurationMs = time.Since(start).Milliseconds()
					s.telemetry.RecordDecision(rec)
					return
				}
				releaseBreaker(0, router.OutcomeTransportError, "truncated_response")
				if readErr != nil {
					rec.Error = fmt.Sprintf("upstream response read error: %v", readErr)
					s.catalog.RecordTransportError(cand.ProviderID, cand.UpstreamModel, keyIdx, readErr)
				} else {
					rec.Error = fmt.Sprintf("upstream response exceeded %d byte limit", maxResponseBodyBytes)
				}
				rec.StatusCode = http.StatusBadGateway
				rec.DurationMs = time.Since(start).Milliseconds()
				s.telemetry.RecordDecision(rec)
				writeJSONError(w, http.StatusBadGateway, "upstream response truncated or exceeded size limit")
				return
			}
			if translated {
				if upResp.StatusCode >= 200 && upResp.StatusCode < 300 {
					responseModel := ""
					if dec.ResponseModelMode == "requested" {
						responseModel = dec.RequestedModel
					}
					translatedBody, tErr := dialect.TranslateResponse(upstreamDialect, clientDialect, respBody, responseModel)
					if tErr != nil {
						// Nothing has been written downstream: treat a malformed or
						// untranslatable 2xx as this candidate's failure and fall back.
						rec.UpstreamProvider = ""
						rec.UpstreamModel = ""
						rec.StatusCode = 0
						candOutcome = router.OutcomeModelError
						candFailReason = "response_translation_error"
						lastErr = fmt.Errorf("failed to translate %s response to %s: %w", upstreamDialect, clientDialect, tErr)
						break
					}
					respBody = translatedBody
				} else {
					respBody = dialect.TranslateError(upstreamDialect, clientDialect, upResp.StatusCode, respBody)
				}
			}

			if upResp.StatusCode >= 200 && upResp.StatusCode < 300 {
				s.catalog.RecordSuccess(cand.ProviderID, cand.UpstreamModel, keyIdx)
				s.router.CommitSessionPin(dec, cand.CanonicalID)
			}

			// Non-streaming total latency is not first-token latency; pass 0 for TTFT breaker evaluation.
			rec.TTFTMs = time.Since(attemptStart).Milliseconds()
			releaseBreaker(0, router.OutcomeSuccess, "")

			if !translated && upResp.StatusCode >= 200 && upResp.StatusCode < 300 && dec.ResponseModelMode == "requested" {
				if patched, err := rewriteJSONModel(respBody, dec.RequestedModel); err == nil {
					respBody = patched
				}
			}
			rec.ResponseBodyDebug = s.telemetry.SanitizeDebugBody(respBody, redactDebug, auth.VirtualKey.DebugLogging)
			copySafeResponseHeaders(w.Header(), upResp.Header)
			if translated {
				w.Header().Set("Content-Type", "application/json")
			}
			setMarvHeaders(w.Header(), reqID, cand.CanonicalID, dec)
			w.WriteHeader(upResp.StatusCode)
			_, _ = w.Write(respBody)

			rec.DurationMs = time.Since(start).Milliseconds()
			s.telemetry.RecordDecision(rec)
			return
		}

		// Candidate exhausted all key tries without committing; release breaker slot once.
		releaseBreaker(0, candOutcome, candFailReason)
	}

	// All candidates exhausted.
	setMarvRouteHeaders(w.Header(), reqID, dec)
	if lastRespStatus > 0 {
		// Upstream 401/402 credential/billing failures are marv's upstream problem, not the
		// caller's virtual key — map to 502 with a generic message instead of replaying 401/402.
		if isKeyAuthStatus(lastRespStatus) {
			rec.StatusCode = http.StatusBadGateway
			rec.Error = fmt.Sprintf("upstream HTTP %d: %s", lastRespStatus, strings.TrimSpace(string(lastRespBody)))
			rec.DurationMs = time.Since(start).Milliseconds()
			s.telemetry.RecordDecision(rec)
			writeJSONError(w, http.StatusBadGateway, "upstream authentication or billing error")
			return
		}
		rec.StatusCode = lastRespStatus
		if lastErr != nil {
			rec.Error = lastErr.Error()
		}
		rec.DurationMs = time.Since(start).Milliseconds()
		s.telemetry.RecordDecision(rec)
		copySafeResponseHeaders(w.Header(), lastRespHeaders)
		if lastRespDialect != "" && lastRespDialect != clientDialect {
			lastRespBody = dialect.TranslateError(lastRespDialect, clientDialect, lastRespStatus, lastRespBody)
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(lastRespStatus)
		_, _ = w.Write(lastRespBody)
		return
	}

	if lastErr != nil && lastErr == lastTranslateErr {
		// Every attempted candidate failed translation (or was skipped) and none produced an
		// upstream response: the request itself is the problem. The record keeps the
		// candidate's canonical ID; the client gets only the dialect pair and reason.
		rec.StatusCode = http.StatusBadRequest
		rec.Error = lastErr.Error()
		rec.DurationMs = time.Since(start).Milliseconds()
		s.telemetry.RecordDecision(rec)
		writeJSONError(w, http.StatusBadRequest, translateClientMsg)
		return
	}

	if errors.Is(lastErr, router.ErrLocalOnlyViolation) {
		rec.StatusCode = http.StatusForbidden
		rec.Error = lastErr.Error()
		rec.DurationMs = time.Since(start).Milliseconds()
		s.telemetry.RecordDecision(rec)
		writeJSONError(w, http.StatusForbidden, lastErr.Error())
		return
	}

	if lastBreakerBlocked {
		rec.StatusCode = http.StatusServiceUnavailable
		if lastErr != nil {
			rec.Error = lastErr.Error()
		}
		rec.DurationMs = time.Since(start).Milliseconds()
		s.telemetry.RecordDecision(rec)
		if lastBreakerRetryAfter > 0 {
			secs := int((lastBreakerRetryAfter + time.Second - 1) / time.Second)
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
		}
		writeJSONError(w, http.StatusServiceUnavailable, "upstream circuit breaker open or saturated")
		return
	}

	if errors.Is(lastErr, errTTFTTimeout) {
		// The last candidate was alive but too slow to produce a first token: say so with a
		// 504 so callers can tell "slow upstream" from "broken upstream".
		rec.StatusCode = http.StatusGatewayTimeout
		rec.Error = lastErr.Error()
		rec.DurationMs = time.Since(start).Milliseconds()
		s.telemetry.RecordDecision(rec)
		writeJSONError(w, http.StatusGatewayTimeout, "upstream did not produce a first token within the time-to-first-token deadline")
		return
	}

	rec.StatusCode = http.StatusBadGateway
	if lastErr != nil {
		rec.Error = lastErr.Error()
	} else {
		rec.Error = "all upstream candidates failed"
	}
	rec.DurationMs = time.Since(start).Milliseconds()
	s.telemetry.RecordDecision(rec)
	// Never leak internal upstream URLs or Go transport errors to clients.
	writeJSONError(w, http.StatusBadGateway, "upstream request failed")
}

func (s *Server) attemptContext(parent context.Context, isStream bool) (context.Context, context.CancelFunc) {
	if isStream {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, s.nonStreamTTL)
}

func setMarvHeaders(dst http.Header, reqID, canonicalModel string, dec *router.Decision) {
	dst.Set("X-Marv-Request-ID", reqID)
	dst.Set("X-Marv-Model", canonicalModel)
	dst.Set("X-Marv-Route", dec.FormatRouteHeader())
	if dec.LocalOnly {
		dst.Set("X-Marv-Local-Only", "true")
	}
}

// setMarvRouteHeaders sets the request ID and, when routing got that far, the route and
// local-only headers, for responses no single upstream model answered (errors and
// marv's own token estimates). It never sets X-Marv-Model.
func setMarvRouteHeaders(dst http.Header, reqID string, dec *router.Decision) {
	dst.Set("X-Marv-Request-ID", reqID)
	if dec != nil {
		if route := dec.FormatRouteHeader(); route != "" {
			dst.Set("X-Marv-Route", route)
		}
		if dec.LocalOnly {
			dst.Set("X-Marv-Local-Only", "true")
		}
	}
}

func copySafeResponseHeaders(dst, src http.Header) {
	if src == nil {
		return
	}
	for k, vals := range src {
		if len(vals) == 0 {
			continue
		}
		lk := strings.ToLower(k)
		switch {
		case lk == "content-type",
			lk == "retry-after",
			lk == "retry-after-ms",
			lk == "x-request-id",
			lk == "request-id",
			lk == "anthropic-organization-id",
			strings.HasPrefix(lk, "x-ratelimit-"),
			strings.HasPrefix(lk, "anthropic-ratelimit-"):
			dst.Set(k, vals[0])
		}
	}
}

func syncDecisionToRecord(rec *telemetry.DecisionRecord, dec *router.Decision) {
	if dec == nil {
		return
	}
	rec.RouteModel = dec.RouteModel
	rec.LocalOnly = dec.LocalOnly
	rec.MatchedRule = dec.MatchedRule
	rec.UsedTopCatchAll = dec.UsedTopCatchAll
	rec.VirtualPath = append([]string(nil), dec.VirtualPath...)
	if len(dec.PrunedClasses) > 0 {
		rec.PrunedClasses = make([]telemetry.PrunedClass, len(dec.PrunedClasses))
		for i, p := range dec.PrunedClasses {
			rec.PrunedClasses[i] = telemetry.PrunedClass{
				VirtualModel: p.VirtualModel,
				Class:        p.Class,
				Reason:       p.Reason,
			}
		}
	}
	rec.ClassifierModel = dec.ClassifierModel
	rec.ClassifierChoice = dec.ClassifierChoice
	rec.ClassifierError = dec.ClassifierError
	rec.ClassifierMs = dec.ClassifierLatency.Milliseconds()
	rec.UsedCatchAll = dec.UsedCatchAll
}

func fallbackReason(status int, err error) string {
	if status > 0 {
		return strconv.Itoa(status)
	}
	if err != nil {
		if strings.Contains(err.Error(), "cross-dialect") {
			return "dialect_mismatch"
		}
		if strings.Contains(err.Error(), "failed to translate") {
			return "untranslatable"
		}
		return "transport_error"
	}
	return "fallback"
}

// ttftDeadline cancels an upstream attempt if no first event arrives in time. Stop reports
// whether the deadline had already fired, so callers never commit a response on an attempt
// whose context the deadline has cancelled.
type ttftDeadline struct {
	timer *time.Timer
	fired bool
}

func newTTFTDeadline(budget time.Duration, cancel context.CancelFunc) *ttftDeadline {
	return &ttftDeadline{timer: time.AfterFunc(budget, cancel)}
}

// Stop disarms the deadline. It returns true if the deadline fired before it was stopped.
// It is safe on a nil receiver and reports the same answer when called more than once.
func (d *ttftDeadline) Stop() bool {
	if d == nil {
		return false
	}
	if d.timer != nil {
		d.fired = !d.timer.Stop()
		d.timer = nil
	}
	return d.fired
}

// readInitialTranslatedSSE reads upstream SSE events and feeds them through tr until
// at least one downstream SSE frame is produced (before HTTP 200 is committed), enabling
// pre-commit fallback on TTFT timeouts or empty/broken streams while ignoring keepalives.
func readInitialTranslatedSSE(
	sseReader *dialect.SSEReader,
	tr dialect.StreamTranslator,
	attemptStart time.Time,
) (initialFrames [][]byte, firstDataTTFT time.Duration, firstContentTTFT time.Duration, err error) {
	for {
		evName, data, rErr := sseReader.Next()
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				return nil, 0, 0, errors.New("upstream SSE stream closed before first data event")
			}
			return nil, 0, 0, rErr
		}
		frames, hasContent, fErr := tr.Feed(evName, data)
		if fErr != nil {
			return nil, 0, 0, fErr
		}
		if len(frames) > 0 {
			elapsed := time.Since(attemptStart)
			if elapsed <= 0 {
				elapsed = time.Nanosecond
			}
			firstDataTTFT = elapsed
			if hasContent {
				firstContentTTFT = elapsed
			}
			return frames, firstDataTTFT, firstContentTTFT, nil
		}
	}
}

// streamTranslatedSSE writes buffered initial translated frames, then incrementally translates
// and flushes the rest of the upstream SSE stream under stream_idle while measuring content TTFT.
func (s *Server) streamTranslatedSSE(
	ctx context.Context,
	cancelAttempt context.CancelFunc,
	attemptStart time.Time,
	w http.ResponseWriter,
	sseReader *dialect.SSEReader,
	tr dialect.StreamTranslator,
	clientDialect string,
	initialFrames [][]byte,
	firstDataTTFT time.Duration,
	firstContentTTFT time.Duration,
) (time.Duration, error) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{}) // disable write deadline for long-running SSE streams

	pickTTFT := func() time.Duration {
		if firstContentTTFT > 0 {
			return firstContentTTFT
		}
		return firstDataTTFT
	}

	writeFrames := func(frames [][]byte) error {
		if len(frames) == 0 {
			return nil
		}
		for _, frame := range frames {
			if _, wErr := w.Write(frame); wErr != nil {
				return wErr
			}
		}
		_ = rc.Flush()
		return nil
	}

	if wErr := writeFrames(initialFrames); wErr != nil {
		return pickTTFT(), wErr
	}

	var idleTimer *time.Timer
	idleTimedOut := make(chan struct{}, 1)
	if s.streamIdleTTL > 0 {
		idleTimer = time.AfterFunc(s.streamIdleTTL, func() {
			select {
			case idleTimedOut <- struct{}{}:
			default:
			}
			cancelAttempt()
		})
		defer idleTimer.Stop()
	}

	// Every upstream line, keepalive comments included, is activity for stream_idle (as in
	// streamSSE). Comments are forwarded as client-dialect keepalives so the client and any
	// intermediary also see the stream is alive. A failed keepalive write surfaces on the
	// next frame write.
	keepalive := dialect.KeepaliveFrame(clientDialect)
	sseReader.OnLine = func(comment bool) {
		if idleTimer != nil {
			idleTimer.Reset(s.streamIdleTTL)
		}
		if comment {
			_ = writeFrames([][]byte{keepalive})
		}
	}
	defer func() { sseReader.OnLine = nil }()

	for {
		if ctx.Err() != nil {
			return pickTTFT(), ctx.Err()
		}
		evName, data, rErr := sseReader.Next()
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				// Finish reports a stream that ended without a terminal event as
				// ErrStreamTruncated, with an error frame for the client: write the frame,
				// then return the error so the attempt is recorded as a failure.
				finalFrames, finErr := tr.Finish()
				if wErr := writeFrames(finalFrames); wErr != nil {
					return pickTTFT(), wErr
				}
				return pickTTFT(), finErr
			}
			select {
			case <-idleTimedOut:
				return pickTTFT(), errStreamIdleTimeout
			default:
			}
			return pickTTFT(), rErr
		}
		if idleTimer != nil {
			idleTimer.Reset(s.streamIdleTTL)
		}
		frames, hasContent, fErr := tr.Feed(evName, data)
		if fErr != nil {
			// An in-band upstream error comes with client-dialect error frames: deliver them
			// so the client sees the failure, then record it.
			_ = writeFrames(frames)
			return pickTTFT(), fErr
		}
		if hasContent && firstContentTTFT == 0 {
			elapsed := time.Since(attemptStart)
			if elapsed <= 0 {
				elapsed = time.Nanosecond
			}
			firstContentTTFT = elapsed
		}
		if wErr := writeFrames(frames); wErr != nil {
			return pickTTFT(), wErr
		}
	}
}

// clientWantsStreamUsage reports whether an OpenAI client asked for a usage chunk with
// stream_options.include_usage (Anthropic streams always carry usage).
func clientWantsStreamUsage(clientDialect string, body []byte) bool {
	if clientDialect != dialect.OpenAI {
		return false
	}
	var req struct {
		StreamOptions *struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	return json.Unmarshal(body, &req) == nil && req.StreamOptions != nil && req.StreamOptions.IncludeUsage
}

// readInitialSSEEvent buffers lines until the first `data:` line arrives (before
// downstream status 200 is committed), enabling pre-commit fallback on TTFT timeouts
// or empty/broken SSE streams.
func readInitialSSEEvent(
	reader *bufio.Reader,
	attemptStart time.Time,
	dialect string,
) (lines [][]byte, firstDataTTFT time.Duration, firstContentTTFT time.Duration, err error) {
	const maxPreCommitBytes = 256 * 1024
	totalBytes := 0
	for {
		line, rErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			totalBytes += len(line)
			lines = append(lines, line)
			trimmed := bytes.TrimSpace(line)
			if bytes.HasPrefix(trimmed, []byte("data:")) {
				elapsed := time.Since(attemptStart)
				if elapsed <= 0 {
					elapsed = time.Nanosecond
				}
				firstDataTTFT = elapsed
				if isContentBearingSSEData(trimmed, dialect) {
					firstContentTTFT = elapsed
				}
				return lines, firstDataTTFT, firstContentTTFT, nil
			}
			if totalBytes > maxPreCommitBytes {
				return lines, 0, 0, errors.New("upstream SSE exceeded pre-commit buffer before first data event")
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				return nil, 0, 0, errors.New("upstream SSE stream closed before first data event")
			}
			return nil, 0, 0, rErr
		}
	}
}

// isContentBearingSSEData reports whether an SSE `data:` line carries actual generated
// content (text, reasoning, or tool call delta) rather than framing/keepalive events
// (such as Anthropic `message_start`/`ping` or OpenAI role-only opening deltas).
func isContentBearingSSEData(trimmedLine []byte, dialect string) bool {
	payload := bytes.TrimSpace(bytes.TrimPrefix(trimmedLine, []byte("data:")))
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return false
	}
	if dialect == "anthropic" {
		var ev struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(payload, &ev) != nil {
			return false
		}
		return ev.Type == "content_block_delta"
	}
	var chunk struct {
		Choices []struct {
			Text  string `json:"text"`
			Delta struct {
				Content          string          `json:"content"`
				ReasoningContent string          `json:"reasoning_content"`
				Reasoning        string          `json:"reasoning"`
				ToolCalls        json.RawMessage `json:"tool_calls"`
				FunctionCall     json.RawMessage `json:"function_call"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal(payload, &chunk) != nil {
		return false
	}
	for _, ch := range chunk.Choices {
		if ch.Text != "" || ch.Delta.Content != "" || ch.Delta.ReasoningContent != "" || ch.Delta.Reasoning != "" {
			return true
		}
		if len(ch.Delta.ToolCalls) > 0 && string(ch.Delta.ToolCalls) != "null" && string(ch.Delta.ToolCalls) != "[]" {
			return true
		}
		if len(ch.Delta.FunctionCall) > 0 && string(ch.Delta.FunctionCall) != "null" {
			return true
		}
	}
	return false
}

// streamSSE forwards buffered initial SSE lines followed by the rest of the upstream
// SSE stream, enforcing stream_idle timeouts ONLY (never post-commit TTFT), flushing on
// SSE event boundaries, measuring content-bearing TTFT, and optionally rewriting `model`.
func (s *Server) streamSSE(
	ctx context.Context,
	cancelAttempt context.CancelFunc,
	attemptStart time.Time,
	w http.ResponseWriter,
	reader *bufio.Reader,
	initialLines [][]byte,
	firstDataTTFT time.Duration,
	firstContentTTFT time.Duration,
	rewriteModel string,
	dialect string,
) (time.Duration, error) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{}) // disable write deadline for long-running SSE streams

	pickTTFT := func() time.Duration {
		if firstContentTTFT > 0 {
			return firstContentTTFT
		}
		return firstDataTTFT
	}

	pendingFlush := false
	for _, line := range initialLines {
		if rewriteModel != "" {
			line = rewriteSSEDataLineModel(line, rewriteModel, dialect)
		}
		if _, wErr := w.Write(line); wErr != nil {
			return pickTTFT(), wErr
		}
		pendingFlush = true
		if bytes.Equal(line, []byte("\n")) || bytes.Equal(line, []byte("\r\n")) {
			_ = rc.Flush()
			pendingFlush = false
		}
	}
	if pendingFlush {
		_ = rc.Flush()
		pendingFlush = false
	}

	var idleTimer *time.Timer
	idleTimedOut := make(chan struct{}, 1)
	if s.streamIdleTTL > 0 {
		idleTimer = time.AfterFunc(s.streamIdleTTL, func() {
			select {
			case idleTimedOut <- struct{}{}:
			default:
			}
			cancelAttempt()
		})
		defer idleTimer.Stop()
	}

	for {
		if ctx.Err() != nil {
			return pickTTFT(), ctx.Err()
		}
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if idleTimer != nil {
				idleTimer.Reset(s.streamIdleTTL)
			}
			if firstContentTTFT == 0 {
				trimmed := bytes.TrimSpace(line)
				if bytes.HasPrefix(trimmed, []byte("data:")) && isContentBearingSSEData(trimmed, dialect) {
					elapsed := time.Since(attemptStart)
					if elapsed <= 0 {
						elapsed = time.Nanosecond
					}
					firstContentTTFT = elapsed
				}
			}
			if rewriteModel != "" {
				line = rewriteSSEDataLineModel(line, rewriteModel, dialect)
			}
			if _, wErr := w.Write(line); wErr != nil {
				return pickTTFT(), wErr
			}
			pendingFlush = true
			// Flush at SSE event boundary (blank line: "\n" or "\r\n").
			if bytes.Equal(line, []byte("\n")) || bytes.Equal(line, []byte("\r\n")) {
				_ = rc.Flush()
				pendingFlush = false
			}
		}
		if err != nil {
			if pendingFlush {
				_ = rc.Flush()
			}
			if errors.Is(err, io.EOF) {
				return pickTTFT(), nil
			}
			select {
			case <-idleTimedOut:
				return pickTTFT(), errStreamIdleTimeout
			default:
			}
			return pickTTFT(), err
		}
	}
}

func rewriteSSEDataLineModel(line []byte, newModel, dialect string) []byte {
	const prefix = "data:"
	if !bytes.HasPrefix(line, []byte(prefix)) {
		return line
	}
	// Preserve trailing line ending (\r\n or \n).
	ending := []byte(nil)
	body := line
	if bytes.HasSuffix(body, []byte("\r\n")) {
		ending = []byte("\r\n")
		body = body[:len(body)-2]
	} else if bytes.HasSuffix(body, []byte("\n")) {
		ending = []byte("\n")
		body = body[:len(body)-1]
	}

	rest := body[len(prefix):]
	leadingWS := len(rest) - len(bytes.TrimLeft(rest, " \t"))
	jsonBytes := rest[leadingWS:]
	if len(jsonBytes) == 0 || jsonBytes[0] != '{' {
		return line
	}

	patched, err := rewriteJSONModel(jsonBytes, newModel)
	if err != nil && dialect == "anthropic" {
		// Anthropic message_start carries model nested inside {"type":"message_start","message":{"model":...}}.
		patched, err = rewriteNestedMessageModel(jsonBytes, newModel)
	}
	if err != nil {
		return line
	}

	out := make([]byte, 0, len(prefix)+leadingWS+len(patched)+len(ending))
	out = append(out, prefix...)
	out = append(out, rest[:leadingWS]...)
	out = append(out, patched...)
	out = append(out, ending...)
	return out
}

// rewriteJSONModel performs a byte-preserving splice of ONLY the top-level `"model"`
// JSON string value, keeping all other keys, whitespace, numbers, and characters
// (including `<`, `>`, `&`) strictly byte-identical.
func rewriteJSONModel(body []byte, newModel string) ([]byte, error) {
	start, end, err := findObjectKeyStringValueSpan(body, "model")
	if err != nil {
		return nil, err
	}
	encoded, err := marshalJSONStringNoEscapeHTML(newModel)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(body)-(end-start)+len(encoded))
	out = append(out, body[:start]...)
	out = append(out, encoded...)
	out = append(out, body[end:]...)
	return out, nil
}

// rewriteNestedMessageModel splices `"message":{"model":"..."}` in Anthropic message_start SSE events.
func rewriteNestedMessageModel(body []byte, newModel string) ([]byte, error) {
	msgStart, msgEnd, err := findObjectKeyValueSpan(body, "message")
	if err != nil {
		return nil, err
	}
	patchedMsg, err := rewriteJSONModel(body[msgStart:msgEnd], newModel)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(body)-(msgEnd-msgStart)+len(patchedMsg))
	out = append(out, body[:msgStart]...)
	out = append(out, patchedMsg...)
	out = append(out, body[msgEnd:]...)
	return out, nil
}

func marshalJSONStringNoEscapeHTML(s string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// findObjectKeyStringValueSpan locates the exact byte range [start, end) of a top-level
// key's JSON string value inside a JSON object without re-serializing the document.
func findObjectKeyStringValueSpan(data []byte, targetKey string) (int, int, error) {
	start, end, err := findObjectKeyValueSpan(data, targetKey)
	if err != nil {
		return 0, 0, err
	}
	if start >= end || data[start] != '"' {
		return 0, 0, fmt.Errorf("field %q is not a JSON string", targetKey)
	}
	return start, end, nil
}

// findObjectKeyValueSpan locates the exact byte range [start, end) of a unique
// top-level key's JSON value inside a JSON object, walking the entire object to
// reject duplicate top-level keys (preventing model-selection smuggling).
func findObjectKeyValueSpan(data []byte, targetKey string) (int, int, error) {
	i := skipJSONWS(data, 0)
	if i >= len(data) || data[i] != '{' {
		return 0, 0, errors.New("expected JSON object")
	}
	i = skipJSONWS(data, i+1)
	if i < len(data) && data[i] == '}' {
		if skipJSONWS(data, i+1) != len(data) {
			return 0, 0, errors.New("unexpected trailing data after JSON object")
		}
		return 0, 0, errModelKeyNotFound
	}

	found := false
	seenFold := false
	foundStart, foundEnd := 0, 0

	for i < len(data) {
		if data[i] != '"' {
			return 0, 0, errors.New("expected JSON object key string")
		}
		keyEnd, err := scanJSONString(data, i)
		if err != nil {
			return 0, 0, err
		}
		var key string
		if err := json.Unmarshal(data[i:keyEnd], &key); err != nil {
			return 0, 0, err
		}
		i = skipJSONWS(data, keyEnd)
		if i >= len(data) || data[i] != ':' {
			return 0, 0, errors.New("expected ':' after object key")
		}
		valStart := skipJSONWS(data, i+1)
		valEnd, err := scanJSONValue(data, valStart)
		if err != nil {
			return 0, 0, err
		}
		// Match case-insensitively to reject smuggling like {"model":"x","Model":"y"}
		// against Go-based upstreams (e.g. Ollama/LocalAI) whose JSON struct decoders fold case.
		if strings.EqualFold(key, targetKey) {
			if seenFold {
				return 0, 0, fmt.Errorf("%w: %q", errDuplicateJSONKey, targetKey)
			}
			seenFold = true
			if key == targetKey {
				found = true
				foundStart, foundEnd = valStart, valEnd
			}
		}
		i = skipJSONWS(data, valEnd)
		if i >= len(data) {
			return 0, 0, errors.New("unexpected end of JSON object")
		}
		if data[i] == '}' {
			if skipJSONWS(data, i+1) != len(data) {
				return 0, 0, errors.New("unexpected trailing data after JSON object")
			}
			if !found {
				return 0, 0, errModelKeyNotFound
			}
			return foundStart, foundEnd, nil
		}
		if data[i] != ',' {
			return 0, 0, errors.New("expected ',' or '}' in JSON object")
		}
		i = skipJSONWS(data, i+1)
	}
	return 0, 0, errors.New("unterminated JSON object")
}

func skipJSONWS(data []byte, i int) int {
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func scanJSONString(data []byte, i int) (int, error) {
	if i >= len(data) || data[i] != '"' {
		return 0, errors.New("expected string start")
	}
	i++
	for i < len(data) {
		switch data[i] {
		case '\\':
			i += 2
		case '"':
			return i + 1, nil
		default:
			i++
		}
	}
	return 0, errors.New("unterminated JSON string")
}

func scanJSONValue(data []byte, i int) (int, error) {
	if i >= len(data) {
		return 0, errors.New("unexpected end of JSON value")
	}
	switch data[i] {
	case '"':
		return scanJSONString(data, i)
	case '{', '[':
		depth := 0
		for i < len(data) {
			switch data[i] {
			case '"':
				next, err := scanJSONString(data, i)
				if err != nil {
					return 0, err
				}
				i = next
			case '{', '[':
				depth++
				i++
			case '}', ']':
				depth--
				i++
				if depth == 0 {
					return i, nil
				}
			default:
				i++
			}
		}
		return 0, errors.New("unterminated JSON container")
	default:
		// number, true, false, null
		start := i
		for i < len(data) {
			switch data[i] {
			case ' ', '\t', '\r', '\n', ',', '}', ']':
				if i == start {
					return 0, errors.New("empty JSON primitive")
				}
				return i, nil
			default:
				i++
			}
		}
		return i, nil
	}
}

// readAndInspectBody reads the size-capped request body, inspects it for routing and
// rejects a missing, non-string or duplicate top-level `"model"` key, so a client cannot
// smuggle a second `"model"` key past model selection. On failure it has already written
// the error response and returns ok=false.
func (s *Server) readAndInspectBody(w http.ResponseWriter, r *http.Request) (body []byte, ins tokenest.Inspection, ok bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body exceeds %d byte limit", maxRequestBodyBytes))
			return nil, ins, false
		}
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return nil, ins, false
	}

	ins, err = s.estimator.InspectBody(body)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return nil, ins, false
	}
	if _, _, err := findObjectKeyStringValueSpan(body, "model"); err != nil {
		if errors.Is(err, errDuplicateJSONKey) {
			writeJSONError(w, http.StatusBadRequest, "duplicate top-level 'model' field is not permitted")
			return nil, ins, false
		}
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid 'model' field: %v", err))
		return nil, ins, false
	}
	return body, ins, true
}

// lowerHeaderMap flattens request headers to lower-cased names and first values, the
// shape CEL routing rules see as `headers`.
func lowerHeaderMap(h http.Header) map[string]string {
	headers := make(map[string]string, len(h))
	for k, vals := range h {
		if len(vals) > 0 {
			headers[strings.ToLower(k)] = vals[0]
		}
	}
	return headers
}

// copyAnthropicHeaders forwards the Anthropic protocol headers, defaulting the version.
func copyAnthropicHeaders(dst, src http.Header) {
	if v := src.Get("anthropic-version"); v != "" {
		dst.Set("anthropic-version", v)
	} else {
		dst.Set("anthropic-version", "2023-06-01")
	}
	if beta := src.Get("anthropic-beta"); beta != "" {
		dst.Set("anthropic-beta", beta)
	}
}

// setUpstreamKey sets the upstream key in the header style the provider expects for the
// dialect being spoken; an empty key (keyless provider) sets nothing. The style comes
// from the provider's dialect_auth entry or the inferred default: bearer on the OpenAI
// wire, x-api-key on the Anthropic wire, and both when an OpenAI-primary provider serves
// Anthropic (such servers commonly accept only bearer auth on every route).
func setUpstreamKey(h http.Header, p *config.ProviderConfig, dialect, key string) {
	if key == "" {
		return
	}
	style := p.AuthStyleFor(dialect)
	if style == config.AuthStyleXAPIKey || style == config.AuthStyleBoth {
		h.Set("x-api-key", key)
	}
	if style == config.AuthStyleBearer || style == config.AuthStyleBoth {
		h.Set("Authorization", "Bearer "+key)
	}
}

func extractAPIKey(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); auth != "" {
		if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
			return strings.TrimSpace(auth[7:])
		}
	}
	return strings.TrimSpace(r.Header.Get("x-api-key"))
}

func isKeyAuthStatus(code int) bool {
	return code == http.StatusUnauthorized ||
		code == http.StatusPaymentRequired
}

func isRetryableStatus(code int) bool {
	return isKeyAuthStatus(code) ||
		code == http.StatusRequestTimeout ||
		code == http.StatusTooManyRequests ||
		code == http.StatusInternalServerError ||
		code == http.StatusBadGateway ||
		code == http.StatusServiceUnavailable ||
		code == http.StatusGatewayTimeout ||
		code == 529 // Anthropic overloaded
}

func mapRoutingErrorStatus(err error) int {
	switch {
	case errors.Is(err, router.ErrUnauthorized):
		return http.StatusUnauthorized
	case errors.Is(err, router.ErrModelNotAllowed), errors.Is(err, router.ErrLocalOnlyViolation):
		return http.StatusForbidden
	case errors.Is(err, router.ErrModelNotFound):
		return http.StatusNotFound
	case errors.Is(err, config.ErrUnknownModifier),
		errors.Is(err, router.ErrCapabilityMismatch),
		errors.Is(err, router.ErrDialectMismatch):
		return http.StatusBadRequest
	default:
		return http.StatusServiceUnavailable
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "marv_error",
		},
	})
}

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "marv_" + hex.EncodeToString(b[:])
}
