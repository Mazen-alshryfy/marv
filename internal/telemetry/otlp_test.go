package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/config"
)

func TestParseTraceparent(t *testing.T) {
	tid, pid, sampled, ok := ParseTraceparent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if !ok || !sampled || tid != "4bf92f3577b34da6a3ce929d0e0e4736" || pid != "00f067aa0ba902b7" {
		t.Fatalf("unexpected parse result: ok=%v sampled=%v tid=%q pid=%q", ok, sampled, tid, pid)
	}
	if _, _, sampled, ok := ParseTraceparent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00"); !ok || sampled {
		t.Fatalf("flags 00 must parse as not sampled: ok=%v sampled=%v", ok, sampled)
	}
	// A higher version may carry extra fields; they are ignored.
	if _, _, _, ok := ParseTraceparent("01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-extra"); !ok {
		t.Fatalf("expected version 01 with trailing fields to parse")
	}
	for _, bad := range []string{
		"",
		"invalid",
		"ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"00-00000000000000000000000000000000-00f067aa0ba902b7-01",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01",
		"00-short-00f067aa0ba902b7-01",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-extra", // version 00 has exactly 4 fields
		"00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01",       // uppercase hex
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00F067AA0BA902B7-01",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-0A",
	} {
		if _, _, _, ok := ParseTraceparent(bad); ok {
			t.Fatalf("expected invalid traceparent %q to be rejected", bad)
		}
	}
}

func TestResolveOTLPTracesURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://alloy.monitoring:4318":           "http://alloy.monitoring:4318/v1/traces",
		"http://alloy.monitoring:4318/":          "http://alloy.monitoring:4318/v1/traces",
		"https://otlp-gateway.example/otlp":      "https://otlp-gateway.example/otlp/v1/traces",
		"https://otlp-gateway.example/otlp/":     "https://otlp-gateway.example/otlp/v1/traces",
		"https://tempo.example/custom/v1/traces": "https://tempo.example/custom/v1/traces",
	} {
		if got, ok := resolveOTLPTracesURL(in); !ok || got != want {
			t.Fatalf("resolveOTLPTracesURL(%q) = %q ok=%v, want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"ftp://bad", "https://user:pass@tempo.example"} {
		if _, ok := resolveOTLPTracesURL(bad); ok {
			t.Fatalf("expected %q rejected", bad)
		}
	}
}

func TestOTLPExportSpansHeadersAndPrivacy(t *testing.T) {
	var mu sync.Mutex
	var gotPath, gotContentType, gotAuth string
	var payloads [][]byte

	collectorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath = r.URL.Path
		gotContentType = r.Header.Get("Content-Type")
		gotAuth = r.Header.Get("Authorization")
		payloads = append(payloads, b)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer collectorSrv.Close()

	cfg := config.TelemetryConfig{
		RingBufferMaxBytes: 1024 * 1024,
		OTLP: config.OTLPConfig{
			Enabled:     true,
			Endpoint:    collectorSrv.URL,
			ServiceName: "marv-test",
			Headers: map[string]string{
				"Authorization": "Bearer otlp-token",
			},
		},
	}
	tel := New(cfg, nil)

	tc := tel.StartTrace("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	tid, pid := tc.TraceID, tc.ParentSpanID
	if tid != "4bf92f3577b34da6a3ce929d0e0e4736" || pid != "00f067aa0ba902b7" || !tc.Sampled || len(tc.SpanID) != 16 {
		t.Fatalf("StartTrace mismatch: %+v", tc)
	}
	clfStart := time.Now().UTC().Add(-100 * time.Millisecond)

	tel.RecordDecision(DecisionRecord{
		Timestamp:        time.Now().UTC(),
		RequestID:        "marv_req_1",
		TraceID:          tid,
		SpanID:           tc.SpanID,
		ParentSpanID:     pid,
		VirtualKeyID:     "mike",
		RequestedModel:   "virtual/coder:local-only",
		RouteModel:       "virtual/coder",
		UpstreamProvider: "vllm[yoshi]",
		UpstreamModel:    "qwen3.8-27b",
		ClientDialect:    "anthropic",
		UpstreamHost:     "yoshi:8000",
		LocalOnly:        true,
		VirtualPath:      []string{"virtual/coder", "virtual/medium"},
		PrunedClasses:    []PrunedClass{{VirtualModel: "virtual/coder", Class: "vision", Reason: "capability:no_vision"}},
		ClassifierModel:  "llamacpp[iapetus]/ternary-bonsai-2.5-27b",
		ClassifierChoice: "medium",
		ClassifierMs:     18,
		ClassifierHops: []ClassifierHop{{
			VirtualModel: "virtual/coder",
			Model:        "llamacpp[iapetus]/ternary-bonsai-2.5-27b",
			Choice:       "medium",
			Start:        clfStart,
			Latency:      18 * time.Millisecond,
		}},
		Attempts:          1,
		StatusCode:        200,
		TTFTMs:            42,
		DurationMs:        150,
		RequestBodyDebug:  "SUPER_SECRET_LOCAL_PROMPT_BODY",
		ResponseBodyDebug: "SUPER_SECRET_LOCAL_RESPONSE_BODY",
	})

	shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := tel.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	// Idempotent second Shutdown.
	if err := tel.Shutdown(shutCtx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotPath != "/v1/traces" || gotContentType != "application/json" || gotAuth != "Bearer otlp-token" {
		t.Fatalf("unexpected OTLP HTTP request: path=%q ct=%q auth=%q", gotPath, gotContentType, gotAuth)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 exported OTLP batch, got %d", len(payloads))
	}
	raw := string(payloads[0])
	if strings.Contains(raw, "SUPER_SECRET_LOCAL_PROMPT_BODY") || strings.Contains(raw, "SUPER_SECRET_LOCAL_RESPONSE_BODY") {
		t.Fatalf("OTLP trace leaked request/response body: %s", raw)
	}

	var req otlpExportRequest
	if err := json.Unmarshal(payloads[0], &req); err != nil {
		t.Fatalf("unmarshal OTLP payload: %v", err)
	}
	if len(req.ResourceSpans) != 1 || len(req.ResourceSpans[0].ScopeSpans) != 1 {
		t.Fatalf("unexpected OTLP envelope: %+v", req)
	}
	spans := req.ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) != 2 {
		t.Fatalf("expected 2 spans (marv.inference + marv.classifier), got %d", len(spans))
	}
	root, clf := spans[0], spans[1]
	if root.Name != "marv.inference" || root.TraceID != tid || root.ParentSpanID != pid || root.SpanID != tc.SpanID {
		t.Fatalf("unexpected root span: %+v", root)
	}
	if root.Status.Code != 0 {
		t.Fatalf("a 200 should leave the root span status UNSET, got %+v", root.Status)
	}
	if len(root.Events) != 1 || root.Events[0].Name != "pruned_class" {
		t.Fatalf("expected pruned_class event on root span, got %+v", root.Events)
	}
	if clf.Name != "marv.classifier" || clf.TraceID != tid || clf.ParentSpanID != root.SpanID {
		t.Fatalf("unexpected classifier child span: %+v", clf)
	}
	if want := strconv.FormatInt(clfStart.UnixNano(), 10); clf.StartTimeUnixNano != want {
		t.Fatalf("classifier span must start when the classifier ran: got %s want %s", clf.StartTimeUnixNano, want)
	}
	if want := strconv.FormatInt(clfStart.Add(18*time.Millisecond).UnixNano(), 10); clf.EndTimeUnixNano != want {
		t.Fatalf("classifier span end: got %s want %s", clf.EndTimeUnixNano, want)
	}
}

func TestOTLPConfigValidationAndWarnings(t *testing.T) {
	badYAML := `
version: 2
server:
  allow_anonymous: true
telemetry:
  otlp:
    enabled: true
providers:
  p1:
    endpoint:
      base_url: http://127.0.0.1:8000
`
	if _, err := config.Load([]byte(badYAML), config.LoadOptions{}); err == nil {
		t.Fatalf("expected error when telemetry.otlp.enabled=true without endpoint")
	}

	goodYAML := `
version: 2
server:
  allow_anonymous: true
telemetry:
  otlp:
    enabled: true
    endpoint: http://alloy.monitoring:4318
    headers:
      X-Scope-OrgID: lab
providers:
  p1:
    endpoint:
      base_url: http://127.0.0.1:8000
`
	cfg, err := config.Load([]byte(goodYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("expected valid OTLP config, got %v", err)
	}
	if cfg.Telemetry.OTLP.ServiceName != "marv" {
		t.Fatalf("expected default service_name 'marv', got %q", cfg.Telemetry.OTLP.ServiceName)
	}
	for _, w := range cfg.UnimplementedWarnings() {
		if strings.Contains(strings.ToLower(w), "otlp") {
			t.Fatalf("unexpected unimplemented warning for OTLP: %q", w)
		}
	}
	cloned := cfg.Clone()
	cloned.Telemetry.OTLP.Headers["X-Scope-OrgID"] = "other"
	if cfg.Telemetry.OTLP.Headers["X-Scope-OrgID"] != "lab" {
		t.Fatalf("mutating cloned OTLP headers affected original")
	}
}

// otlpTestCollector records every POST body and answers with respond (200 when nil).
type otlpTestCollector struct {
	*httptest.Server
	mu       sync.Mutex
	bodies   [][]byte
	paths    []string
	respond  func(n int, w http.ResponseWriter)
	requests atomic.Int32
}

func newOTLPTestCollector(t *testing.T, respond func(n int, w http.ResponseWriter)) *otlpTestCollector {
	t.Helper()
	c := &otlpTestCollector{respond: respond}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		n := int(c.requests.Add(1))
		c.mu.Lock()
		c.bodies = append(c.bodies, b)
		c.paths = append(c.paths, r.URL.Path)
		c.mu.Unlock()
		if c.respond != nil {
			c.respond(n, w)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(c.Close)
	return c
}

func (c *otlpTestCollector) all() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	for _, body := range c.bodies {
		b.Write(body)
		b.WriteByte('\n')
	}
	return b.String()
}

func (c *otlpTestCollector) spans(t *testing.T) []otlpSpan {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []otlpSpan
	for _, body := range c.bodies {
		var req otlpExportRequest
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("unmarshal OTLP payload: %v", err)
		}
		for _, rs := range req.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				out = append(out, ss.Spans...)
			}
		}
	}
	return out
}

