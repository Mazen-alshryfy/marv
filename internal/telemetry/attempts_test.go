package telemetry

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/config"
)

func spansNamed(spans []otlpSpan, name string) []otlpSpan {
	var out []otlpSpan
	for _, sp := range spans {
		if sp.Name == name {
			out = append(out, sp)
		}
	}
	return out
}

func tracedRecord() DecisionRecord {
	return DecisionRecord{
		Timestamp:  time.Now().Add(-time.Second),
		RequestID:  "marv_req_attempts",
		TraceID:    "4bf92f3577b34da6a3ce929d0e0e4736",
		SpanID:     "00f067aa0ba902b7",
		StatusCode: 200,
		DurationMs: 1000,
	}
}

// A failed attempt is closed explicitly; the attempt that ends the request stays open and
// takes the record's outcome at export. Each becomes a client span under the root.
func TestUpstreamAttemptSpans(t *testing.T) {
	rec := tracedRecord()
	id1 := rec.BeginUpstreamAttempt(UpstreamAttempt{Provider: "p1", Model: "m1", Host: "a:1", KeyIndex: -1})
	rec.NoteUpstreamAttemptKey(0)
	rec.NoteUpstreamAttemptResponse(503)
	rec.EndUpstreamAttempt(503, errors.New("upstream HTTP 503"))
	id2 := rec.BeginUpstreamAttempt(UpstreamAttempt{Provider: "p2", Model: "m2", Host: "b:2", KeyIndex: -1, FallbackReason: "503"})
	rec.NoteUpstreamAttemptResponse(200)
	rec.TTFTMs = 40
	if len(id1) != 16 || len(id2) != 16 || id1 == id2 {
		t.Fatalf("attempt span IDs must be fresh 16-hex IDs, got %q %q", id1, id2)
	}

	spans := spansFromDecision(rec)
	ups := spansNamed(spans, "marv.upstream")
	if len(ups) != 2 {
		t.Fatalf("expected 2 marv.upstream spans, got %d: %+v", len(ups), spans)
	}
	for i, sp := range ups {
		if sp.Kind != 3 || sp.ParentSpanID != rec.SpanID || sp.TraceID != rec.TraceID {
			t.Fatalf("attempt span %d must be a CLIENT child of the root: %+v", i, sp)
		}
	}
	first, second := ups[0], ups[1]
	if first.SpanID != id1 || second.SpanID != id2 {
		t.Fatalf("exported span IDs must be the ones returned at Begin (traceparent parent): %s %s", first.SpanID, second.SpanID)
	}
	for k, want := range map[string]string{
		"marv.attempt": "1", "marv.upstream_provider": "p1", "marv.upstream_model": "m1", "marv.upstream_host": "a:1",
		"marv.key_index": "0", "http.response.status_code": "503", "error.type": "upstream_http_503",
	} {
		if got, _ := spanAttr(first, k); got != want {
			t.Errorf("first attempt %s = %q, want %q", k, got, want)
		}
	}
	if first.Status.Code != 2 {
		t.Errorf("failed attempt must have ERROR status, got %+v", first.Status)
	}
	for k, want := range map[string]string{
		"marv.attempt": "2", "marv.upstream_provider": "p2", "marv.fallback_reason": "503",
		"http.response.status_code": "200", "marv.ttft_ms": "40",
	} {
		if got, _ := spanAttr(second, k); got != want {
			t.Errorf("second attempt %s = %q, want %q", k, got, want)
		}
	}
	if _, ok := spanAttr(second, "error.type"); ok || second.Status.Code != 0 {
		t.Errorf("successful attempt must carry no error.type and UNSET status: %+v", second)
	}
	if _, ok := spanAttr(second, "marv.key_index"); ok {
		t.Errorf("keyless attempt must not carry marv.key_index")
	}
	var rootEnd, secondEnd int64
	fmt.Sscan(spans[0].EndTimeUnixNano, &rootEnd)
	fmt.Sscan(second.EndTimeUnixNano, &secondEnd)
	if secondEnd > rootEnd {
		t.Errorf("attempt span must not end after the root: %d > %d", secondEnd, rootEnd)
	}
}

