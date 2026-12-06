package router

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mwpastore/marv/internal/catalog"
)

// A request that continues upstream-held state and asks for a virtual model is sent
// straight to the target holding it: no classification, no fallbacks, no sticky pin.
func TestStateTargetBypassesVirtualModel(t *testing.T) {
	_, cat, cfg := loadTestRouter(t, "configs/testdata/valid-escalation-policy.yaml", nil)
	cfg.Sessions.Enabled = true
	clf := &stubClassifier{returnClass: "mid"}
	rt, err := New(cfg, cat, clf)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	base := Request{
		VirtualKeySecret: cfg.VirtualKeys["tester"].Key,
		RequestedModel:   policyLabVM,
		SessionID:        "sess",
		Capabilities:     catalog.RequestCapabilities{EstimatedInputTokens: 500},
	}

	req := base
	req.StateTarget = "local/catchall"
	dec, err := rt.Route(context.Background(), req)
	if err != nil {
		t.Fatalf("route: %v", err)
	}
	if len(dec.Plan) != 1 || dec.Plan[0].Target == nil || dec.Plan[0].Target.CanonicalID != "local/catchall" || len(dec.Candidates) != 1 {
		t.Fatalf("plan = %+v, want only the state target", dec.Plan)
	}
	if dec.StateTarget != "local/catchall" || dec.RouteModel != policyLabVM || len(dec.VirtualPath) != 0 || len(dec.Hops) != 0 {
		t.Fatalf("decision: state_target=%q route=%q path=%v hops=%d", dec.StateTarget, dec.RouteModel, dec.VirtualPath, len(dec.Hops))
	}
	if clf.called != 0 {
		t.Fatalf("the classifier was called %d times", clf.called)
	}
	// Neither reads nor writes the session's pin.
	rt.CommitSessionPin(dec, "local/catchall")
	if n := rt.Sessions().Len(); n != 0 || dec.SessionHit || dec.SessionEscalated {
		t.Fatalf("sticky session touched: %d pins, hit=%v escalated=%v", n, dec.SessionHit, dec.SessionEscalated)
	}

	// An ordinary turn pins the session; a state-target turn after it leaves the pin alone.
	pinned := routeAndCommit(t, rt, base)
	before, _ := rt.Sessions().Get(pinned.sessionKey)
	dec, err = rt.Route(context.Background(), req)
	if err != nil {
		t.Fatalf("route: %v", err)
	}
	rt.CommitSessionPin(dec, "local/catchall")
	if after, ok := rt.Sessions().Get(pinned.sessionKey); !ok || after.TargetID != before.TargetID || after.ClassName != before.ClassName {
		t.Fatalf("session pin changed by a state-target turn: %+v -> %+v", before, after)
	}

	// The checks on a concrete target still apply, and failing one is final. The error
	// reaches the client, so it keeps its kind but never names the target.
	req.StateTarget = "cloud/big"
	req.RequestedModel = policyLabVM + ":local-only"
	_, err = rt.Route(context.Background(), req)
	if !errors.Is(err, ErrLocalOnlyViolation) || strings.Contains(err.Error(), "cloud") || strings.Contains(err.Error(), "big") {
		t.Fatalf("local-only with a non-local state target: %v", err)
	}
	req.RequestedModel = policyLabVM
	req.Dialect, req.RequireNativeDialect = "openai", true
	_, err = rt.Route(context.Background(), req)
	if !errors.Is(err, ErrDialectMismatch) || !strings.Contains(err.Error(), "no other target holds that state") ||
		strings.Contains(err.Error(), "cloud") || strings.Contains(err.Error(), "big") || strings.Contains(err.Error(), "anthropic") {
		t.Fatalf("state target that does not speak the dialect: %v", err)
	}
	req.Dialect, req.RequireNativeDialect = "", false

	// State never widens what a virtual model can reach: a target outside its routes
	// (another model of a provider it uses, or an unknown one) is ignored and the
	// request is routed as usual.
	for _, outside := range []string{"cloud/elsewhere", "gone/model"} {
		req.StateTarget = outside
		dec, err = rt.Route(context.Background(), req)
		if err != nil || dec.StateTarget != "" || len(dec.VirtualPath) == 0 {
			t.Fatalf("state target %q outside the virtual model: err=%v state_target=%q path=%v", outside, err, dec.StateTarget, dec.VirtualPath)
		}
	}

	// A request that names a concrete model is not redirected, and a state target that
	// is itself a virtual model is ignored.
	req = base
	req.RequestedModel = "local/mid-text-16k"
	req.StateTarget = "local/catchall"
	dec, err = rt.Route(context.Background(), req)
	if err != nil || dec.Candidates[0].CanonicalID != "local/mid-text-16k" || dec.StateTarget != "" {
		t.Fatalf("concrete model: err=%v candidates=%+v state_target=%q", err, dec.Candidates, dec.StateTarget)
	}
	req = base
	req.StateTarget = policyLabVM
	dec, err = rt.Route(context.Background(), req)
	if err != nil || dec.StateTarget != "" || len(dec.VirtualPath) == 0 {
		t.Fatalf("virtual state target: err=%v state_target=%q path=%v", err, dec.StateTarget, dec.VirtualPath)
	}
}

func TestVirtualModelRoutesTo(t *testing.T) {
	rt, _, _ := loadTestRouter(t, "configs/testdata/valid-full-dsl.yaml", nil)
	s := rt.Snapshot()
	for _, tc := range []struct {
		vm, target string
		want       bool
	}{
		{"virtual/fast", "vllm[iapetus]/qwen3.8-7b", true},          // primary
		{"virtual/fast", "openai/gpt-5-mini", true},                 // fallback
		{"virtual/fast", "llamacpp[yoshi]/qwen3.8-flash", true},     // local fallback
		{"virtual/fast", "anthropic/claude-opus-5-5", false},        // another model's target
		{"virtual/review", "openai/gpt-5-mini", false},              //
		{"virtual/code-sub", "anthropic/claude-sonnet-5-5", true},   // catch_all fallback
		{"virtual/code-sub", "anthropic/claude-opus-5-5", true},     // class fallback
		{"virtual/code-sub", "openai/gpt-5-nano", false},            // classifier only
		{"virtual/router-root", "anthropic/claude-opus-5-5", true},  // through nested virtual/code-sub
		{"virtual/router-root", "llamacpp[yoshi]/qwen3.8-vl", true}, // through team-ml/vision-router
		{"virtual/router-root", "openai/gpt-5-nano", false},
		{"virtual/router-root", "virtual/code-sub", false}, // a virtual model is not a state target
		{"virtual/router-root", "", false},
		{"virtual/unknown", "openai/gpt-5", false},
		{"openai/gpt-5", "openai/gpt-5", false},
	} {
		if got := s.virtualModelRoutesTo(tc.vm, tc.target); got != tc.want {
			t.Errorf("virtualModelRoutesTo(%q, %q) = %v, want %v", tc.vm, tc.target, got, tc.want)
		}
	}
}
