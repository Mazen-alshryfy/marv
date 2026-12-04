package telemetry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mwpastore/marv/internal/config"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	// The queue holds whole decisions (a root span plus its classifier and upstream
	// attempt spans) and is capped by count and by estimated bytes; string attributes are
	// truncated to otlpMaxAttrBytes and child spans per decision are capped, so an
	// entry's size is bounded too: under 100 KiB at worst, a few KiB typically, so the
	// byte cap still admits a few hundred worst-case requests (TestOTLPDecisionSizeBounds).
	otlpQueueCapacity      = 1024
	otlpQueueMaxBytes      = 16 << 20
	otlpMaxBatchSpans      = 64
	otlpMaxBatchBytes      = 1 << 20
	otlpFlushInterval      = 2 * time.Second
	otlpHTTPTimeout        = 5 * time.Second
	otlpMaxAttrBytes       = 256
	otlpMaxEvents          = 32
	otlpMaxClassifierSpans = 8
	otlpMaxAttemptSpans    = 16
	otlpMaxAttempts        = 3
	otlpRetryBaseDelay     = 500 * time.Millisecond
	otlpMaxRetryDelay      = 5 * time.Second
	otlpWarnInterval       = time.Minute
)

// ParseTraceparent parses a W3C Trace Context `traceparent` header
// (`00-<32-hex-trace-id>-<16-hex-parent-id>-<2-hex-flags>`), rejecting all-zero IDs and
// uppercase hex. Version 00 must have exactly four fields; a higher version may carry
// more, which are ignored. sampled is bit 0 of the flags.
func ParseTraceparent(raw string) (traceID, parentSpanID string, sampled, ok bool) {
	parts := strings.Split(strings.TrimSpace(raw), "-")
	if len(parts) < 4 {
		return "", "", false, false
	}
	ver, tid, pid, flags := parts[0], parts[1], parts[2], parts[3]
	if len(ver) != 2 || ver == "ff" || !isLowerHex(ver) {
		return "", "", false, false
	}
	if ver == "00" && len(parts) != 4 {
		return "", "", false, false
	}
	if len(tid) != 32 || !isLowerHex(tid) || isAllZeroHex(tid) {
		return "", "", false, false
	}
	if len(pid) != 16 || !isLowerHex(pid) || isAllZeroHex(pid) {
		return "", "", false, false
	}
	if len(flags) != 2 || !isLowerHex(flags) {
		return "", "", false, false
	}
	f, _ := strconv.ParseUint(flags, 16, 8)
	return tid, pid, f&0x01 == 0x01, true
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isAllZeroHex(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '0' {
			return false
		}
	}
	return true
}

// NewTraceID generates a 16-byte random W3C trace ID encoded as 32 lowercase hex characters.
func NewTraceID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// NewSpanID generates an 8-byte random W3C span ID encoded as 16 lowercase hex characters.
func NewSpanID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// resolveOTLPTracesURL normalizes an OTLP/HTTP base endpoint the way the OTel SDKs treat
// OTEL_EXPORTER_OTLP_ENDPOINT: /v1/traces is appended to whatever path the operator gave
// (http://alloy:4318 and https://host/otlp alike) unless the path already ends with it.
// Userinfo is refused: credentials belong in telemetry.otlp.headers, not in a URL that
// ends up in logs.
func resolveOTLPTracesURL(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return "", false
	}
	if !strings.HasSuffix(u.Path, "/v1/traces") {
		u.Path = strings.TrimSuffix(u.Path, "/") + "/v1/traces"
		u.RawPath = ""
	}
	return u.String(), true
}

// --- OTLP/HTTP JSON wire structures (OpenTelemetry OTLP v1 ExportTraceServiceRequest) ---

type otlpExportRequest struct {
	ResourceSpans []otlpResourceSpans `json:"resourceSpans"`
}

type otlpResourceSpans struct {
	Resource   otlpResource     `json:"resource"`
	ScopeSpans []otlpScopeSpans `json:"scopeSpans"`
}