// Every way the request-ending attempt can end maps to a fixed code and the right status.
func TestOpenAttemptTakesRecordOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, recErr string
		upstream     int
		wantType     string
		wantCode     int
	}{
		{"committed 2xx", "", 200, "", 0},
		{"relayed 4xx", "", 404, "404", 2},
		{"client gone before response", "client disconnected", 0, "client_disconnected", 0},
		{"client gone mid-stream", "client disconnected mid-stream", 200, "client_disconnected", 0},
		{"stream broke", "upstream SSE stream idle timeout exceeded", 200, "stream_idle_timeout", 2},
		{"truncated body", "upstream response read error: unexpected EOF", 200, "upstream_read_error", 2},
		{"oversized body", "upstream response exceeded 1 byte limit", 200, "upstream_response_too_large", 2},
		{"failed response event", "upstream reported the response as failed", 200, "response_failed", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := tracedRecord()
			rec.BeginUpstreamAttempt(UpstreamAttempt{Provider: "p", Model: "m", KeyIndex: -1})
			if tc.upstream > 0 {
				rec.NoteUpstreamAttemptResponse(tc.upstream)
			}
			rec.Error = tc.recErr
			ups := spansNamed(spansFromDecision(rec), "marv.upstream")
			if len(ups) != 1 {
				t.Fatalf("expected 1 attempt span, got %d", len(ups))
			}
			got, _ := spanAttr(ups[0], "error.type")
			if got != tc.wantType || ups[0].Status.Code != tc.wantCode {
				t.Fatalf("error.type=%q status=%d, want %q %d", got, ups[0].Status.Code, tc.wantType, tc.wantCode)
			}
		})
	}
}

// Failures that make marv move on are closed with a fixed code, never raw text.
func TestEndUpstreamAttemptCodes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		err      error
		wantType string
	}{
		{"ttft timeout", 0, errors.New("upstream time-to-first-token timeout exceeded"), "ttft_timeout"},
		{"transport", 0, errors.New(`Post "http://10.0.0.1/v1/chat/completions": dial tcp: refused`), "transport_error"},
		{"overflow", 400, errors.New("upstream context window exceeded"), "context_overflow"},
		{"responses missing", 404, errors.New("upstream HTTP 404: /v1/responses not served"), "upstream_http_404"},
		{"egress guard", 0, errors.New("upstream provider dialect does not match endpoint dialect: /v1/responses ..."), "dialect_mismatch"},
		{"response translation", 200, errors.New("failed to translate anthropic response to openai: SECRET"), "translation_error"},
		{"stream upstream error", 200, errors.New("upstream stream error (overloaded_error): SECRET"), "upstream_stream_error"},
		{"unknown text", 0, errors.New("SECRET prompt text"), "other"},
		{"no error, status only", 502, nil, "502"},
		{"no error, no status", 0, nil, "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := tracedRecord()
			rec.BeginUpstreamAttempt(UpstreamAttempt{KeyIndex: -1})
			rec.EndUpstreamAttempt(tc.status, tc.err)
			if got := rec.UpstreamAttempts[0].ErrorType; got != tc.wantType {
				t.Fatalf("ErrorType = %q, want %q", got, tc.wantType)
			}
			ups := spansFromDecision(rec)[1]
			if ups.Status.Code != 2 {
				t.Fatalf("a failed attempt must be ERROR, got %+v", ups.Status)
			}
		})
	}
}

func TestUpstreamAttemptsNotCollectedWhenUntraced(t *testing.T) {
	rec := tracedRecord()
	rec.SpanID = "" // OTLP off, or the request was not sampled
	if id := rec.BeginUpstreamAttempt(UpstreamAttempt{}); id != "" {
		t.Fatalf("untraced request must not get an attempt span ID, got %q", id)
	}
	rec.NoteUpstreamAttemptKey(1)
	rec.NoteUpstreamAttemptResponse(200)
	rec.EndUpstreamAttempt(500, errors.New("x"))
	if len(rec.UpstreamAttempts) != 0 {
		t.Fatalf("untraced request collected attempts: %+v", rec.UpstreamAttempts)
	}
}

