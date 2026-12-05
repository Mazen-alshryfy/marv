package telemetry

import (
	"context"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mwpastore/marv/internal/config"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// PrunedClass records a single pre-classification prune attributed to its exact virtual model.
type PrunedClass struct {
	VirtualModel string `json:"virtual_model"`
	Class        string `json:"class"`
	Reason       string `json:"reason"`
}

// DecisionRecord is one structured request/response routing log stored in the ring buffer.
type DecisionRecord struct {
	Timestamp        time.Time `json:"timestamp"`
	RequestID        string    `json:"request_id"`
	TraceID          string    `json:"trace_id,omitempty"`
	SpanID           string    `json:"span_id,omitempty"` // root span ID when OTLP export is on
	ParentSpanID     string    `json:"-"`
	TraceNotSampled  bool      `json:"-"` // caller's traceparent cleared the sampled flag
	VirtualKeyID     string    `json:"virtual_key_id"`
	RequestedModel   string    `json:"requested_model"`
	Endpoint         string    `json:"endpoint,omitempty"`    // client-facing inference path, e.g. /v1/responses
	RouteModel       string    `json:"route_model,omitempty"` // config-bounded identity used for metrics
	UpstreamProvider string    `json:"upstream_provider,omitempty"`
	UpstreamModel    string    `json:"upstream_model,omitempty"`
	ClientDialect    string    `json:"client_dialect,omitempty"`   // wire dialect of the client request
	UpstreamDialect  string    `json:"upstream_dialect,omitempty"` // wire dialect spoken to the upstream
	Translated       bool      `json:"translated,omitempty"`       // true when cross-dialect translation ran
	ThinkingMapping  string    `json:"thinking_mapping,omitempty"` // translation mapped a thinking level, e.g. "xhigh->high" (last translated attempt)
	UpstreamHost     string    `json:"upstream_host,omitempty"`    // host:port the last attempt was sent to
	LocalOnly        bool      `json:"local_only"`
	MatchedRule      string    `json:"matched_rule,omitempty"`
	UsedTopCatchAll  bool      `json:"used_top_catch_all,omitempty"`
	// StatePin says how upstream-held Responses API state steered the request: one of
	// the StatePin* values, or "" when it did not. It is set as soon as the state decides
	// something, so it is present on a request that was then refused or never reached an
	// upstream, and it is never weakened by a later candidate.
	StatePin          string        `json:"state_pin,omitempty"`
	VirtualPath       []string      `json:"virtual_path,omitempty"`
	PrunedClasses     []PrunedClass `json:"pruned_classes,omitempty"`
	ClassifierModel   string        `json:"classifier_model,omitempty"`
	ClassifierChoice  string        `json:"classifier_choice,omitempty"`
	ClassifierError   string        `json:"classifier_error,omitempty"`
	ClassifierMs      int64         `json:"classifier_ms,omitempty"`
	UsedCatchAll      bool          `json:"used_catch_all,omitempty"`
	Attempts          int           `json:"attempts"`
	StatusCode        int           `json:"status_code"`
	TTFTMs            int64         `json:"ttft_ms,omitempty"`
	Usage             *TokenUsage   `json:"usage,omitempty"` // upstream-reported token usage; nil when none was reported
	DurationMs        int64         `json:"duration_ms"`
	Error             string        `json:"error,omitempty"`
	RequestBodyDebug  string        `json:"request_body_debug,omitempty"`
	ResponseBodyDebug string        `json:"response_body_debug,omitempty"`

	// ClassifierHops has one entry per classifier run (nested virtual models each
	// classify), with real start times for the OTLP classifier spans.
	ClassifierHops []ClassifierHop `json:"-"`

	// UpstreamAttempts has one entry per upstream attempt when the request is traced
	// (see BeginUpstreamAttempt), exported as per-attempt client spans.
	UpstreamAttempts []UpstreamAttempt `json:"-"`

	// CapabilityRejections lists targets dropped by a capability check and where
	// the failing value came from (embedded table rule and source URL, config, discovery).
	CapabilityRejections []CapabilityRejection `json:"capability_rejections,omitempty"`

	approxBytes int64
}

// ClassifierHop is one classifier run within a request. Error is the raw log-only text
// and is exported only as a ClassifierErrorType code.
type ClassifierHop struct {
	VirtualModel string
	Model        string
	Choice       string
	Error        string
	Start        time.Time
	Latency      time.Duration
	// Attempts has one entry per classifier model actually called in this hop, in order;
	// each becomes its own classifier span.
	Attempts []ClassifierAttempt
}

// ClassifierAttempt is one classifier call within a hop. Error is raw log-only text,
// exported only as a ClassifierErrorType code; "" means this call produced the choice.
type ClassifierAttempt struct {
	Model   string
	Error   string
	Start   time.Time
	Latency time.Duration
}

// TraceContext is the trace identity of one request.
type TraceContext struct {
	TraceID      string
	ParentSpanID string
	SpanID       string // marv's root span, when OTLP export is enabled
	Sampled      bool
}

// RingBuffer stores recent DecisionRecords capped strictly by total byte budget.
type RingBuffer struct {
	mu       sync.Mutex
	maxBytes int64
	curBytes int64
	entries  []DecisionRecord
}

func NewRingBuffer(maxBytes int64) *RingBuffer {
	if maxBytes <= 0 {
		maxBytes = 16 * 1024 * 1024
	}
	return &RingBuffer{maxBytes: maxBytes}
}

func (rb *RingBuffer) Push(rec DecisionRecord) {
	rec.approxBytes = estimateRecordBytes(rec)
	rb.mu.Lock()
	defer rb.mu.Unlock()
	rb.entries = append(rb.entries, rec)
	rb.curBytes += rec.approxBytes
	for len(rb.entries) > 1 && rb.curBytes > rb.maxBytes {
		rb.curBytes -= rb.entries[0].approxBytes
		rb.entries = rb.entries[1:]
	}
}

// Recent returns up to limit most recent entries (newest first).
func (rb *RingBuffer) Recent(limit int) []DecisionRecord {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	n := len(rb.entries)
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]DecisionRecord, 0, limit)
	for i := n - 1; i >= n-limit; i-- {
		out = append(out, rb.entries[i])
	}
	return out
}

