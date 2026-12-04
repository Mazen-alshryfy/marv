package telemetry

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/config"
)

func TestParseTraceparent(t *testing.T) {
	tid, pid, ok := ParseTraceparent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if !ok || tid != "4bf92f3577b34da6a3ce929d0e0e4736" || pid != "00f067aa0ba902b7" {
		t.Fatalf("unexpected parse result: ok=%v tid=%q pid=%q", ok, tid, pid)
	}
	for _, bad := range []string{
		"",
		"invalid",
		"ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"00-00000000000000000000000000000000-00f067aa0ba902b7-01",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01",
		"00-short-00f067aa0ba902b7-01",
	} {
		if _, _, ok := ParseTraceparent(bad); ok {
			t.Fatalf("expected invalid traceparent %q to be rejected", bad)
		}
	}
}

func TestResolveOTLPTracesURL(t *testing.T) {
	if got, ok := resolveOTLPTracesURL("http://alloy.monitoring:4318"); !ok || got != "http://alloy.monitoring:4318/v1/traces" {
		t.Fatalf("got %q ok=%v", got, ok)
	}
	if got, ok := resolveOTLPTracesURL("https://tempo.example/custom/v1/traces"); !ok || got != "https://tempo.example/custom/v1/traces" {
		t.Fatalf("got %q ok=%v", got, ok)
	}
	if _, ok := resolveOTLPTracesURL("ftp://bad"); ok {
		t.Fatalf("expected non-http scheme rejected")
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

	tid, pid := tel.StartTrace("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if tid != "4bf92f3577b34da6a3ce929d0e0e4736" || pid != "00f067aa0ba902b7" {
		t.Fatalf("StartTrace mismatch: tid=%q pid=%q", tid, pid)
	}

	tel.RecordDecision(DecisionRecord{
		Timestamp:         time.Now().UTC(),
		RequestID:         "marv_req_1",
		TraceID:           tid,
		ParentSpanID:      pid,
		VirtualKeyID:      "mike",
		RequestedModel:    "virtual/coder:local-only",
		RouteModel:        "virtual/coder",
		UpstreamProvider:  "vllm[yoshi]",
		UpstreamModel:     "qwen3.8-27b",
		ClientDialect:     "anthropic",
		UpstreamHost:      "yoshi:8000",
		LocalOnly:         true,
		VirtualPath:       []string{"virtual/coder", "virtual/medium"},
		PrunedClasses:     []PrunedClass{{VirtualModel: "virtual/coder", Class: "vision", Reason: "capability:no_vision"}},
		ClassifierModel:   "llamacpp[iapetus]/ternary-bonsai-2.5-27b",
		ClassifierChoice:  "medium",
		ClassifierMs:      18,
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
	if root.Name != "marv.inference" || root.TraceID != tid || root.ParentSpanID != pid {
		t.Fatalf("unexpected root span: %+v", root)
	}
	if len(root.Events) != 1 || root.Events[0].Name != "pruned_class" {
		t.Fatalf("expected pruned_class event on root span, got %+v", root.Events)
	}
	if clf.Name != "marv.classifier" || clf.TraceID != tid || clf.ParentSpanID != root.SpanID {
		t.Fatalf("unexpected classifier child span: %+v", clf)
	}
}

func TestOTLPConfigValidationAndWarnings(t *testing.T) {
	badYAML := `
version: 1
server:
  allow_anonymous: true
telemetry:
  otlp:
    enabled: true
providers:
  p1:
    type: openai
    base_url: http://127.0.0.1:8000
`
	if _, err := config.Load([]byte(badYAML), config.LoadOptions{}); err == nil {
		t.Fatalf("expected error when telemetry.otlp.enabled=true without endpoint")
	}

	goodYAML := `
version: 1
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
    type: openai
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