type otlpResource struct {
	Attributes []otlpKeyValue `json:"attributes"`
}

type otlpScopeSpans struct {
	Scope otlpScope  `json:"scope"`
	Spans []otlpSpan `json:"spans"`
}

type otlpScope struct {
	Name string `json:"name"`
}

type otlpSpan struct {
	TraceID           string         `json:"traceId"`
	SpanID            string         `json:"spanId"`
	ParentSpanID      string         `json:"parentSpanId,omitempty"`
	Name              string         `json:"name"`
	Kind              int            `json:"kind"` // 2 = SERVER, 3 = CLIENT
	StartTimeUnixNano string         `json:"startTimeUnixNano"`
	EndTimeUnixNano   string         `json:"endTimeUnixNano"`
	Attributes        []otlpKeyValue `json:"attributes,omitempty"`
	Events            []otlpEvent    `json:"events,omitempty"`
	Status            otlpStatus     `json:"status"`
}

type otlpEvent struct {
	TimeUnixNano string         `json:"timeUnixNano"`
	Name         string         `json:"name"`
	Attributes   []otlpKeyValue `json:"attributes,omitempty"`
}

type otlpStatus struct {
	Code    int    `json:"code"` // 0 = UNSET, 1 = OK, 2 = ERROR
	Message string `json:"message,omitempty"`
}

type otlpKeyValue struct {
	Key   string       `json:"key"`
	Value otlpAnyValue `json:"value"`
}

type otlpAnyValue struct {
	StringValue *string `json:"stringValue,omitempty"`
	IntValue    *string `json:"intValue,omitempty"` // OTLP JSON encodes int64 as decimal string
	BoolValue   *bool   `json:"boolValue,omitempty"`
}

// attrString truncates every string attribute to otlpMaxAttrBytes: some values (the
// requested model name) are raw client input bounded only by the request body cap.
func attrString(k, v string) otlpKeyValue {
	if len(v) > otlpMaxAttrBytes {
		v = truncateUTF8Bytes(v, otlpMaxAttrBytes)
	}
	return otlpKeyValue{Key: k, Value: otlpAnyValue{StringValue: &v}}
}

func attrInt(k string, v int64) otlpKeyValue {
	s := strconv.FormatInt(v, 10)
	return otlpKeyValue{Key: k, Value: otlpAnyValue{IntValue: &s}}
}

func attrBool(k string, v bool) otlpKeyValue {
	return otlpKeyValue{Key: k, Value: otlpAnyValue{BoolValue: &v}}
}

// Span outcomes counted in marv_otlp_spans_total.
const (
	otlpOutcomeExported = "exported" // accepted by the collector
	otlpOutcomeRejected = "rejected" // collector answered 2xx but listed them in partialSuccess.rejectedSpans
	otlpOutcomeFailed   = "failed"   // export failed after retries, or was abandoned at shutdown
	otlpOutcomeDropped  = "dropped"  // never queued: queue full, or recorded after shutdown began
)

// otlpItem is one decision's spans, queued together so overflow never keeps a child span
// without its root (or the reverse).
type otlpItem struct {
	spans []otlpSpan
	bytes int64
}

// otlpExporter batches spans in memory and posts them asynchronously to an OTLP/HTTP
// collector (such as Grafana Alloy -> Tempo). Enqueue never blocks. Spans carry routing
// metadata only: free-form error text (which can quote prompts or upstream bodies) is
// reduced to a fixed error.type vocabulary before export.
type otlpExporter struct {
	endpoint    string
	logEndpoint string // scheme://host only: the full URL may carry a path or query token
	serviceName string
	headers     map[string]string
	client      *http.Client
	logger      *slog.Logger
	spans       *prometheus.CounterVec

	ch          chan otlpItem
	queuedBytes atomic.Int64
	stopCh      chan struct{}
	doneCh      chan struct{}
	ctx         context.Context // cancelled when Shutdown's deadline expires
	cancel      context.CancelFunc
	closeOnce   sync.Once
	mu          sync.RWMutex
	closed      bool

	warnMu     sync.Mutex
	lastWarn   time.Time
	suppressed int
}

