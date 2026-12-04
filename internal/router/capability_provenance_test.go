package router

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
)

// A rejection caused by an embedded-table value says so in the client-facing
// error, without naming the provider, upstream model or table rule, and the
// decision lists the rejected target with the rule and its source URL.
func TestCapabilityRejectionProvenance(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-haiku-4-5-20251001"},{"id":"claude-sonnet-4-6"}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	rawYAML := `
version: 1
providers:
  cloud:
    type: anthropic-compatible
    dialect: anthropic
    base_url: ` + srv.URL + `
    keys: [sk-test]
    passthrough: [claude-sonnet-4-6, quick]
    aliases:
      - match: "claude-haiku-4-5-*"
        as: quick
    models:
      claude-sonnet-4-6:
        capabilities:
          vision: false
virtual_providers:
  virtual:
    models:
      picker:
        type: complex
        classifier:
          target: cloud/claude-sonnet-4-6
        catch_all:
          target: cloud/claude-sonnet-4-6
        classes:
          - name: small
            signals: ["short answers"]
            examples: ["what is 2+2"]
            route:
              target: cloud/quick
          - name: big
            signals: ["long answers"]
            examples: ["write an essay"]
            route:
              target: cloud/claude-sonnet-4-6
virtual_keys:
  tester:
    name: Tester
    key: vk-test
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	cat.RefreshAll(context.Background())
	rt, err := New(cfg, cat, &stubClassifier{returnClass: "big"})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	route := func(model string, caps catalog.RequestCapabilities) (*Decision, error) {
		return rt.Route(context.Background(), Request{VirtualKeySecret: "vk-test", RequestedModel: model, Capabilities: caps})
	}

	// Alias over a table model: the 64K max_output_tokens comes from the table.
	dec, err := route("cloud/quick", catalog.RequestCapabilities{RequestedMaxOutput: 100000})
	if !errors.Is(err, ErrCapabilityMismatch) {
		t.Fatalf("want ErrCapabilityMismatch, got %v", err)
	}
	msg := err.Error()
	for _, s := range []string{"exceed max_output_tokens (64000)", "built-in capability table", "embedded_capabilities: false"} {
		if !strings.Contains(msg, s) {
			t.Errorf("client error %q missing %q", msg, s)
		}
	}
	for _, s := range []string{"haiku", "20251001", "http", "rule"} {
		if strings.Contains(strings.ToLower(msg), s) {
			t.Errorf("client error %q leaks %q", msg, s)
		}
	}
	if dec == nil || len(dec.CapabilityRejections) != 1 {
		t.Fatalf("want one capability rejection on the decision, got %+v", dec)
	}
	cr := dec.CapabilityRejections[0]
	if cr.Target != "cloud/quick" || cr.Field != "max_output_tokens" || cr.Source == nil ||
		cr.Source.Kind != config.SourceEmbeddedTable || !strings.Contains(cr.Source.Rule, "claude-haiku-4-5") ||
		!strings.HasPrefix(cr.Source.URL, "https://") {
		t.Fatalf("rejection lacks table provenance: %+v (source %+v)", cr, cr.Source)
	}
	if strings.Contains(cr.Detail, "built-in") {
		t.Errorf("decision detail should be the bare check message, got %q", cr.Detail)
	}

	// Per-model config value: the client error says config, the record says model_config.
	dec, err = route("cloud/claude-sonnet-4-6", catalog.RequestCapabilities{HasImages: true})
	if !errors.Is(err, ErrCapabilityMismatch) || !strings.Contains(err.Error(), "(vision is set in marv's config)") {
		t.Fatalf("want config-sourced vision rejection, got %v", err)
	}
	if len(dec.CapabilityRejections) != 1 || dec.CapabilityRejections[0].Source.Kind != config.SourceModelConfig {
		t.Fatalf("want model_config rejection, got %+v", dec.CapabilityRejections)
	}

	// Pre-classification pruning records the rejected class primary too; the
	// request itself still routes (to the surviving class).
	dec, err = route("virtual/picker", catalog.RequestCapabilities{RequestedMaxOutput: 100000})
	if err != nil {
		t.Fatalf("complex route: %v", err)
	}
	if len(dec.PrunedClasses) != 1 || !strings.HasPrefix(dec.PrunedClasses[0].Reason, "capability:") {
		t.Fatalf("want class small pruned for capability, got %+v", dec.PrunedClasses)
	}
	found := false
	for _, cr := range dec.CapabilityRejections {
		if cr.Target == "cloud/quick" && cr.Source != nil && cr.Source.Kind == config.SourceEmbeddedTable {
			found = true
		}
	}
	if !found {
		t.Fatalf("pruned class primary missing from capability rejections: %+v", dec.CapabilityRejections)
	}

	// A passing request records nothing.
	dec, err = route("cloud/quick", catalog.RequestCapabilities{RequestedMaxOutput: 1000})
	if err != nil || len(dec.CapabilityRejections) != 0 {
		t.Fatalf("passing request: err=%v rejections=%+v", err, dec.CapabilityRejections)
	}
}
