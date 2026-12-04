package router

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
)

// escalation-lab classes, smallest to largest: lite (0), mid (1), big (2). lite
// has vision and a 60k input budget; mid has neither, so any trigger on a mid
// pin leaves lite eligible unless the high-water-mark floor prunes it.
const policyLabVM = "virtual/escalation-lab"

// preferClass returns a classifier that picks want when it is offered and
// bails out otherwise, the way a real classifier only chooses among the
// surviving classes it was shown.
func preferClass(want *string) *stubClassifier {
	return &stubClassifier{fn: func(_ ResolvedTarget, _ bool, classes []config.ClassConfig) (string, error) {
		for _, c := range classes {
			if c.Name == *want {
				return *want, nil
			}
		}
		return BailOutClass, nil
	}}
}

func newPolicyRouter(t *testing.T, policy string, clf Classifier) (*Router, *catalog.Catalog, string) {
	t.Helper()
	rt, cat, cfg := loadTestRouter(t, "configs/testdata/valid-escalation-policy.yaml", clf)
	cfg.Sessions.Enabled = true
	cfg.Sessions.EscalationPolicy = policy
	if err := rt.SwapConfig(cfg); err != nil {
		t.Fatalf("swap config: %v", err)
	}
	return rt, cat, cfg.VirtualKeys["tester"].Key
}

func routeAndCommit(t *testing.T, rt *Router, req Request) *Decision {
	t.Helper()
	dec, err := rt.Route(context.Background(), req)
	if err != nil {
		t.Fatalf("route: %v", err)
	}
	rt.CommitSessionPin(dec, dec.Candidates[0].CanonicalID)
	return dec
}

// On an escalation trigger, high_water_mark prunes classes below the session's
// previous class, while reclassify_on_trigger offers every eligible class to the
// classifier, so the session can step down. Every trigger is detected by
// validateStickyPin and reaches the policy check in resolveComplex the same way;
// each kind is covered here so a trigger that skipped the check would show up.
func TestEscalationPolicyOnTrigger(t *testing.T) {
	triggers := []struct {
		name    string
		reason  string
		trigger func(rt *Router, cat *catalog.Catalog, req *Request)
	}{
		{"unhealthy pin", "target_unavailable_or_saturated", func(_ *Router, cat *catalog.Catalog, _ *Request) {
			cat.SetModelHealthForTest("local/mid-text-16k", catalog.StatusUnhealthy, nil)
		}},
		{"drained pin", "target_unavailable_or_saturated", func(rt *Router, _ *catalog.Catalog, _ *Request) {
			rt.Breaker().Drain("local/mid-text-16k", time.Minute, "maintenance")
		}},
		{"new modality", "capability_escalation:", func(_ *Router, _ *catalog.Catalog, req *Request) {
			req.Capabilities.HasImages = true
		}},
		{"context budget exceeded", "capability_escalation:", func(_ *Router, _ *catalog.Catalog, req *Request) {
			req.Capabilities.EstimatedInputTokens = 30000 // > mid's 14000, < lite's 60000
		}},
	}

	for _, tr := range triggers {
		// "" is a config built in code that never went through config.Load's defaults:
		// it must behave as the default, high_water_mark.
		for _, policy := range []string{"high_water_mark", "", "reclassify_on_trigger"} {
			name := policy
			if name == "" {
				name = "unset"
			}
			t.Run(tr.name+"/"+name, func(t *testing.T) {
				want := "mid"
				clf := preferClass(&want)
				rt, cat, key := newPolicyRouter(t, policy, clf)
				req := Request{
					VirtualKeySecret: key,
					RequestedModel:   policyLabVM,
					SessionID:        "sess",
					Capabilities:     catalog.RequestCapabilities{EstimatedInputTokens: 500},
				}
				if dec := routeAndCommit(t, rt, req); dec.ClassifierChoice != "mid" {
					t.Fatalf("turn 1 chose %q, want mid", dec.ClassifierChoice)
				}

				want = "lite"
				tr.trigger(rt, cat, &req)
				clf.lastClasses = nil
				dec, err := rt.Route(context.Background(), req)
				if err != nil {
					t.Fatalf("turn 2: %v", err)
				}
				if !dec.SessionEscalated || !strings.HasPrefix(dec.EscalationReason, tr.reason) {
					t.Fatalf("turn 2: escalated=%v reason=%q, want reason %q", dec.SessionEscalated, dec.EscalationReason, tr.reason)
				}
				offered := slices.Contains(clf.lastClasses, "lite")
				prunedByFloor := slices.ContainsFunc(dec.PrunedClasses, func(p PrunedClass) bool {
					return p.Class == "lite" && p.Reason == "high_water_mark"
				})

				switch policy {
				case "high_water_mark", "":
					if offered || !prunedByFloor {
						t.Fatalf("lite should be pruned by the floor: offered=%v pruned=%+v", offered, dec.PrunedClasses)
					}
					if !dec.UsedCatchAll || dec.Candidates[0].CanonicalID != "local/catchall" {
						t.Fatalf("want catch-all, got catchall=%v first=%s", dec.UsedCatchAll, dec.Candidates[0].CanonicalID)
					}
				case "reclassify_on_trigger":
					if !offered || prunedByFloor {
						t.Fatalf("lite should be offered with no floor: offered=%v pruned=%+v", offered, dec.PrunedClasses)
					}
					if dec.UsedCatchAll || dec.ClassifierChoice != "lite" || dec.Candidates[0].CanonicalID != "local/lite-vision-64k" {
						t.Fatalf("want step down to lite, got catchall=%v choice=%q first=%s",
							dec.UsedCatchAll, dec.ClassifierChoice, dec.Candidates[0].CanonicalID)
					}
				}
			})
		}
	}
}