func (rb *RingBuffer) SizeBytes() int64 {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	return rb.curBytes
}

func estimateRecordBytes(r DecisionRecord) int64 {
	n := 256 +
		len(r.RequestID) +
		len(r.TraceID) +
		len(r.SpanID) +
		len(r.ParentSpanID) +
		len(r.VirtualKeyID) +
		len(r.RequestedModel) +
		len(r.Endpoint) +
		len(r.RouteModel) +
		len(r.UpstreamProvider) +
		len(r.UpstreamModel) +
		len(r.ClientDialect) +
		len(r.UpstreamDialect) +
		len(r.ThinkingMapping) +
		len(r.UpstreamHost) +
		len(r.MatchedRule) +
		len(r.ClassifierModel) +
		len(r.ClassifierChoice) +
		len(r.ClassifierError) +
		len(r.Error) +
		len(r.RequestBodyDebug) +
		len(r.ResponseBodyDebug)
	for _, vp := range r.VirtualPath {
		n += len(vp) + 16
	}
	for _, pc := range r.PrunedClasses {
		n += len(pc.VirtualModel) + len(pc.Class) + len(pc.Reason) + 48
	}
	for _, h := range r.ClassifierHops {
		n += len(h.VirtualModel) + len(h.Model) + len(h.Choice) + len(h.Error) + 64
		for _, a := range h.Attempts {
			n += len(a.Model) + len(a.Error) + 64
		}
	}
	for _, a := range r.UpstreamAttempts {
		n += len(a.SpanID) + len(a.Provider) + len(a.Model) + len(a.Host) + len(a.FallbackReason) + len(a.ErrorType) + 128
	}
	n += capabilityRejectionsBytes(r.CapabilityRejections)
	return int64(n)
}

// Collector aggregates slog structured logs, the byte-capped ring buffer, and Prometheus metrics.
// The values of DecisionRecord.StatePin, which are also the `state_pin` label values of
// marv_response_state_pinned_requests_total.
const (
	StatePinTarget    = "target"     // routed to the target holding the state instead of through a virtual model
	StatePinKey       = "key"        // sent with the provider key that created the state
	StatePinTargetKey = "target+key" // both
)

