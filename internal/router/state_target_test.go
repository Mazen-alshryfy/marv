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

	// The checks on a concrete target still apply, and failing one is final.
	req.StateTarget = "cloud/big"
	req.RequestedModel = policyLabVM + ":local-only"
	if _, err := rt.Route(context.Background(), req); !errors.Is(err, ErrLocalOnlyViolation) || !strings.Contains(err.Error(), "cloud/big") {
		t.Fatalf("local-only with a non-local state target: %v", err)
	}
	req.RequestedModel = policyLabVM
	req.Dialect, req.RequireNativeDialect = "openai", true
	if _, err := rt.Route(context.Background(), req); !errors.Is(err, ErrDialectMismatch) || !strings.Contains(err.Error(), "cannot be served by another target") {
		t.Fatalf("state target that does not speak the dialect: %v", err)
	}
	req.Dialect, req.RequireNativeDialect = "", false
	req.StateTarget = "gone/model"
	if _, err := rt.Route(context.Background(), req); !errors.Is(err, ErrModelNotFound) {
		t.Fatalf("state target whose provider is gone: %v", err)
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