// After reclassify_on_trigger steps a session down, the pin records the
// smaller class (name and declaration index), later turns without a trigger
// stay sticky without calling the classifier (even once the larger target
// recovers), and only a new trigger moves the session again.
func TestReclassifyOnTriggerStepDownThenSticky(t *testing.T) {
	want := "mid"
	clf := preferClass(&want)
	rt, cat, key := newPolicyRouter(t, "reclassify_on_trigger", clf)
	req := Request{
		VirtualKeySecret: key,
		RequestedModel:   policyLabVM,
		SessionID:        "sess",
		Capabilities:     catalog.RequestCapabilities{EstimatedInputTokens: 500},
	}
	routeAndCommit(t, rt, req)

	// Trigger: the mid pin goes unhealthy; the classifier now prefers lite.
	want = "lite"
	cat.SetModelHealthForTest("local/mid-text-16k", catalog.StatusUnhealthy, nil)
	dec := routeAndCommit(t, rt, req)
	if !dec.SessionEscalated || dec.Candidates[0].CanonicalID != "local/lite-vision-64k" {
		t.Fatalf("step down: escalated=%v first=%s", dec.SessionEscalated, dec.Candidates[0].CanonicalID)
	}
	pin, ok := rt.Sessions().Get(dec.sessionKey)
	if !ok || pin.TargetID != "local/lite-vision-64k" || pin.VirtualModelID != policyLabVM || pin.ClassName != "lite" || pin.ClassIndex != 0 {
		t.Fatalf("pin after step down = %+v (ok=%v), want lite/0 on local/lite-vision-64k", pin, ok)
	}

	// mid recovers and the classifier would pick it again; with no trigger the
	// session stays put and the classifier is not consulted.
	cat.SetModelHealthForTest("local/mid-text-16k", catalog.StatusHealthy, nil)
	want = "mid"
	calls := clf.called
	for turn := 0; turn < 3; turn++ {
		dec = routeAndCommit(t, rt, req)
		if !dec.SessionHit || dec.SessionEscalated || dec.Candidates[0].CanonicalID != "local/lite-vision-64k" {
			t.Fatalf("untriggered turn %d: hit=%v escalated=%v first=%s", turn, dec.SessionHit, dec.SessionEscalated, dec.Candidates[0].CanonicalID)
		}
	}
	if clf.called != calls {
		t.Fatalf("classifier called %d times on untriggered turns", clf.called-calls)
	}

	// A new trigger (prompt outgrows lite's 60k input budget) moves the session up.
	want = "big"
	req.Capabilities.EstimatedInputTokens = 70000
	dec = routeAndCommit(t, rt, req)
	if !dec.SessionEscalated || dec.ClassifierChoice != "big" || dec.Candidates[0].CanonicalID != "cloud/big" {
		t.Fatalf("re-escalation: escalated=%v choice=%q first=%s", dec.SessionEscalated, dec.ClassifierChoice, dec.Candidates[0].CanonicalID)
	}
	if pin, _ := rt.Sessions().Get(dec.sessionKey); pin.ClassName != "big" || pin.ClassIndex != 2 {
		t.Fatalf("pin after re-escalation = %+v, want big/2", pin)
	}
}