type Collector struct {
	cfg        config.TelemetryConfig
	logger     *slog.Logger
	ring       *RingBuffer
	registry   *prometheus.Registry
	reqTotal   *prometheus.CounterVec
	reqDur     *prometheus.HistogramVec
	ttftDur    *prometheus.HistogramVec
	clfDur     *prometheus.HistogramVec
	fbTotal    *prometheus.CounterVec
	pruneTotal *prometheus.CounterVec
	dialectNS  *prometheus.CounterVec
	countTok   *prometheus.CounterVec
	statePin   *prometheus.CounterVec
	tokens     *tokenMetrics
	otlp       *otlpExporter
}

func New(cfg config.TelemetryConfig, logger *slog.Logger) *Collector {
	if logger == nil {
		logger = slog.Default()
	}
	reg := prometheus.NewRegistry()

	// Note: uses config-bounded `route_model` (never raw client-supplied requested_model)
	// so Prometheus label cardinality remains strictly bounded.
	reqTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "marv_requests_total",
		Help: "Total inference requests handled by marv.",
	}, []string{"virtual_key", "route_model", "upstream_provider", "upstream_model", "status", "local_only"})

	reqDur := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "marv_request_duration_seconds",
		// End-to-end LLM completions routinely exceed prometheus.DefBuckets'
		// 10s top bucket, which would push every reasoning/agentic request into
		// the implicit +Inf bucket and make latency quantiles meaningless (the
		// dashboard can only report "> top bucket" once it gets there).
		Help:    "Total end-to-end request duration in seconds.",
		Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60, 90, 120, 300, 600},
	}, []string{"upstream_provider", "upstream_model"})

	ttftDur := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "marv_ttft_seconds",
		// Reasoning models can stay silent for minutes before the first token,
		// so the TTFT histogram has to reach well past the old 30s bound.
		Help:    "Time to first token/byte from upstream in seconds.",
		Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 20, 30, 60, 120, 300},
	}, []string{"upstream_provider", "upstream_model"})

	clfDur := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "marv_classifier_duration_seconds",
		Help:    "Classifier invocation latency in seconds.",
		Buckets: []float64{0.02, 0.05, 0.1, 0.25, 0.5, 1, 2, 5},
	}, []string{"classifier_model", "outcome"})

	fbTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "marv_fallbacks_total",
		Help: "Count of runtime fallbacks between candidate targets.",
	}, []string{"from_model", "to_model", "reason"})

	pruneTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "marv_pruned_classes_total",
		Help: "Count of candidate classes pruned before classification.",
	}, []string{"virtual_model", "reason"})

	dialectNS := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "marv_declared_dialect_unsupported_total",
		Help: "Upstream 404/405 responses to a request in a non-primary dialect the provider declares natively.",
	}, []string{"provider", "dialect", "status"})

	// Token-count requests are kept out of marv_requests_total and the latency histograms
	// so they do not skew inference metrics; this counter is their only metric.
	countTok := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "marv_count_tokens_total",
		Help: "POST /v1/messages/count_tokens requests by where the answer came from (upstream or marv's estimate) and why.",
	}, []string{"source", "reason"})

	// state_pin takes only the StatePin* values: RecordDecision counts nothing else.
	statePin := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "marv_response_state_pinned_requests_total",
		Help: "Responses API requests steered by upstream-held state marv knew about, by state_pin: key (sent with the provider key holding it), target (sent to the target holding it instead of through the requested virtual model) or target+key.",
	}, []string{"state_pin"})

	otlpSpans := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "marv_otlp_spans_total",
		Help: "Trace spans handled by the OTLP exporter, by outcome: exported, rejected (collector partial success), failed (export failed after retries or was abandoned at shutdown) or dropped (queue full, or recorded after shutdown began).",
	}, []string{"outcome"})

	reg.MustRegister(reqTotal, reqDur, ttftDur, clfDur, fbTotal, pruneTotal, dialectNS, countTok, statePin, otlpSpans)
	tokens := newTokenMetrics()
	reg.MustRegister(tokens.collectors()...)

	return &Collector{
		cfg:        cfg,
		logger:     logger,
		ring:       NewRingBuffer(cfg.RingBufferMaxBytes),
		registry:   reg,
		reqTotal:   reqTotal,
		reqDur:     reqDur,
		ttftDur:    ttftDur,
		clfDur:     clfDur,
		fbTotal:    fbTotal,
		pruneTotal: pruneTotal,
		dialectNS:  dialectNS,
		countTok:   countTok,
		statePin:   statePin,
		tokens:     tokens,
		otlp:       newOTLPExporter(cfg.OTLP, logger, otlpSpans),
	}
}