func newOTLPTestCollectorTelemetry(endpoint string, logger *slog.Logger) *Collector {
	return New(config.TelemetryConfig{
		RingBufferMaxBytes: 1 << 20,
		OTLP:               config.OTLPConfig{Enabled: true, Endpoint: endpoint},
	}, logger)
}

func shutdownTel(t *testing.T, tel *Collector) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tel.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func spanAttr(sp otlpSpan, key string) (string, bool) {
	for _, a := range sp.Attributes {
		if a.Key != key {
			continue
		}
		switch {
		case a.Value.StringValue != nil:
			return *a.Value.StringValue, true
		case a.Value.IntValue != nil:
			return *a.Value.IntValue, true
		case a.Value.BoolValue != nil:
			return strconv.FormatBool(*a.Value.BoolValue), true
		}
	}
	return "", false
}

// otlpExportedIdentityFields are the DecisionRecord string fields that are exported on
// purpose: routing identifiers that are config-bounded, generated by marv, or (the
// requested model) the client's own routing input. Adding a string field to
// DecisionRecord fails TestOTLPNoFreeTextReachesCollector until it is reviewed and
// either listed here or kept out of the exporter.
var otlpExportedIdentityFields = map[string]bool{
	"RequestID": true, "TraceID": true, "SpanID": true, "ParentSpanID": true,
	"VirtualKeyID": true, "RequestedModel": true, "RouteModel": true,
	"UpstreamProvider": true, "UpstreamModel": true, "ClientDialect": true,
	"UpstreamHost": true, "MatchedRule": true, "ClassifierModel": true,
	"ClassifierChoice": true,
}

