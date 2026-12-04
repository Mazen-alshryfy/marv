package telemetry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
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
)

const (
	otlpQueueCapacity = 2048
	otlpMaxBatchSize  = 64
	otlpFlushInterval = 2 * time.Second
	otlpHTTPTimeout   = 5 * time.Second
)

// ParseTraceparent parses a W3C Trace Context `traceparent` header
// (`00-<32-hex-trace-id>-<16-hex-parent-id>-<2-hex-flags>`), rejecting all-zero IDs.
func ParseTraceparent(raw string) (traceID, parentSpanID string, ok bool) {
	parts := strings.Split(strings.TrimSpace(raw), "-")
	if len(parts) < 4 {
		return "", "", false
	}
	ver, tid, pid, flags := parts[0], strings.ToLower(parts[1]), strings.ToLower(parts[2]), parts[3]
	if len(ver) != 2 || ver == "ff" || !isLowerHex(ver) {
		return "", "", false
	}
	if len(tid) != 32 || !isLowerHex(tid) || isAllZeroHex(tid) {
		return "", "", false
	}
	if len(pid) != 16 || !isLowerHex(pid) || isAllZeroHex(pid) {
		return "", "", false
	}
	if len(flags) != 2 || !isLowerHex(strings.ToLower(flags)) {
		return "", "", false
	}
	return tid, pid, true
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

// resolveOTLPTracesURL normalizes an OTLP/HTTP endpoint URL, appending /v1/traces when
// the operator supplied a bare origin (e.g. http://alloy:4318).
func resolveOTLPTracesURL(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/v1/traces"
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

func attrString(k, v string) otlpKeyValue {
	return otlpKeyValue{Key: k, Value: otlpAnyValue{StringValue: &v}}
}

func attrInt(k string, v int64) otlpKeyValue {
	s := strconv.FormatInt(v, 10)
	return otlpKeyValue{Key: k, Value: otlpAnyValue{IntValue: &s}}
}

func attrBool(k string, v bool) otlpKeyValue {
	return otlpKeyValue{Key: k, Value: otlpAnyValue{BoolValue: &v}}
}

// otlpExporter batches spans in memory and posts them asynchronously to an OTLP/HTTP
// collector (such as Grafana Alloy -> Tempo). It is strictly non-blocking on Enqueue and
// never exports prompt or response bodies.
type otlpExporter struct {
	endpoint    string
	serviceName string
	headers     map[string]string
	client      *http.Client
	logger      *slog.Logger

	ch        chan otlpSpan
	stopCh    chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
	mu        sync.RWMutex
	closed    bool
	dropped   atomic.Int64
}

func newOTLPExporter(cfg config.OTLPConfig, logger *slog.Logger) *otlpExporter {
	if !cfg.Enabled {
		return nil
	}
	endpoint, ok := resolveOTLPTracesURL(cfg.Endpoint)
	if !ok {
		return nil
	}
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
	exp := &otlpExporter{
		endpoint:    endpoint,
		serviceName: svc,
		headers:     hdrs,
		client: &http.Client{
			Timeout: otlpHTTPTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		logger: logger,
		ch:     make(chan otlpSpan, otlpQueueCapacity),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	go exp.loop()
	return exp
}

func (e *otlpExporter) EnqueueDecision(rec DecisionRecord) {
	if e == nil {
		return
	}
	spans := spansFromDecision(rec)
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return
	}
	for _, sp := range spans {
		select {
		case e.ch <- sp:
		default:
			e.dropped.Add(1)
		}
	}
}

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
		return ctx.Err()
	}
}

func (e *otlpExporter) loop() {
	defer close(e.doneCh)
	ticker := time.NewTicker(otlpFlushInterval)
	defer ticker.Stop()

	batch := make([]otlpSpan, 0, otlpMaxBatchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		e.sendBatch(batch)
		batch = batch[:0]
	}

	for {
		select {
		case sp := <-e.ch:
			batch = append(batch, sp)
			if len(batch) >= otlpMaxBatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-e.stopCh:
			// Drain all queued spans before final flush.
			for {
				select {
				case sp := <-e.ch:
					batch = append(batch, sp)
					if len(batch) >= otlpMaxBatchSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

func (e *otlpExporter) sendBatch(spans []otlpSpan) {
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
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), otlpHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range e.headers {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.logger.Debug("otlp trace export failed", "endpoint", e.endpoint, "error", err)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		e.logger.Debug("otlp trace export returned non-2xx", "endpoint", e.endpoint, "status", resp.StatusCode)
	}
}

// spansFromDecision converts a DecisionRecord into OTLP spans carrying only routing
// metadata (never prompt or response bodies, preserving :local-only privacy).
func spansFromDecision(rec DecisionRecord) []otlpSpan {
	traceID := rec.TraceID
	if traceID == "" {
		traceID = NewTraceID()
	}
	rootSpanID := NewSpanID()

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

	var events []otlpEvent
	for _, p := range rec.PrunedClasses {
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

	status := otlpStatus{Code: 1} // OK
	if rec.StatusCode >= 500 || rec.Error != "" {
		status = otlpStatus{Code: 2, Message: rec.Error} // ERROR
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

	spans := []otlpSpan{root}
	if rec.ClassifierModel != "" {
		clfDurNS := rec.ClassifierMs * int64(time.Millisecond)
		if clfDurNS < 0 {
			clfDurNS = 0
		}
		clfEndNS := startNS + clfDurNS
		if clfEndNS > endNS {
			clfEndNS = endNS
		}
		clfAttrs := []otlpKeyValue{
			attrString("marv.classifier_model", rec.ClassifierModel),
		}
		if rec.ClassifierChoice != "" {
			clfAttrs = append(clfAttrs, attrString("marv.classifier_choice", rec.ClassifierChoice))
		}
		clfStatus := otlpStatus{Code: 1}
		if rec.ClassifierError != "" {
			clfAttrs = append(clfAttrs, attrString("marv.classifier_error", rec.ClassifierError))
			clfStatus = otlpStatus{Code: 2, Message: rec.ClassifierError}
		}
		spans = append(spans, otlpSpan{
			TraceID:           traceID,
			SpanID:            NewSpanID(),
			ParentSpanID:      rootSpanID,
			Name:              "marv.classifier",
			Kind:              3, // SPAN_KIND_CLIENT
			StartTimeUnixNano: strconv.FormatInt(startNS, 10),
			EndTimeUnixNano:   strconv.FormatInt(clfEndNS, 10),
			Attributes:        clfAttrs,
			Status:            clfStatus,
		})
	}
	return spans
}