// StartTrace extracts an incoming W3C traceparent header when present, or generates a new
// trace ID when OTLP export is enabled so slog logs and Tempo traces share a trace_id.
// marv ingests the caller's context but does not inject traceparent into upstream or
// classifier requests. Sampling is parent-based and decided here, before any span exists:
// a caller's traceparent decides by its sampled flag (an unsampled request gets its
// trace_id logged but no spans exported); a request without one is sampled by
// telemetry.otlp.sample_ratio applied to its new trace ID (default 1: export everything).
func (c *Collector) StartTrace(traceparent string) TraceContext {
	otlpOn := c != nil && c.otlp != nil
	tc := TraceContext{Sampled: true}
	if tid, pid, sampled, ok := ParseTraceparent(traceparent); ok {
		tc.TraceID, tc.ParentSpanID, tc.Sampled = tid, pid, sampled
	} else if otlpOn {
		tc.TraceID = NewTraceID()
		tc.Sampled = traceIDRatioSampled(tc.TraceID, c.cfg.OTLP.EffectiveSampleRatio())
	}
	if otlpOn && tc.Sampled {
		tc.SpanID = NewSpanID()
	}
	return tc
}

// Shutdown flushes any queued OTLP spans before process exit.
func (c *Collector) Shutdown(ctx context.Context) error {
	if c == nil || c.otlp == nil {
		return nil
	}
	return c.otlp.Shutdown(ctx)
}

// RecordCountTokens counts one token-count request. source is "upstream", "estimated"
// or "rejected"; reason is a small fixed vocabulary set by the proxy.
func (c *Collector) RecordCountTokens(source, reason string) {
	c.countTok.WithLabelValues(source, reason).Inc()
}

// RecordDeclaredDialectUnsupported counts an upstream 404/405 answer to a request sent
// in a dialect the provider declares natively but which is not its primary dialect.
func (c *Collector) RecordDeclaredDialectUnsupported(provider, dialect string, status int) {
	c.dialectNS.WithLabelValues(provider, dialect, strconv.Itoa(status)).Inc()
}

func (c *Collector) MetricsHandler() http.Handler {
	return promhttp.HandlerFor(c.registry, promhttp.HandlerOpts{})
}

func (c *Collector) Registry() *prometheus.Registry {
	return c.registry
}

func (c *Collector) RingBuffer() *RingBuffer {
	return c.ring
}

var (
	base64DataURLRe       = regexp.MustCompile(`data:[^;,\s"]+;base64,[A-Za-z0-9+/=]{64,}`)
	anthropicBase64DataRe = regexp.MustCompile(`("data"\s*:\s*")([A-Za-z0-9+/=]{64,})(")`)
)