// No prompt or response text may reach the collector through any field: every string
// field that is not a routing identifier is filled with a canary, including the
// free-form Error/ClassifierError texts that quote upstream bodies and classifier output.
func TestOTLPNoFreeTextReachesCollector(t *testing.T) {
	const canary = "CANARY_PROMPT_7f3a"
	col := newOTLPTestCollector(t, nil)
	tel := newOTLPTestCollectorTelemetry(col.URL, nil)

	freeText := []string{
		"upstream HTTP 402: bad input: {\"messages\":[{\"role\":\"user\",\"content\":\"" + canary + "\"}]}",
		"Post \"http://10.0.0.5:8000/v1/chat/completions?q=" + canary + "\": dial tcp: connection refused",
		"upstream response read error: " + canary,
		canary + " unknown error text",
	}
	clfText := []string{
		"classifier HTTP 400: echo " + canary,
		"classifier returned unrecognized class \"" + canary + "\"",
		"decode openai classifier response: " + canary,
		canary,
	}
	for i, status := range []int{502, 404, 499, 200} {
		rec := DecisionRecord{Timestamp: time.Now().UTC(), StatusCode: status, LocalOnly: true}
		rv := reflect.ValueOf(&rec).Elem()
		for f := 0; f < rv.NumField(); f++ {
			field := rv.Type().Field(f)
			if !field.IsExported() || field.Type.Kind() != reflect.String || otlpExportedIdentityFields[field.Name] {
				continue
			}
			rv.Field(f).SetString(canary + " " + field.Name)
		}
		rec.TraceID, rec.SpanID, rec.ParentSpanID = "", "", ""
		rec.RequestID, rec.RequestedModel = "marv_req_x", "virtual/coder:local-only"
		rec.ClassifierModel = "local/clf"
		rec.Error = freeText[i]
		rec.ClassifierError = clfText[i]
		rec.PrunedClasses = []PrunedClass{{VirtualModel: "virtual/coder", Class: "vision", Reason: "capability:no_vision"}}
		rec.ClassifierHops = []ClassifierHop{{
			VirtualModel: "virtual/coder", Model: "local/clf", Choice: "error",
			Error: clfText[i], Start: time.Now().UTC(), Latency: time.Millisecond,
		}}
		tel.RecordDecision(rec)
	}
	shutdownTel(t, tel)

	raw := col.all()
	if raw == "" {
		t.Fatalf("collector received nothing")
	}
	if strings.Contains(raw, canary) {
		t.Fatalf("PRIVACY: free-form text reached the OTLP collector: %s", raw)
	}
	var gotTypes []string
	for _, sp := range col.spans(t) {
		if et, ok := spanAttr(sp, "error.type"); ok {
			gotTypes = append(gotTypes, sp.Name+"="+et)
		}
	}
	want := []string{
		"marv.inference=upstream_http_402", "marv.classifier=classifier_http_400",
		"marv.inference=transport_error", "marv.classifier=classifier_unrecognized_class",
		"marv.inference=upstream_read_error", "marv.classifier=classifier_bad_response",
		"marv.inference=other", "marv.classifier=classifier_other",
	}
	if strings.Join(gotTypes, ",") != strings.Join(want, ",") {
		t.Fatalf("error.type values:\n got %v\nwant %v", gotTypes, want)
	}
}

func TestOTLPErrorTypeVocabulary(t *testing.T) {
	for in, want := range map[string]string{
		"":                                     "",
		"client disconnected mid-stream":       "client_disconnected",
		"upstream HTTP 401: {\"error\":\"x\"}": "upstream_http_401",
		"upstream HTTP 429":                    "upstream_http_429",
		"upstream HTTP 4xx: x":                 "upstream_http",
		"upstream time-to-first-token timeout exceeded":                                  "ttft_timeout",
		"model not allowed for virtual key: \"local-only privacy constraint prohibits\"": "model_not_allowed",
		"local-only privacy constraint prohibits routing to non-local provider: x":       "local_only_violation",
		"unknown privacy/routing modifier: unrecognized modifier suffix":                 "unknown_modifier",
	} {
		if got := ErrorType(in); got != want {
			t.Fatalf("ErrorType(%q) = %q, want %q", in, got, want)
		}
	}
	if got := ClassifierErrorType("classifier timeout: context deadline exceeded"); got != "classifier_timeout" {
		t.Fatalf("ClassifierErrorType timeout = %q", got)
	}
}