// One classifier span per classifier call, not per hop: the failed call carries its
// error.type, the call that answered carries the choice.
func TestClassifierSpanPerAttempt(t *testing.T) {
	rec := tracedRecord()
	t0 := time.Now().Add(-500 * time.Millisecond)
	rec.ClassifierHops = []ClassifierHop{{
		VirtualModel: "virtual/a",
		Model:        "clf/b",
		Choice:       "fast",
		Start:        t0,
		Latency:      300 * time.Millisecond,
		Attempts: []ClassifierAttempt{
			{Model: "clf/a", Error: "classifier timeout: context deadline exceeded SECRET", Start: t0, Latency: 200 * time.Millisecond},
			{Model: "clf/b", Start: t0.Add(200 * time.Millisecond), Latency: 100 * time.Millisecond},
		},
	}}
	clf := spansNamed(spansFromDecision(rec), "marv.classifier")
	if len(clf) != 2 {
		t.Fatalf("expected one classifier span per attempt (2), got %d", len(clf))
	}
	if m, _ := spanAttr(clf[0], "marv.classifier_model"); m != "clf/a" {
		t.Fatalf("first classifier span model = %q", m)
	}
	if et, _ := spanAttr(clf[0], "error.type"); et != "classifier_timeout" || clf[0].Status.Code != 2 {
		t.Fatalf("failed classifier attempt: error.type=%q status=%+v", et, clf[0].Status)
	}
	if _, ok := spanAttr(clf[0], "marv.classifier_choice"); ok {
		t.Fatalf("failed classifier attempt must not carry the hop's choice")
	}
	if c, _ := spanAttr(clf[1], "marv.classifier_choice"); c != "fast" {
		t.Fatalf("answering classifier attempt choice = %q", c)
	}
	if n, _ := spanAttr(clf[1], "marv.classifier_attempt"); n != "2" {
		t.Fatalf("marv.classifier_attempt = %q", n)
	}
	if clf[1].StartTimeUnixNano != fmt.Sprint(t0.Add(200*time.Millisecond).UnixNano()) {
		t.Fatalf("second classifier span must start when that call started")
	}
}

// Child spans per request are capped; the root reports the real totals when it happens.
func TestAttemptAndClassifierSpanCaps(t *testing.T) {
	rec := tracedRecord()
	for i := 0; i < otlpMaxAttemptSpans+4; i++ {
		rec.BeginUpstreamAttempt(UpstreamAttempt{KeyIndex: -1})
		rec.EndUpstreamAttempt(503, nil)
	}
	spans := spansFromDecision(rec)
	if n := len(spansNamed(spans, "marv.upstream")); n != otlpMaxAttemptSpans {
		t.Fatalf("expected %d attempt spans, got %d", otlpMaxAttemptSpans, n)
	}
	if got, _ := spanAttr(spans[0], "marv.attempt_spans_total"); got != fmt.Sprint(otlpMaxAttemptSpans+4) {
		t.Fatalf("root marv.attempt_spans_total = %q", got)
	}
}

// The exporter's queue (count and byte caps) holds whole requests; with per-attempt spans a
// request is bigger, so check a worst-case request still leaves room for hundreds, and a
// typical one stays small enough that the count cap, not the byte cap, binds.
func TestOTLPDecisionSizeBounds(t *testing.T) {
	long := string(make([]byte, 4*otlpMaxAttrBytes))
	worst := tracedRecord()
	worst.RequestedModel, worst.RouteModel, worst.UpstreamProvider, worst.UpstreamModel = long, long, long, long
	worst.UpstreamHost, worst.MatchedRule, worst.Error, worst.VirtualKeyID = long, long, long, long
	worst.VirtualPath = []string{long, long, long}
	for i := 0; i < otlpMaxEvents+10; i++ {
		worst.PrunedClasses = append(worst.PrunedClasses, PrunedClass{VirtualModel: long, Class: long, Reason: long})
	}
	for i := 0; i < otlpMaxClassifierSpans+4; i++ {
		worst.ClassifierHops = append(worst.ClassifierHops, ClassifierHop{
			VirtualModel: long, Model: long, Choice: long, Error: long, Start: time.Now(), Latency: time.Millisecond,
		})
	}
	for i := 0; i < otlpMaxAttemptSpans+10; i++ {
		worst.BeginUpstreamAttempt(UpstreamAttempt{Provider: long, Model: long, Host: long, FallbackReason: long, KeyIndex: 2})
		worst.NoteUpstreamAttemptResponse(503)
		worst.EndUpstreamAttempt(503, errors.New(long))
	}
	worstBytes := estimateSpansBytes(spansFromDecision(worst))
	if worstBytes > 100<<10 {
		t.Fatalf("worst-case request estimates %d bytes; queue byte cap would admit only %d", worstBytes, otlpQueueMaxBytes/worstBytes)
	}
	if otlpQueueMaxBytes/worstBytes < 160 {
		t.Fatalf("byte cap admits only %d worst-case requests", otlpQueueMaxBytes/worstBytes)
	}

	typical := tracedRecord()
	typical.RequestedModel, typical.RouteModel, typical.UpstreamProvider, typical.UpstreamModel = "virtual/coder", "virtual/coder", "vllm", "qwen3"
	typical.ClassifierHops = []ClassifierHop{{VirtualModel: "virtual/coder", Model: "clf/m", Choice: "fast", Start: time.Now(),
		Attempts: []ClassifierAttempt{{Model: "clf/m", Start: time.Now()}}}}
	for i := 0; i < 2; i++ {
		typical.BeginUpstreamAttempt(UpstreamAttempt{Provider: "vllm", Model: "qwen3", Host: "yoshi:8000", KeyIndex: -1})
		typical.NoteUpstreamAttemptResponse(200)
	}
	typicalBytes := estimateSpansBytes(spansFromDecision(typical))
	if typicalBytes*otlpQueueCapacity > otlpQueueMaxBytes {
		t.Fatalf("a typical request (%d bytes) would hit the byte cap before the count cap", typicalBytes)
	}
}