func newOTLPExporter(cfg config.OTLPConfig, logger *slog.Logger, spans *prometheus.CounterVec) *otlpExporter {
	if !cfg.Enabled {
		return nil
	}
	endpoint, ok := resolveOTLPTracesURL(cfg.Endpoint)
	if !ok {
		return nil
	}
	u, _ := url.Parse(endpoint)
	svc := strings.TrimSpace(cfg.ServiceName)
	if svc == "" {
		svc = "marv"
	}
	hdrs := make(map[string]string, len(cfg.Headers))
	for k, v := range cfg.Headers {
		hdrs[k] = v
	}
	if logger == nil {
		logger = slog.Default()
	}
	// Like marv's upstream transports, ignore HTTP(S)_PROXY: an ambient proxy must not
	// receive the collector's auth headers.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	ctx, cancel := context.WithCancel(context.Background())
	exp := &otlpExporter{
		endpoint:    endpoint,
		logEndpoint: u.Scheme + "://" + u.Host,
		serviceName: svc,
		headers:     hdrs,
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		logger: logger,
		spans:  spans,
		ch:     make(chan otlpItem, otlpQueueCapacity),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
		ctx:    ctx,
		cancel: cancel,
	}
	go exp.loop()
	return exp
}

func (e *otlpExporter) count(outcome string, n int) {
	if n > 0 && e.spans != nil {
		e.spans.WithLabelValues(outcome).Add(float64(n))
	}
}

// warn logs at Warn at most once per otlpWarnInterval, reporting how many were suppressed,
// so a dead collector is visible at the default log level without flooding it.
func (e *otlpExporter) warn(msg string, args ...any) {
	e.warnMu.Lock()
	now := time.Now()
	if !e.lastWarn.IsZero() && now.Sub(e.lastWarn) < otlpWarnInterval {
		e.suppressed++
		e.warnMu.Unlock()
		return
	}
	suppressed := e.suppressed
	e.suppressed = 0
	e.lastWarn = now
	e.warnMu.Unlock()
	args = append(args, "endpoint", e.logEndpoint, "suppressed_warnings", suppressed)
	e.logger.Warn(msg, args...)
}

func (e *otlpExporter) EnqueueDecision(rec DecisionRecord) {
	if e == nil || rec.TraceNotSampled {
		return
	}
	spans := spansFromDecision(rec)
	item := otlpItem{spans: spans, bytes: estimateSpansBytes(spans)}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		e.count(otlpOutcomeDropped, len(spans))
		e.warn("otlp spans dropped: recorded after shutdown began", "spans", len(spans))
		return
	}
	if e.queuedBytes.Add(item.bytes) > otlpQueueMaxBytes {
		e.queuedBytes.Add(-item.bytes)
		e.count(otlpOutcomeDropped, len(spans))
		e.warn("otlp spans dropped: export queue byte cap reached", "spans", len(spans))
		return
	}
	select {
	case e.ch <- item:
	default:
		e.queuedBytes.Add(-item.bytes)
		e.count(otlpOutcomeDropped, len(spans))
		e.warn("otlp spans dropped: export queue full", "spans", len(spans))
	}
}

// Shutdown stops intake and flushes queued spans. When ctx expires first, the in-flight
// export and any retries are cancelled, the remaining spans are counted as failed, and
// ctx.Err() is returned.
func (e *otlpExporter) Shutdown(ctx context.Context) error {
	if e == nil {
		return nil
	}
	e.closeOnce.Do(func() {
		e.mu.Lock()
		e.closed = true
		close(e.stopCh)
		e.mu.Unlock()
	})
	select {
	case <-e.doneCh:
		return nil
	case <-ctx.Done():
		e.cancel()
		<-e.doneCh
		return ctx.Err()
	}
}