// OTel HTTP server conventions: ERROR for 5xx only; a 4xx (relayed or marv's own) and a
// client disconnect leave the status UNSET, with error.type saying what happened.
func TestOTLPSpanStatusFollowsHTTPServerConventions(t *testing.T) {
	for _, tc := range []struct {
		status   int
		err      string
		wantCode int
		wantType string
	}{
		{200, "", 0, ""},
		{404, "", 0, ""},
		{404, "model not found: \"x\"", 0, "model_not_found"},
		{499, "client disconnected", 0, "client_disconnected"},
		{502, "all upstream candidates failed", 2, "upstream_failed"},
		{503, "", 2, "503"},
	} {
		spans := spansFromDecision(DecisionRecord{Timestamp: time.Now(), StatusCode: tc.status, Error: tc.err})
		root := spans[0]
		et, _ := spanAttr(root, "error.type")
		if root.Status.Code != tc.wantCode || et != tc.wantType {
			t.Fatalf("status %d err %q: got code=%d error.type=%q, want code=%d error.type=%q",
				tc.status, tc.err, root.Status.Code, et, tc.wantCode, tc.wantType)
		}
	}
}

func TestOTLPUnsampledParentIsNotExported(t *testing.T) {
	col := newOTLPTestCollector(t, nil)
	tel := newOTLPTestCollectorTelemetry(col.URL, nil)
	tc := tel.StartTrace("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00")
	if tc.Sampled || tc.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" || tc.SpanID != "" {
		t.Fatalf("unexpected trace context for unsampled parent: %+v", tc)
	}
	tel.RecordDecision(DecisionRecord{Timestamp: time.Now(), TraceID: tc.TraceID, ParentSpanID: tc.ParentSpanID, TraceNotSampled: !tc.Sampled, StatusCode: 200})
	shutdownTel(t, tel)
	if n := col.requests.Load(); n != 0 {
		t.Fatalf("unsampled request was exported (%d POSTs)", n)
	}
}

func TestOTLPEndpointWithPathPrefix(t *testing.T) {
	col := newOTLPTestCollector(t, nil)
	tel := newOTLPTestCollectorTelemetry(col.URL+"/otlp", nil)
	tel.RecordDecision(DecisionRecord{Timestamp: time.Now(), StatusCode: 200})
	shutdownTel(t, tel)
	col.mu.Lock()
	defer col.mu.Unlock()
	if len(col.paths) != 1 || col.paths[0] != "/otlp/v1/traces" {
		t.Fatalf("expected POST to /otlp/v1/traces, got %v", col.paths)
	}
}

func TestOTLPRetriesRetryableStatusThenCountsExported(t *testing.T) {
	col := newOTLPTestCollector(t, func(n int, w http.ResponseWriter) {
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	tel := newOTLPTestCollectorTelemetry(col.URL, nil)
	tel.RecordDecision(DecisionRecord{Timestamp: time.Now(), StatusCode: 200})
	shutdownTel(t, tel)
	if n := col.requests.Load(); n != 2 {
		t.Fatalf("expected a retry after 503 (2 POSTs), got %d", n)
	}
	if got := otlpSpanCount(t, tel, otlpOutcomeExported); got != 1 {
		t.Fatalf("exported spans = %v, want 1", got)
	}
}

// A collector that rejects every export must be visible at the default (info) log level
// and in marv_otlp_spans_total, not only at debug.
func TestOTLPExportFailureIsWarnedAndCounted(t *testing.T) {
	col := newOTLPTestCollector(t, func(_ int, w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) })
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewJSONHandler(&lockedWriter{w: &logBuf, mu: &logMu}, &slog.HandlerOptions{Level: slog.LevelInfo}))
	tel := newOTLPTestCollectorTelemetry(col.URL+"/?token=SECRET_QUERY_TOKEN", logger)
	tel.RecordDecision(DecisionRecord{Timestamp: time.Now(), StatusCode: 200, ClassifierHops: []ClassifierHop{{Model: "m", Start: time.Now()}}})
	shutdownTel(t, tel)
	if n := col.requests.Load(); n != 1 {
		t.Fatalf("404 is not retryable: expected 1 POST, got %d", n)
	}
	if got := otlpSpanCount(t, tel, otlpOutcomeFailed); got != 2 {
		t.Fatalf("failed spans = %v, want 2", got)
	}
	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logs, `"level":"WARN"`) || !strings.Contains(logs, "otlp trace export failed") || !strings.Contains(logs, `"status":404`) {
		t.Fatalf("expected a WARN for the failed export, got: %s", logs)
	}
	if strings.Contains(logs, "SECRET_QUERY_TOKEN") {
		t.Fatalf("endpoint query token leaked to logs: %s", logs)
	}
}