// SanitizeDebugBody strips base64 image/media payloads (both OpenAI data: URLs and
// Anthropic base64 JSON blocks), enforces UTF-8-safe byte caps, and redacts `:local-only` bodies.
func (c *Collector) SanitizeDebugBody(body []byte, redactLocalOnly bool, debugEnabled bool) string {
	if !debugEnabled || len(body) == 0 {
		return ""
	}
	if redactLocalOnly && c.cfg.ShouldRedactLocalOnlyBodies() {
		return "[REDACTED: local-only request]"
	}
	s := base64DataURLRe.ReplaceAllString(string(body), "data:[base64-redacted]")
	s = anthropicBase64DataRe.ReplaceAllString(s, `${1}[base64-redacted]${3}`)
	maxLen := c.cfg.DebugBodyMaxBytes
	if maxLen > 0 && len(s) > maxLen {
		s = truncateUTF8Bytes(s, maxLen) + "...[truncated]"
	}
	return s
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func (c *Collector) RecordDecision(rec DecisionRecord) {
	c.ring.Push(rec)
	if c.otlp != nil {
		c.otlp.EnqueueDecision(rec)
	}

	localStr := "false"
	if rec.LocalOnly {
		localStr = "true"
	}
	statusStr := "0"
	if rec.StatusCode > 0 {
		statusStr = strconv.Itoa(rec.StatusCode)
	}
	routeModel := rec.RouteModel
	if routeModel == "" {
		routeModel = "unknown"
	}
	c.reqTotal.WithLabelValues(rec.VirtualKeyID, routeModel, rec.UpstreamProvider, rec.UpstreamModel, statusStr, localStr).Inc()
	if rec.UpstreamProvider != "" {
		c.reqDur.WithLabelValues(rec.UpstreamProvider, rec.UpstreamModel).Observe(float64(rec.DurationMs) / 1000.0)
		if rec.TTFTMs > 0 {
			c.ttftDur.WithLabelValues(rec.UpstreamProvider, rec.UpstreamModel).Observe(float64(rec.TTFTMs) / 1000.0)
		}
	}
	c.tokens.record(&rec)
	// Only the known values become label values, so a caller cannot grow the series.
	switch rec.StatePin {
	case StatePinTarget, StatePinKey, StatePinTargetKey:
		c.statePin.WithLabelValues(rec.StatePin).Inc()
	}
	if rec.ClassifierModel != "" {
		outcome := rec.ClassifierChoice
		if strings.HasPrefix(outcome, "error") {
			outcome = "error"
		}
		c.clfDur.WithLabelValues(rec.ClassifierModel, outcome).Observe(float64(rec.ClassifierMs) / 1000.0)
	}
	for _, p := range rec.PrunedClasses {
		vm := p.VirtualModel
		if vm == "" {
			vm = "unknown"
		}
		reason := p.Reason
		if idx := strings.IndexByte(reason, ':'); idx >= 0 {
			reason = reason[:idx]
		}
		c.pruneTotal.WithLabelValues(vm, reason).Inc()
	}

	logAttrs := []any{
		"request_id", rec.RequestID,
		"virtual_key", rec.VirtualKeyID,
		"requested_model", rec.RequestedModel,
		"endpoint", rec.Endpoint,
		"route_model", routeModel,
		"upstream_provider", rec.UpstreamProvider,
		"upstream_model", rec.UpstreamModel,
		"client_dialect", rec.ClientDialect,
		"upstream_dialect", rec.UpstreamDialect,
		"translated", rec.Translated,
		"thinking_mapping", rec.ThinkingMapping,
		"upstream_host", rec.UpstreamHost,
		"local_only", rec.LocalOnly,
		"matched_rule", rec.MatchedRule,
		"virtual_path", rec.VirtualPath,
		"classifier_model", rec.ClassifierModel,
		"classifier_choice", rec.ClassifierChoice,
		"classifier_error", rec.ClassifierError,
		"used_catch_all", rec.UsedCatchAll,
		"attempts", rec.Attempts,
		"status", rec.StatusCode,
		"ttft_ms", rec.TTFTMs,
		"duration_ms", rec.DurationMs,
		"error", rec.Error,
	}
	if len(rec.CapabilityRejections) > 0 {
		logAttrs = append(logAttrs, "capability_rejections", rec.CapabilityRejections)
	}
	if rec.TraceID != "" {
		logAttrs = append(logAttrs, "trace_id", rec.TraceID)
	}
	if rec.SpanID != "" {
		logAttrs = append(logAttrs, "span_id", rec.SpanID)
	}
	c.logger.Info("routing_decision", logAttrs...)
}

func (c *Collector) RecordFallback(fromModel, toModel, reason string) {
	c.fbTotal.WithLabelValues(fromModel, toModel, reason).Inc()
}
