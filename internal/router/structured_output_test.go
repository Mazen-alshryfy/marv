package router

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/tokenest"
)

// TestAnthropicStructuredOutputPruning drives real Anthropic-dialect request bodies through
// InspectBody and Route: a target declared structured_outputs: false is pruned, a target whose
// capability is unknown is still used (fail open), and catch_all is never capability-blocked.
func TestAnthropicStructuredOutputPruning(t *testing.T) {
	rawYAML := `
version: 2
providers:
  local:
    endpoint:
      engine: llamacpp
      dialects: [openai, anthropic]
      base_url: http://127.0.0.1:8081
    local: true
    discover: true
    models:
      nostruct:
        capabilities: { structured_outputs: false }
      unknown: {}
virtual_keys:
  k1: { name: k1, key: s1 }
virtual_providers:
  virtual:
    models:
      lab:
        type: complex
        classifier: { target: local/clf }
        # Both catch_all targets are structured_outputs:false. The fallback is there because
        # resolveRouteSpec re-adds a lone catch_all primary as a safety net, so only a
        # capability-incapable fallback shows that catch_all skips capability checks.
        catch_all:
          target: local/ca-nostruct
          fallbacks:
            - target: local/nostruct
              weight: 100
        classes:
          - name: on-nostruct
            signals: ["a"]
            examples: ["a"]
            route:
              target: local/nostruct
              fallbacks:
                - target: local/unknown
                  weight: 100
          - name: on-unknown
            signals: ["b"]
            examples: ["b"]
            route:
              target: local/unknown
              fallbacks:
                - target: local/nostruct
                  weight: 100
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	no := false
	noStruct := &config.Capabilities{StructuredOutputs: &no}
	cat.SetModelHealthForTest("local/clf", catalog.StatusHealthy, nil)
	cat.SetModelHealthForTest("local/unknown", catalog.StatusHealthy, nil) // capability unknown -> fail open
	cat.SetModelHealthForTest("local/nostruct", catalog.StatusHealthy, noStruct)
	cat.SetModelHealthForTest("local/ca-nostruct", catalog.StatusHealthy, noStruct)

	clf := &stubClassifier{returnClass: "on-unknown"}
	rt, err := New(cfg, cat, clf)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	est := tokenest.New()
	route := func(t *testing.T, model, body string) (*Decision, error) {
		t.Helper()
		ins, err := est.InspectBody([]byte(body))
		if err != nil {
			t.Fatalf("InspectBody: %v", err)
		}
		return rt.Route(context.Background(), Request{
			VirtualKeySecret: "s1",
			RequestedModel:   model,
			Dialect:          "anthropic",
			Capabilities:     ins.Capabilities,
			PromptExcerpt:    ins.ClassifierExcerpt,
		})
	}
	candidateIDs := func(dec *Decision) []string {
		var ids []string
		for _, c := range dec.Candidates {
			ids = append(ids, c.CanonicalID)
		}
		return ids
	}
	contains := func(ids []string, id string) bool {
		for _, x := range ids {
			if x == id {
				return true
			}
		}
		return false
	}

	const msgs = `"max_tokens":64,"messages":[{"role":"user","content":"extract it"}]`
	bodies := map[string]string{
		"output_config": `{"model":"%s","output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}},` + msgs + `}`,
		"output_format": `{"model":"%s","output_format":{"type":"json_schema","schema":{"type":"object"}},` + msgs + `}`,
		"strict_tool":   `{"model":"%s","tools":[{"name":"f","strict":true,"input_schema":{"type":"object"}}],` + msgs + `}`,
	}
	withModel := func(tmpl, model string) string {
		return fmt.Sprintf(tmpl, model)
	}

	for name, tmpl := range bodies {
		t.Run(name, func(t *testing.T) {
			// Class pruning: the class whose primary is structured_outputs:false is not offered to
			// the classifier, and the surviving class's plan drops that target as a fallback.
			clf.called, clf.returnClass = 0, "on-unknown"
			dec, err := route(t, "virtual/lab", withModel(tmpl, "virtual/lab"))
			if err != nil {
				t.Fatalf("Route: %v", err)
			}
			if clf.called != 1 || len(clf.lastClasses) != 1 || clf.lastClasses[0] != "on-unknown" {
				t.Fatalf("expected only on-unknown offered to classifier, got classes=%v pruned=%+v", clf.lastClasses, dec.PrunedClasses)
			}
			ids := candidateIDs(dec)
			if dec.UsedCatchAll || len(ids) == 0 || ids[0] != "local/unknown" || contains(ids, "local/nostruct") {
				t.Fatalf("expected local/unknown without local/nostruct, got %v (catch_all=%v)", ids, dec.UsedCatchAll)
			}

			// catch_all is never capability-blocked, even when it is structured_outputs:false.
			clf.called, clf.returnClass = 0, BailOutClass
			dec, err = route(t, "virtual/lab", withModel(tmpl, "virtual/lab"))
			if err != nil {
				t.Fatalf("Route (bail_out): %v", err)
			}
			if ids := candidateIDs(dec); !dec.UsedCatchAll || len(ids) != 2 || ids[0] != "local/ca-nostruct" || ids[1] != "local/nostruct" {
				t.Fatalf("expected catch_all [local/ca-nostruct local/nostruct], got %v (catch_all=%v)", ids, dec.UsedCatchAll)
			}

			// Direct real-model requests: known-incapable is rejected, unknown fails open.
			if _, err := route(t, "local/nostruct", withModel(tmpl, "local/nostruct")); !errors.Is(err, ErrCapabilityMismatch) {
				t.Fatalf("expected ErrCapabilityMismatch for local/nostruct, got %v", err)
			}
			if dec, err := route(t, "local/unknown", withModel(tmpl, "local/unknown")); err != nil || candidateIDs(dec)[0] != "local/unknown" {
				t.Fatalf("expected local/unknown to fail open, got dec=%+v err=%v", dec, err)
			}
		})
	}

	// Control: the same Anthropic request without a structured-output signal (including forced
	// tool use) keeps both classes and the structured_outputs:false target.
	t.Run("control_forced_tool_choice", func(t *testing.T) {
		body := `{"model":"virtual/lab","tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":"f"},` + msgs + `}`
		clf.called, clf.returnClass = 0, "on-nostruct"
		dec, err := route(t, "virtual/lab", body)
		if err != nil {
			t.Fatalf("Route: %v", err)
		}
		if len(clf.lastClasses) != 2 {
			t.Fatalf("expected both classes offered without a structured-output signal, got %v", clf.lastClasses)
		}
		if ids := candidateIDs(dec); len(ids) == 0 || ids[0] != "local/nostruct" {
			t.Fatalf("expected local/nostruct first, got %v", ids)
		}
	})
}