func (e *otlpExporter) loop() {
	defer close(e.doneCh)
	defer e.cancel()
	ticker := time.NewTicker(otlpFlushInterval)
	defer ticker.Stop()

	batch := make([]otlpSpan, 0, otlpMaxBatchSpans)
	var batchBytes int64
	flush := func() {
		if len(batch) == 0 {
			return
		}
		e.sendBatch(batch)
		batch = batch[:0]
		batchBytes = 0
	}
	add := func(it otlpItem) {
		e.queuedBytes.Add(-it.bytes)
		batch = append(batch, it.spans...)
		batchBytes += it.bytes
		if len(batch) >= otlpMaxBatchSpans || batchBytes >= otlpMaxBatchBytes {
			flush()
		}
	}

	for {
		select {
		case it := <-e.ch:
			add(it)
		case <-ticker.C:
			flush()
		case <-e.stopCh:
			// Drain all queued spans before final flush.
			for {
				select {
				case it := <-e.ch:
					add(it)
				default:
					flush()
					return
				}
			}
		}
	}
}

type otlpPostResult struct {
	status     int
	retryAfter time.Duration
	rejected   int
	message    string
	err        error
	permanent  bool // err will recur on retry (request could not be built)
}

func (e *otlpExporter) sendBatch(spans []otlpSpan) {
	n := len(spans)
	payload := otlpExportRequest{
		ResourceSpans: []otlpResourceSpans{{
			Resource: otlpResource{
				Attributes: []otlpKeyValue{
					attrString("service.name", e.serviceName),
				},
			},
			ScopeSpans: []otlpScopeSpans{{
				Scope: otlpScope{Name: "github.com/mwpastore/marv"},
				Spans: spans,
			}},
		}},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		e.count(otlpOutcomeFailed, n)
		e.warn("otlp trace export failed", "reason", "marshal", "error", err, "spans", n)
		return
	}
	for attempt := 1; ; attempt++ {
		if e.ctx.Err() != nil {
			e.count(otlpOutcomeFailed, n)
			e.warn("otlp trace export abandoned: shutdown deadline reached", "spans", n)
			return
		}
		res := e.post(body)
		if res.err == nil && res.status >= 200 && res.status < 300 {
			rejected := min(max(res.rejected, 0), n)
			e.count(otlpOutcomeExported, n-rejected)
			e.count(otlpOutcomeRejected, rejected)
			if rejected > 0 {
				e.warn("otlp collector rejected spans", "rejected_spans", rejected, "spans", n, "collector_message", res.message)
			}
			return
		}
		retryable := (res.err != nil && !res.permanent) || isRetryableOTLPStatus(res.status)
		if !retryable || attempt >= otlpMaxAttempts {
			e.count(otlpOutcomeFailed, n)
			args := []any{"attempts", attempt, "spans", n}
			if res.err != nil {
				args = append(args, "error", res.err)
			} else {
				args = append(args, "status", res.status)
			}
			e.warn("otlp trace export failed", args...)
			return
		}
		delay := res.retryAfter
		if delay <= 0 {
			delay = time.Duration(attempt) * otlpRetryBaseDelay
		}
		delay = min(delay, otlpMaxRetryDelay)
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-e.ctx.Done():
			timer.Stop()
		}
	}
}

func (e *otlpExporter) post(body []byte) otlpPostResult {
	ctx, cancel := context.WithTimeout(e.ctx, otlpHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(body))
	if err != nil {
		return otlpPostResult{err: errors.New("build request"), permanent: true}
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range e.headers {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		// *url.Error repeats the full endpoint URL; keep only the cause.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return otlpPostResult{err: err}
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	res := otlpPostResult{status: resp.StatusCode}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		res.rejected, res.message = parseOTLPPartialSuccess(respBody)
	} else {
		res.retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
	}
	return res
}

// isRetryableOTLPStatus follows the OTLP/HTTP spec's retryable status list.
func isRetryableOTLPStatus(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return time.Until(t)
	}
	return 0
}