func TestOTLPPartialSuccessCountsRejected(t *testing.T) {
	col := newOTLPTestCollector(t, func(_ int, w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"partialSuccess":{"rejectedSpans":"1","errorMessage":"span too old"}}`))
	})
	tel := newOTLPTestCollectorTelemetry(col.URL, nil)
	tel.RecordDecision(DecisionRecord{Timestamp: time.Now(), StatusCode: 200, ClassifierHops: []ClassifierHop{{Model: "m", Start: time.Now()}}})
	shutdownTel(t, tel)
	exported := otlpSpanCount(t, tel, otlpOutcomeExported)
	rejected := otlpSpanCount(t, tel, otlpOutcomeRejected)
	if exported != 1 || rejected != 1 {
		t.Fatalf("exported=%v rejected=%v, want 1 and 1", exported, rejected)
	}
}

func TestOTLPRecordsAfterShutdownAreCountedDropped(t *testing.T) {
	col := newOTLPTestCollector(t, nil)
	tel := newOTLPTestCollectorTelemetry(col.URL, nil)
	shutdownTel(t, tel)
	tel.RecordDecision(DecisionRecord{Timestamp: time.Now(), StatusCode: 200})
	if got := otlpSpanCount(t, tel, otlpOutcomeDropped); got != 1 {
		t.Fatalf("dropped spans = %v, want 1", got)
	}
}

// stallOTLPExporter fills one batch so the export loop posts it, and holds every POST until
// release is called (also at cleanup), so nothing drains the queue meanwhile. Holding only
// the first POST would not be enough: if it ran into the exporter's HTTP timeout on a slow
// machine, the retry would be answered and the queue would drain mid-test. It returns the
// telemetry, the number of spans in the held batch, and release.
func stallOTLPExporter(t *testing.T) (*Collector, int, func()) {
	t.Helper()
	started, held := make(chan struct{}), make(chan struct{})
	var startOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(held) }) }
	col := newOTLPTestCollector(t, func(n int, w http.ResponseWriter) {
		startOnce.Do(func() { close(started) })
		<-held
		w.WriteHeader(http.StatusOK)
	})
	t.Cleanup(release) // runs before the server's Close (cleanups are LIFO)
	tel := newOTLPTestCollectorTelemetry(col.URL, nil)
	rec := tracedRecord()
	for i := 0; i < otlpMaxAttemptSpans; i++ {
		rec.BeginUpstreamAttempt(UpstreamAttempt{KeyIndex: -1})
		rec.EndUpstreamAttempt(503, nil)
	}
	per := len(spansFromDecision(rec))
	held0 := 0
	for held0 < otlpMaxBatchSpans {
		tel.otlp.EnqueueDecision(rec)
		held0 += per
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("exporter never posted the first batch")
	}
	if n := len(tel.otlp.ch); n != 0 || tel.otlp.queuedBytes.Load() != 0 {
		t.Fatalf("queue not empty while the export loop is held: %d items, %d bytes", n, tel.otlp.queuedBytes.Load())
	}
	return tel, held0, release
}

// Many concurrent requests against a stalled collector: exactly otlpQueueCapacity requests
// are queued, the rest are counted dropped without blocking, and every queued span is
// exported once the collector recovers.
func TestOTLPQueueCountCapUnderConcurrentLoad(t *testing.T) {
	tel, heldSpans, release := stallOTLPExporter(t)
	const extra, workers = 300, 16
	total := otlpQueueCapacity + extra
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for next.Add(1) <= int64(total) {
				tel.otlp.EnqueueDecision(tracedRecord()) // one span each
			}
		}()
	}
	wg.Wait()
	if got := otlpSpanCount(t, tel, otlpOutcomeDropped); got != extra {
		t.Fatalf("dropped spans = %v, want %d", got, extra)
	}
	if n := len(tel.otlp.ch); n != otlpQueueCapacity {
		t.Fatalf("queued items = %d, want %d", n, otlpQueueCapacity)
	}
	release()
	shutdownTel(t, tel)
	if got := otlpSpanCount(t, tel, otlpOutcomeExported); got != float64(heldSpans+otlpQueueCapacity) {
		t.Fatalf("exported spans = %v, want %d", got, heldSpans+otlpQueueCapacity)
	}
	if b := tel.otlp.queuedBytes.Load(); b != 0 {
		t.Fatalf("queuedBytes = %d after shutdown, want 0", b)
	}
}

// Large requests against a stalled collector: the byte cap binds well before the count cap,
// exactly as many requests as fit under it are queued, and every span is accounted for as
// exported or dropped.
func TestOTLPQueueByteCapUnderConcurrentLoad(t *testing.T) {
	tel, heldSpans, release := stallOTLPExporter(t)
	long := strings.Repeat("x", otlpMaxAttrBytes)
	big := tracedRecord()
	big.RequestedModel, big.RouteModel, big.UpstreamProvider, big.UpstreamModel = long, long, long, long
	for i := 0; i < otlpMaxAttemptSpans; i++ {
		big.BeginUpstreamAttempt(UpstreamAttempt{Provider: long, Model: long, Host: long, FallbackReason: long, KeyIndex: 2})
		big.EndUpstreamAttempt(503, nil)
	}
	spans := spansFromDecision(big)
	size := estimateSpansBytes(spans)
	fits := int(otlpQueueMaxBytes / size)
	total := fits + 64
	if total >= otlpQueueCapacity {
		t.Fatalf("record too small (%d bytes) for the byte cap to bind before the count cap", size)
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for next.Add(1) <= int64(total) {
				tel.otlp.EnqueueDecision(big)
			}
		}()
	}
	wg.Wait()
	// Every request has the same size and nothing drains, so the count is exact: a request
	// is refused only once the queued bytes plus its own exceed the cap, which cannot
	// happen before `fits` requests are in.
	queued := len(tel.otlp.ch)
	if queued != fits {
		t.Fatalf("queued items = %d, want %d", queued, fits)
	}
	if b := tel.otlp.queuedBytes.Load(); b > otlpQueueMaxBytes || b != int64(queued)*size {
		t.Fatalf("queuedBytes = %d for %d items of %d bytes (cap %d)", b, queued, size, otlpQueueMaxBytes)
	}
	if got := otlpSpanCount(t, tel, otlpOutcomeDropped); got != float64((total-queued)*len(spans)) {
		t.Fatalf("dropped spans = %v, want %d", got, (total-queued)*len(spans))
	}
	release()
	shutdownTel(t, tel)
	if got := otlpSpanCount(t, tel, otlpOutcomeExported); got != float64(heldSpans+queued*len(spans)) {
		t.Fatalf("exported spans = %v, want %d", got, heldSpans+queued*len(spans))
	}
	if b := tel.otlp.queuedBytes.Load(); b != 0 {
		t.Fatalf("queuedBytes = %d after shutdown, want 0", b)
	}
}

// Enqueuing while the export loop drains, with Shutdown called while enqueuers are still
// running: small and large requests are mixed so batches flush on both the span and the
// byte limit and the queued bytes rise and fall. Whatever the interleaving, every span
// ends up counted exactly once (exported, or dropped at a cap or after shutdown began) and
// nothing is left in the queue or in its byte count.
func TestOTLPEnqueueWhileDrainingAndShutdown(t *testing.T) {
	col := newOTLPTestCollector(t, nil) // answers 200 at once
	tel := newOTLPTestCollectorTelemetry(col.URL, nil)

	small := tracedRecord()
	long := strings.Repeat("x", otlpMaxAttrBytes)
	big := tracedRecord()
	big.RequestedModel, big.RouteModel, big.UpstreamProvider, big.UpstreamModel = long, long, long, long
	for i := 0; i < otlpMaxAttemptSpans; i++ {
		big.BeginUpstreamAttempt(UpstreamAttempt{Provider: long, Model: long, Host: long, FallbackReason: long, KeyIndex: 2})
		big.EndUpstreamAttempt(503, nil)
	}
	smallSpans, bigSpans := len(spansFromDecision(small)), len(spansFromDecision(big))

	const workers, perWorker = 16, 120
	var enqueued, wantSpans atomic.Int64
	shutdownErr := make(chan error, 1)
	var shutdownOnce sync.Once
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				rec, n := small, smallSpans
				if (i+w)%3 == 0 {
					rec, n = big, bigSpans
				}
				wantSpans.Add(int64(n))
				tel.otlp.EnqueueDecision(rec)
				// Half way through, shut down while the other enqueuers keep going.
				if enqueued.Add(1) == workers*perWorker/2 {
					shutdownOnce.Do(func() {
						go func() {
							ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
							defer cancel()
							shutdownErr <- tel.Shutdown(ctx)
						}()
					})
				}
			}
		}(w)
	}
	wg.Wait()
	if err := <-shutdownErr; err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	exported := otlpSpanCount(t, tel, otlpOutcomeExported)
	dropped := otlpSpanCount(t, tel, otlpOutcomeDropped)
	failed := otlpSpanCount(t, tel, otlpOutcomeFailed)
	rejected := otlpSpanCount(t, tel, otlpOutcomeRejected)
	if got := exported + dropped + failed + rejected; got != float64(wantSpans.Load()) {
		t.Fatalf("spans accounted for = %v (exported %v, dropped %v, failed %v, rejected %v), want %d",
			got, exported, dropped, failed, rejected, wantSpans.Load())
	}
	if exported == 0 || failed != 0 || rejected != 0 {
		t.Fatalf("exported %v, failed %v, rejected %v: want some exported and none failed or rejected", exported, failed, rejected)
	}
	if n, b := len(tel.otlp.ch), tel.otlp.queuedBytes.Load(); n != 0 || b != 0 {
		t.Fatalf("after shutdown: %d items and %d bytes still queued", n, b)
	}
	// What the collector received is what was counted as exported.
	if got := float64(len(col.spans(t))); got != exported {
		t.Fatalf("collector received %v spans, exporter counted %v exported", got, exported)
	}
}

// Shutdown with an already-expired context abandons the flush and says so in the metric.
func TestOTLPShutdownDeadlineCountsUnsentSpansFailed(t *testing.T) {
	col := newOTLPTestCollector(t, nil)
	tel := newOTLPTestCollectorTelemetry(col.URL, nil)
	tel.RecordDecision(DecisionRecord{Timestamp: time.Now(), StatusCode: 200})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := tel.Shutdown(ctx); err == nil {
		t.Fatalf("expected ctx error from Shutdown with an expired context")
	}
	if got := otlpSpanCount(t, tel, otlpOutcomeFailed); got != 1 {
		t.Fatalf("failed spans = %v, want 1", got)
	}
}

// Client-supplied strings (the requested model is bounded only by the 32 MiB body cap)
// are truncated, so a span, the queue and a batch stay small.
func TestOTLPStringAttributesAreTruncated(t *testing.T) {
	col := newOTLPTestCollector(t, nil)
	tel := newOTLPTestCollectorTelemetry(col.URL, nil)
	tel.RecordDecision(DecisionRecord{Timestamp: time.Now(), StatusCode: 200, RequestedModel: strings.Repeat("m", 20<<20)})
	shutdownTel(t, tel)
	col.mu.Lock()
	defer col.mu.Unlock()
	if len(col.bodies) != 1 {
		t.Fatalf("expected one POST, got %d", len(col.bodies))
	}
	if n := len(col.bodies[0]); n > 4096 {
		t.Fatalf("expected a small POST, got %d bytes", n)
	}
}

func TestOTLPEndpointValidationRejectsUserinfoWithoutEchoingIt(t *testing.T) {
	_, err := config.Load([]byte(`
version: 2
server:
  allow_anonymous: true
telemetry:
  otlp:
    enabled: true
    endpoint: https://user:SECRET_PASS@tempo.example
providers:
  p1:
    endpoint:
      base_url: http://127.0.0.1:8000
`), config.LoadOptions{})
	if err == nil || !strings.Contains(err.Error(), "userinfo") {
		t.Fatalf("expected userinfo rejection, got %v", err)
	}
	if strings.Contains(err.Error(), "SECRET_PASS") {
		t.Fatalf("validation error echoed the credential: %v", err)
	}
}

type lockedWriter struct {
	w  io.Writer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func otlpSpanCount(t *testing.T, tel *Collector, outcome string) float64 {
	t.Helper()
	mfs, err := tel.Registry().Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "marv_otlp_spans_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "outcome" && lp.GetValue() == outcome {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}
