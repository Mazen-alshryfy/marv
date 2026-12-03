package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
	"github.com/mwpastore/marv/internal/tokenest"
)

const maxRequestBodyBytes = 32 * 1024 * 1024 // 32 MiB

// Server wires the inference data plane and isolated admin control plane.
type Server struct {
	router    *router.Router
	catalog   *catalog.Catalog
	estimator *tokenest.Estimator
	telemetry *telemetry.Collector
	client    *http.Client
}

func New(rt *router.Router, cat *catalog.Catalog, tel *telemetry.Collector) *Server {
	cfg := rt.Snapshot().Cfg
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   cfg.Server.Timeouts.Dial.Duration,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: cfg.Server.Timeouts.TTFT.Duration,
		DisableCompression:    false,
	}
	return &Server{
		router:    rt,
		catalog:   cat,
		estimator: tokenest.New(),
		telemetry: tel,
		client: &http.Client{
			Transport: transport,
			// Never follow redirects upstream (prevents local -> off-prem redirect leak).
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// DataHandler returns the HTTP mux for the client-facing inference data plane.
func (s *Server) DataHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", s.handleListModels)
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		s.handleInference(w, r, "openai", "/v1/chat/completions")
	})
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) {
		s.handleInference(w, r, "anthropic", "/v1/messages")
	})
	return mux
}

// AdminHandler returns the HTTP mux for the isolated admin/observability listener.
func (s *Server) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !s.catalog.Ready() {
			http.Error(w, `{"status":"not_ready"}`, http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	})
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
	return mux
}