func TestTraceIDRatioSampled(t *testing.T) {
	ids := make([]string, 20000)
	for i := range ids {
		ids[i] = NewTraceID()
	}
	count := func(r float64) int {
		n := 0
		for _, id := range ids {
			if traceIDRatioSampled(id, r) {
				n++
			}
		}
		return n
	}
	if n := count(1); n != len(ids) {
		t.Fatalf("ratio 1 sampled %d/%d", n, len(ids))
	}
	if n := count(0); n != 0 {
		t.Fatalf("ratio 0 sampled %d", n)
	}
	if n := count(0.25); n < 4500 || n > 5500 {
		t.Fatalf("ratio 0.25 sampled %d/20000", n)
	}
	// Deterministic per trace ID, and monotonic: sampled at r implies sampled at any r' > r.
	for _, id := range ids[:200] {
		if traceIDRatioSampled(id, 0.1) && !traceIDRatioSampled(id, 0.5) {
			t.Fatalf("not monotonic for %s", id)
		}
	}
	// The low 8 bytes decide (OTel TraceIDRatioBased).
	if !traceIDRatioSampled("ffffffffffffffff0000000000000001", 0.001) || traceIDRatioSampled("0000000000000001ffffffffffffffff", 0.999) {
		t.Fatalf("trace ID ratio must use the low 8 bytes")
	}
}

func TestStartTraceAppliesSampleRatioOnlyWithoutParent(t *testing.T) {
	ratio := func(r float64) *float64 { return &r }
	newTel := func(r *float64) *Collector {
		c := New(config.TelemetryConfig{OTLP: config.OTLPConfig{Enabled: true, Endpoint: "http://127.0.0.1:1", SampleRatio: r}}, nil)
		t.Cleanup(func() { c.otlp.cancel(); _ = c.Shutdown(t.Context()) })
		return c
	}
	const sampledParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	const unsampledParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00"

	never := newTel(ratio(0))
	if tc := never.StartTrace(""); tc.Sampled || tc.SpanID != "" || tc.TraceID == "" {
		t.Fatalf("ratio 0 without a parent: want unsampled with a logged trace_id and no span ID, got %+v", tc)
	}
	if tc := never.StartTrace(sampledParent); !tc.Sampled || tc.SpanID == "" {
		t.Fatalf("a sampled parent must be followed whatever the ratio, got %+v", tc)
	}

	always := newTel(nil) // unset: today's behaviour, export everything
	for i := 0; i < 50; i++ {
		if tc := always.StartTrace(""); !tc.Sampled || tc.SpanID == "" {
			t.Fatalf("unset sample_ratio must sample every request, got %+v", tc)
		}
	}
	if tc := always.StartTrace(unsampledParent); tc.Sampled || tc.SpanID != "" {
		t.Fatalf("an unsampled parent must be followed whatever the ratio, got %+v", tc)
	}

	half := newTel(ratio(0.5))
	n := 0
	for i := 0; i < 2000; i++ {
		if half.StartTrace("").Sampled {
			n++
		}
	}
	if n < 800 || n > 1200 {
		t.Fatalf("ratio 0.5 sampled %d/2000", n)
	}
}

// Like marv's upstream transports, the exporter must ignore HTTP(S)_PROXY so an ambient
// proxy never sees the collector's auth headers. (A behavioural check would not work:
// Go's environment proxy skips loopback hosts, which is where test collectors live.)
func TestOTLPExporterIgnoresEnvironmentProxy(t *testing.T) {
	exp := newOTLPExporter(config.OTLPConfig{Enabled: true, Endpoint: "http://127.0.0.1:1"}, nil, nil)
	defer func() { exp.cancel(); _ = exp.Shutdown(t.Context()) }()
	tr, ok := exp.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("exporter transport is %T, want *http.Transport", exp.client.Transport)
	}
	if tr.Proxy != nil {
		t.Fatalf("exporter transport must not use a proxy (Proxy must be nil)")
	}
}