// parseOTLPPartialSuccess reads ExportTraceServiceResponse.partialSuccess. rejectedSpans
// is an int64, which proto3 JSON encodes as a string; accept a bare number too.
func parseOTLPPartialSuccess(body []byte) (int, string) {
	var r struct {
		PartialSuccess struct {
			RejectedSpans json.RawMessage `json:"rejectedSpans"`
			ErrorMessage  string          `json:"errorMessage"`
		} `json:"partialSuccess"`
	}
	if len(body) == 0 || json.Unmarshal(body, &r) != nil {
		return 0, ""
	}
	n, _ := strconv.ParseInt(strings.Trim(string(r.PartialSuccess.RejectedSpans), `"`), 10, 64)
	return int(min(max(n, 0), 1<<30)), truncateUTF8Bytes(r.PartialSuccess.ErrorMessage, otlpMaxAttrBytes)
}

func estimateSpansBytes(spans []otlpSpan) int64 {
	n := 0
	for _, sp := range spans {
		n += 256 + len(sp.Name)
		n += estimateAttrsBytes(sp.Attributes)
		for _, ev := range sp.Events {
			n += 64 + len(ev.Name) + estimateAttrsBytes(ev.Attributes)
		}
	}
	return int64(n)
}

func estimateAttrsBytes(attrs []otlpKeyValue) int {
	n := 0
	for _, a := range attrs {
		n += 48 + len(a.Key)
		if a.Value.StringValue != nil {
			n += len(*a.Value.StringValue)
		}
	}
	return n
}

// ErrorType reduces a DecisionRecord.Error string to a fixed vocabulary for export.
// rec.Error is free-form and can embed upstream response bodies (which may echo the
// prompt) and internal upstream URLs, so it must never leave the process verbatim. The
// result is always one of the constants below, "upstream_http_<3 digits>", or "other".
func ErrorType(msg string) string {
	if msg == "" {
		return ""
	}
	if code, ok := httpStatusErrorType(msg, "upstream HTTP ", "upstream_http"); ok {
		return code
	}
	return prefixErrorType(msg, proxyErrorTypes, "other")
}

// ClassifierErrorType does the same for DecisionRecord.ClassifierError, which can embed a
// classifier response body or the classifier's raw output text.
func ClassifierErrorType(msg string) string {
	if msg == "" {
		return ""
	}
	if code, ok := httpStatusErrorType(msg, "classifier HTTP ", "classifier_http"); ok {
		return code
	}
	return prefixErrorType(msg, classifierErrorTypes, "classifier_other")
}

type errorTypePrefix struct{ prefix, code string }

// Matched by prefix: the router wraps its sentinels as "%w: detail", so the sentinel text
// leads, while the detail (which can include the requested model name) never decides.
var proxyErrorTypes = []errorTypePrefix{
	{"client disconnected", "client_disconnected"},
	{"upstream time-to-first-token timeout", "ttft_timeout"},
	{"upstream SSE stream idle timeout", "stream_idle_timeout"},
	{"upstream SSE", "stream_error"},
	{"upstream stream error", "upstream_stream_error"},
	{"upstream stream ended", "stream_error"},
	{"upstream returned a malformed response", "upstream_malformed_response"},
	{"upstream context window exceeded", "context_overflow"},
	{"upstream reported the response as failed", "response_failed"},
	{"failed to translate", "translation_error"},
	{"upstream response read error", "upstream_read_error"},
	{"upstream response exceeded", "upstream_response_too_large"},
	{"all upstream candidates failed", "upstream_failed"},
	{"circuit breaker blocked", "circuit_breaker_open"},
	{"cross-dialect translation", "dialect_mismatch"},
	{"pre-egress local-only invariant violation", "local_only_violation"},
	{"local-only privacy constraint", "local_only_violation"},
	{"invalid or missing virtual key", "unauthorized"},
	{"model not allowed", "model_not_allowed"},
	{"model not found", "model_not_found"},
	{"no healthy/eligible upstream target", "no_eligible_target"},
	{"runtime routing loop", "routing_loop"},
	{"model does not satisfy request capabilities", "capability_mismatch"},
	{"upstream provider dialect does not match", "dialect_mismatch"},
	{"unknown privacy/routing modifier", "unknown_modifier"},
	{"unknown virtual model type", "config_error"},
	{"context deadline exceeded", "timeout"},
	{"context canceled", "canceled"},
	{"Post ", "transport_error"}, // *url.Error from the upstream http.Client
}