func (s *Server) withAdminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		adminKey := s.router.Snapshot().Cfg.Server.AdminKey
		if adminKey != "" {
			got := extractAPIKey(r)
			if got != adminKey {
				writeJSONError(w, http.StatusUnauthorized, "invalid admin key")
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) handleListModels(w http.ResponseWriter, r *http.Request) {
	secret := extractAPIKey(r)
	if _, _, err := s.router.Authenticate(secret); err != nil {
		writeJSONError(w, http.StatusUnauthorized, err.Error())
		return
	}

	healthyOnly := r.URL.Query().Get("healthy_only") == "true"
	entries := s.catalog.ListExposed()

	type modelObj struct {
		ID               string               `json:"id"`
		Object           string               `json:"object"`
		OwnedBy          string               `json:"owned_by"`
		MarvStatus       catalog.HealthStatus `json:"marv_status"`
		MarvStatusReason string               `json:"marv_status_reason,omitempty"`
		MarvLocal        bool                 `json:"marv_local"`
		MarvVirtual      bool                 `json:"marv_virtual"`
		MarvCapabilities *config.Capabilities `json:"marv_capabilities,omitempty"`
	}

	data := make([]modelObj, 0, len(entries))
	for _, e := range entries {
		if healthyOnly && e.Status != catalog.StatusHealthy {
			continue
		}
		data = append(data, modelObj{
			ID:               e.ID,
			Object:           "model",
			OwnedBy:          e.Provider,
			MarvStatus:       e.Status,
			MarvStatusReason: e.StatusReason,
			MarvLocal:        e.Local,
			MarvVirtual:      e.Virtual,
			MarvCapabilities: e.Capabilities,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data":   data,
	})
}

func (s *Server) handleInference(w http.ResponseWriter, r *http.Request, clientDialect, endpointPath string) {
	start := time.Now()
	reqID := newRequestID()

	secret := extractAPIKey(r)
	vkID, vkCfg, authErr := s.router.Authenticate(secret)
	if authErr != nil {
		writeJSONError(w, http.StatusUnauthorized, authErr.Error())
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	ins, err := s.estimator.InspectBody(body)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	headers := make(map[string]string, len(r.Header))
	for k, vals := range r.Header {
		if len(vals) > 0 {
			headers[strings.ToLower(k)] = vals[0]
		}
	}

	dec, routeErr := s.router.Route(r.Context(), router.Request{
		VirtualKeySecret: secret,
		RequestedModel:   ins.Model,
		Headers:          headers,
		Capabilities:     ins.Capabilities,
		PromptExcerpt:    ins.ClassifierExcerpt,
	})

	rec := telemetry.DecisionRecord{
		Timestamp:        start.UTC(),
		RequestID:        reqID,
		VirtualKeyID:     vkID,
		RequestedModel:   ins.Model,
		RequestBodyDebug: s.telemetry.SanitizeDebugBody(body, dec != nil && dec.LocalOnly, vkCfg.DebugLogging),
	}
	if dec != nil {
		rec.LocalOnly = dec.LocalOnly
		rec.MatchedRule = dec.MatchedRule
		rec.UsedTopCatchAll = dec.UsedTopCatchAll
		rec.VirtualPath = dec.VirtualPath
		rec.PrunedClasses = dec.PrunedClasses
		rec.ClassifierModel = dec.ClassifierModel
		rec.ClassifierChoice = dec.ClassifierChoice
		rec.ClassifierMs = dec.ClassifierLatency.Milliseconds()
		rec.UsedCatchAll = dec.UsedCatchAll
	}

	if routeErr != nil {
		status := mapRoutingErrorStatus(routeErr)
		rec.StatusCode = status
		rec.Error = routeErr.Error()
		rec.DurationMs = time.Since(start).Milliseconds()
		s.telemetry.RecordDecision(rec)
		writeJSONError(w, status, routeErr.Error())
		return
	}

	// Attempt candidates in order with pre-first-byte runtime fallback!
	var lastErr error
	var lastRespStatus int
	var lastRespBody []byte
	var lastRespContentType string

	for i, cand := range dec.Candidates {
		rec.Attempts = i + 1

		// HARD PRE-EGRESS PRIVACY INVARIANT (defense-in-depth, spec §2.7).
		if dec.LocalOnly && !cand.Local {
			rec.StatusCode = http.StatusForbidden
			rec.Error = "pre-egress local-only invariant violation"
			rec.DurationMs = time.Since(start).Milliseconds()
			s.telemetry.RecordDecision(rec)
			writeJSONError(w, http.StatusForbidden, rec.Error)
			return
		}

		// Phase 1 supports lossless same-dialect passthrough; cross-dialect arrives in Phase 3.
		if cand.ProviderCfg.Dialect != clientDialect {
			lastErr = fmt.Errorf("cross-dialect translation (%s -> %s) not yet enabled for %s", clientDialect, cand.ProviderCfg.Dialect, cand.CanonicalID)
			if i+1 < len(dec.Candidates) {
				s.telemetry.RecordFallback(cand.CanonicalID, dec.Candidates[i+1].CanonicalID, "dialect_mismatch")
				continue
			}
			break
		}

		rewritten, err := rewriteJSONModel(body, cand.UpstreamModel)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "failed to rewrite model field")
			return
		}

		upstreamURL := cand.ProviderCfg.BaseURL + endpointPath
		upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstreamURL, bytes.NewReader(rewritten))
		if err != nil {
			lastErr = err
			continue
		}
		upReq.Header.Set("Content-Type", "application/json")
		if accept := r.Header.Get("Accept"); accept != "" {
			upReq.Header.Set("Accept", accept)
		}
		// Forward Anthropic version/beta headers losslessly on Anthropic passthrough.
		if clientDialect == "anthropic" {
			if v := r.Header.Get("anthropic-version"); v != "" {
				upReq.Header.Set("anthropic-version", v)
			} else {
				upReq.Header.Set("anthropic-version", "2023-06-01")
			}
			if beta := r.Header.Get("anthropic-beta"); beta != "" {
				upReq.Header.Set("anthropic-beta", beta)
			}
		}
		// Inject upstream key (or strip completely for keyless providers).
		if upKey := s.catalog.SelectKey(cand.ProviderID); upKey != "" {
			if cand.ProviderCfg.Dialect == "anthropic" {
				upReq.Header.Set("x-api-key", upKey)
			} else {
				upReq.Header.Set("Authorization", "Bearer "+upKey)
			}
		}

		attemptStart := time.Now()
		upResp, err := s.client.Do(upReq)
		if err != nil {
			// If downstream client disconnected, abort immediately without falling back.
			if r.Context().Err() != nil {
				rec.StatusCode = 499
				rec.Error = "client disconnected"
				rec.DurationMs = time.Since(start).Milliseconds()
				s.telemetry.RecordDecision(rec)
				return
			}
			lastErr = err
			if i+1 < len(dec.Candidates) {
				s.telemetry.RecordFallback(cand.CanonicalID, dec.Candidates[i+1].CanonicalID, "transport_error")
				continue
			}
			break
		}

		// Pre-first-byte retryable status check (429 / 5xx / 529 / 408).
		if isRetryableStatus(upResp.StatusCode) {
			errBody, _ := io.ReadAll(io.LimitReader(upResp.Body, 256*1024))
			retryAfter := parseRetryAfterHeader(upResp.Header.Get("Retry-After"))
			upResp.Body.Close()

			s.catalog.RecordPassiveFailure(cand.ProviderID, upResp.StatusCode, retryAfter)
			lastRespStatus = upResp.StatusCode
			lastRespBody = errBody
			lastRespContentType = upResp.Header.Get("Content-Type")
			lastErr = fmt.Errorf("upstream HTTP %d", upResp.StatusCode)

			if i+1 < len(dec.Candidates) {
				s.telemetry.RecordFallback(cand.CanonicalID, dec.Candidates[i+1].CanonicalID, strconv.Itoa(upResp.StatusCode))
				continue
			}
			break
		}

		// Commit boundary reached! Stream or return this upstream response to the client.
		rec.UpstreamProvider = cand.ProviderID
		rec.UpstreamModel = cand.UpstreamModel
		rec.StatusCode = upResp.StatusCode
		rec.TTFTMs = time.Since(attemptStart).Milliseconds()

		// Set routing transparency headers.
		w.Header().Set("X-Marv-Request-ID", reqID)
		w.Header().Set("X-Marv-Model", cand.CanonicalID)
		w.Header().Set("X-Marv-Route", dec.FormatRouteHeader())
		if dec.LocalOnly {
			w.Header().Set("X-Marv-Local-Only", "true")
		}
		if ct := upResp.Header.Get("Content-Type"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}

		isSSE := strings.Contains(strings.ToLower(upResp.Header.Get("Content-Type")), "text/event-stream")
		if isSSE {
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("X-Accel-Buffering", "no")
			w.WriteHeader(upResp.StatusCode)
			s.streamSSE(r.Context(), w, upResp.Body)
			upResp.Body.Close()
		} else {
			respBody, _ := io.ReadAll(io.LimitReader(upResp.Body, maxRequestBodyBytes))
			upResp.Body.Close()
			if upResp.StatusCode >= 200 && upResp.StatusCode < 300 && dec.ResponseModelMode == "requested" {
				if patched, err := rewriteJSONModel(respBody, dec.RequestedModel); err == nil {
					respBody = patched
				}
			}
			rec.ResponseBodyDebug = s.telemetry.SanitizeDebugBody(respBody, dec.LocalOnly, vkCfg.DebugLogging)
			w.WriteHeader(upResp.StatusCode)
			_, _ = w.Write(respBody)
		}

		rec.DurationMs = time.Since(start).Milliseconds()
		s.telemetry.RecordDecision(rec)
		return
	}

	// All candidates exhausted.
	if lastRespStatus > 0 {
		rec.StatusCode = lastRespStatus
		rec.Error = lastErr.Error()
		rec.DurationMs = time.Since(start).Milliseconds()
		s.telemetry.RecordDecision(rec)
		if lastRespContentType != "" {
			w.Header().Set("Content-Type", lastRespContentType)
		}
		w.WriteHeader(lastRespStatus)
		_, _ = w.Write(lastRespBody)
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
	writeJSONError(w, http.StatusBadGateway, rec.Error)
}

func (s *Server) streamSSE(ctx context.Context, w http.ResponseWriter, body io.Reader) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{}) // disable write deadline for long-running SSE streams

	reader := bufio.NewReaderSize(body, 32*1024)
	for {
		if ctx.Err() != nil {
			return
		}
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if _, wErr := w.Write(line); wErr != nil {
				return
			}
			_ = rc.Flush()
		}
		if err != nil {
			return
		}
	}
}

// rewriteJSONModel replaces only the top-level `"model"` key while preserving all other fields verbatim.
func rewriteJSONModel(body []byte, newModel string) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, err
	}
	encodedModel, err := json.Marshal(newModel)
	if err != nil {
		return nil, err
	}
	obj["model"] = encodedModel
	return json.Marshal(obj)
}

func extractAPIKey(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); auth != "" {
		if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
			return strings.TrimSpace(auth[7:])
		}
	}
	return strings.TrimSpace(r.Header.Get("x-api-key"))
}

func isRetryableStatus(code int) bool {
	return code == http.StatusRequestTimeout ||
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
	case errors.Is(err, config.ErrUnknownModifier):
		return http.StatusBadRequest
	default:
		return http.StatusServiceUnavailable
	}
}

func parseRetryAfterHeader(raw string) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return 0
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