var classifierErrorTypes = []errorTypePrefix{
	{"local-only privacy constraint", "local_only_violation"},
	{"classifier timeout", "classifier_timeout"},
	{"read classifier response timeout", "classifier_timeout"},
	{"classifier request canceled", "classifier_canceled"},
	{"read classifier response canceled", "classifier_canceled"},
	{"classifier request failed", "classifier_transport_error"},
	{"read classifier response", "classifier_transport_error"},
	{"classifier returned unrecognized class", "classifier_unrecognized_class"},
	{"decode ", "classifier_bad_response"},
	{"empty ", "classifier_bad_response"},
	{"classifier blocked", "classifier_circuit_open"},
	{"classifier target", "classifier_misconfigured"},
	{"marshal classifier request", "classifier_internal"},
	{"context deadline exceeded", "classifier_timeout"},
	{"context canceled", "classifier_canceled"},
}

func httpStatusErrorType(msg, prefix, code string) (string, bool) {
	rest, ok := strings.CutPrefix(msg, prefix)
	if !ok {
		return "", false
	}
	if len(rest) >= 3 && isDigits(rest[:3]) && (len(rest) == 3 || rest[3] == ':') {
		return code + "_" + rest[:3], true
	}
	return code, true
}

func prefixErrorType(msg string, table []errorTypePrefix, fallback string) string {
	for _, p := range table {
		if strings.HasPrefix(msg, p.prefix) {
			return p.code
		}
	}
	return fallback
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// spansFromDecision converts a DecisionRecord into OTLP spans carrying routing metadata
// only. It never reads the debug bodies, and Error/ClassifierError leave only as an
// error.type code (see ErrorType). Span status follows the OTel HTTP server conventions:
// ERROR for 5xx, otherwise UNSET (a 4xx or a client disconnect is not a server error).
func spansFromDecision(rec DecisionRecord) []otlpSpan {
	traceID := rec.TraceID
	if traceID == "" {
		traceID = NewTraceID()
	}
	rootSpanID := rec.SpanID
	if len(rootSpanID) != 16 || !isLowerHex(rootSpanID) || isAllZeroHex(rootSpanID) {
		rootSpanID = NewSpanID()
	}

	startNS := rec.Timestamp.UnixNano()
	if startNS <= 0 {
		startNS = time.Now().UTC().UnixNano()
	}
	durNS := rec.DurationMs * int64(time.Millisecond)
	if durNS < 0 {
		durNS = 0
	}
	endNS := startNS + durNS

	attrs := []otlpKeyValue{
		attrString("marv.request_id", rec.RequestID),
		attrString("marv.virtual_key", rec.VirtualKeyID),
		attrString("marv.requested_model", rec.RequestedModel),
		attrBool("marv.local_only", rec.LocalOnly),
		attrInt("marv.attempts", int64(rec.Attempts)),
		attrInt("http.response.status_code", int64(rec.StatusCode)),
	}
	if rec.RouteModel != "" {
		attrs = append(attrs, attrString("marv.route_model", rec.RouteModel))
	}
	if rec.UpstreamProvider != "" {
		attrs = append(attrs, attrString("marv.upstream_provider", rec.UpstreamProvider))
	}
	if rec.UpstreamModel != "" {
		attrs = append(attrs, attrString("marv.upstream_model", rec.UpstreamModel))
	}
	if rec.UpstreamHost != "" {
		attrs = append(attrs, attrString("marv.upstream_host", rec.UpstreamHost))
	}
	if rec.ClientDialect != "" {
		attrs = append(attrs, attrString("marv.client_dialect", rec.ClientDialect))
	}
	if rec.MatchedRule != "" {
		attrs = append(attrs, attrString("marv.matched_rule", rec.MatchedRule))
	}
	if len(rec.VirtualPath) > 0 {
		attrs = append(attrs, attrString("marv.virtual_path", strings.Join(rec.VirtualPath, " -> ")))
	}
	if rec.UsedCatchAll {
		attrs = append(attrs, attrBool("marv.used_catch_all", true))
	}
	if rec.TTFTMs > 0 {
		attrs = append(attrs, attrInt("marv.ttft_ms", rec.TTFTMs))
	}

	errType := ErrorType(rec.Error)
	if errType == "" && rec.StatusCode >= 500 {
		errType = strconv.Itoa(rec.StatusCode)
	}
	if errType != "" {
		attrs = append(attrs, attrString("error.type", errType))
	}

	var events []otlpEvent
	for i, p := range rec.PrunedClasses {
		if i >= otlpMaxEvents {
			attrs = append(attrs, attrInt("marv.pruned_classes_total", int64(len(rec.PrunedClasses))))
			break
		}
		events = append(events, otlpEvent{
			TimeUnixNano: strconv.FormatInt(startNS, 10),
			Name:         "pruned_class",
			Attributes: []otlpKeyValue{
				attrString("marv.virtual_model", p.VirtualModel),
				attrString("marv.class", p.Class),
				attrString("marv.prune_reason", p.Reason),
			},
		})
	}

	status := otlpStatus{} // UNSET
	if rec.StatusCode >= 500 {
		status = otlpStatus{Code: 2, Message: errType} // ERROR
	}

	root := otlpSpan{
		TraceID:           traceID,
		SpanID:            rootSpanID,
		ParentSpanID:      rec.ParentSpanID,
		Name:              "marv.inference",
		Kind:              2, // SPAN_KIND_SERVER
		StartTimeUnixNano: strconv.FormatInt(startNS, 10),
		EndTimeUnixNano:   strconv.FormatInt(endNS, 10),
		Attributes:        attrs,
		Events:            events,
		Status:            status,
	}

	// One classifier span per classifier call (nested virtual models each classify, and a
	// hop may try several classifier models), each timed from when that call started.
	spans := []otlpSpan{root}
	nClf := 0
	addClf := func(vm, model, choice, errText string, start time.Time, lat time.Duration, attempt int) {
		nClf++
		if nClf > otlpMaxClassifierSpans || model == "" || start.IsZero() {
			return
		}
		clfStartNS := start.UnixNano()
		clfAttrs := []otlpKeyValue{
			attrString("marv.virtual_model", vm),
			attrString("marv.classifier_model", model),
		}
		if attempt > 0 {
			clfAttrs = append(clfAttrs, attrInt("marv.classifier_attempt", int64(attempt)))
		}
		if choice != "" {
			clfAttrs = append(clfAttrs, attrString("marv.classifier_choice", choice))
		}
		clfStatus := otlpStatus{}
		if et := ClassifierErrorType(errText); et != "" {
			clfAttrs = append(clfAttrs, attrString("error.type", et))
			clfStatus = otlpStatus{Code: 2, Message: et}
		}
		spans = append(spans, otlpSpan{
			TraceID:           traceID,
			SpanID:            NewSpanID(),
			ParentSpanID:      rootSpanID,
			Name:              "marv.classifier",
			Kind:              3, // SPAN_KIND_CLIENT
			StartTimeUnixNano: strconv.FormatInt(clfStartNS, 10),
			EndTimeUnixNano:   strconv.FormatInt(clfStartNS+max(int64(lat), 0), 10),
			Attributes:        clfAttrs,
			Status:            clfStatus,
		})
	}
	for _, h := range rec.ClassifierHops {
		if len(h.Attempts) == 0 {
			// No per-call detail: one span for the hop, naming the last classifier tried.
			addClf(h.VirtualModel, h.Model, h.Choice, h.Error, h.Start, h.Latency, 0)
			continue
		}
		for i, a := range h.Attempts {
			choice := ""
			if a.Error == "" {
				choice = h.Choice
			}
			addClf(h.VirtualModel, a.Model, choice, a.Error, a.Start, a.Latency, i+1)
		}
	}

	// One client span per upstream attempt (each key try of each candidate).
	recEnd := time.Unix(0, endNS)
	for i, a := range rec.UpstreamAttempts {
		if i >= otlpMaxAttemptSpans {
			break
		}
		sp := attemptSpan(traceID, rootSpanID, i+1, closeOpenAttempt(a, rec, recEnd))
		// The root's end is rounded down to the millisecond: stretch it to cover its children.
		if childEnd, _ := strconv.ParseInt(sp.EndTimeUnixNano, 10, 64); childEnd > endNS {
			endNS = childEnd
			spans[0].EndTimeUnixNano = sp.EndTimeUnixNano
		}
		spans = append(spans, sp)
	}
	if nClf > otlpMaxClassifierSpans || len(rec.UpstreamAttempts) > otlpMaxAttemptSpans {
		spans[0].Attributes = append(spans[0].Attributes,
			attrInt("marv.classifier_spans_total", int64(nClf)),
			attrInt("marv.attempt_spans_total", int64(len(rec.UpstreamAttempts))))
	}
	return spans
}

// attemptSpan renders one upstream attempt as a SPAN_KIND_CLIENT span. Status follows the
// OTel HTTP client conventions: ERROR when the attempt failed (any error.type, including a
// 4xx), UNSET otherwise; a client disconnect is not the upstream's failure, so stays UNSET.
func attemptSpan(traceID, parentSpanID string, n int, a UpstreamAttempt) otlpSpan {
	spanID := a.SpanID
	if len(spanID) != 16 || !isLowerHex(spanID) || isAllZeroHex(spanID) {
		spanID = NewSpanID()
	}
	startNS := a.Start.UnixNano()
	endNS := max(a.End.UnixNano(), startNS)
	attrs := []otlpKeyValue{
		attrInt("marv.attempt", int64(n)),
		attrString("marv.upstream_provider", a.Provider),
		attrString("marv.upstream_model", a.Model),
		attrString("marv.upstream_host", a.Host),
	}
	if a.KeyIndex >= 0 {
		attrs = append(attrs, attrInt("marv.key_index", int64(a.KeyIndex)))
	}
	if a.FallbackReason != "" {
		attrs = append(attrs, attrString("marv.fallback_reason", a.FallbackReason))
	}
	if a.StatusCode > 0 {
		attrs = append(attrs, attrInt("http.response.status_code", int64(a.StatusCode)))
	}
	if a.TTFTMs > 0 {
		attrs = append(attrs, attrInt("marv.ttft_ms", a.TTFTMs))
	}
	status := otlpStatus{}
	if a.ErrorType != "" {
		attrs = append(attrs, attrString("error.type", a.ErrorType))
		if a.ErrorType != "client_disconnected" {
			status = otlpStatus{Code: 2, Message: a.ErrorType}
		}
	}
	return otlpSpan{
		TraceID:           traceID,
		SpanID:            spanID,
		ParentSpanID:      parentSpanID,
		Name:              "marv.upstream",
		Kind:              3, // SPAN_KIND_CLIENT
		StartTimeUnixNano: strconv.FormatInt(startNS, 10),
		EndTimeUnixNano:   strconv.FormatInt(endNS, 10),
		Attributes:        attrs,
		Status:            status,
	}
}
