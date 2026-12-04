package router

import (
	"slices"
	"testing"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
)

// preferFirst returns a classifier that picks the first class in *wants that it
// is offered, and bails out when none is offered.
func preferFirst(wants *[]string) *stubClassifier {
	return &stubClassifier{fn: func(_ ResolvedTarget, _ bool, classes []config.ClassConfig) (string, error) {
		for _, w := range *wants {
			for _, c := range classes {
				if c.Name == w {
					return w, nil
				}
			}
		}
		return BailOutClass, nil
	}}
}

func prunedFor(dec *Decision, vm, class string) (string, bool) {
	for _, p := range dec.PrunedClasses {
		if p.VirtualModel == vm && p.Class == class {
			return p.Reason, true
		}
	}
	return "", false
}

// Regression: under high_water_mark, a turn served by the catch_all used to
// store a pin with no class, so the next (untriggered) turn reclassified with
// no floor and could land below the class the session had reached. The floor
// must survive the catch-all turn, by both routes to the catch-all, for as
// long as the session lives; recovery may go back up, never below.
func TestHighWaterMarkFloorSurvivesCatchAll(t *testing.T) {
	for _, tc := range []struct {
		name string
		// toCatchAll breaks the mid pin so the trigger turn ends on the catch-all.
		toCatchAll func(cat *catalog.Catalog)
		// recover makes a class at or above the floor eligible again; wantClass is then chosen.
		recover   func(cat *catalog.Catalog)
		wantClass string
		wantFirst string
	}{
		{
			// mid unhealthy, big still eligible: the classifier (which wants lite) bails out.
			name: "classifier bail-out",
			toCatchAll: func(cat *catalog.Catalog) {
				cat.SetModelHealthForTest("local/mid-text-16k", catalog.StatusUnhealthy, nil)
			},
			recover: func(cat *catalog.Catalog) {
				cat.SetModelHealthForTest("local/mid-text-16k", catalog.StatusHealthy, nil)
			},
			wantClass: "mid", wantFirst: "local/mid-text-16k",
		},
		{
			// mid and big unhealthy: nothing at or above the floor survives, so the
			// classifier is skipped.
			name: "nothing eligible",
			toCatchAll: func(cat *catalog.Catalog) {
				cat.SetModelHealthForTest("local/mid-text-16k", catalog.StatusUnhealthy, nil)
				cat.SetModelHealthForTest("cloud/big", catalog.StatusUnhealthy, nil)
			},
			recover: func(cat *catalog.Catalog) {
				cat.SetModelHealthForTest("cloud/big", catalog.StatusHealthy, nil)
			},
			wantClass: "big", wantFirst: "cloud/big",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wants := []string{"mid"}
			clf := preferFirst(&wants)
			rt, cat, key := newPolicyRouter(t, "high_water_mark", clf)
			req := Request{
				VirtualKeySecret: key,
				RequestedModel:   policyLabVM,
				SessionID:        "sess",
				Capabilities:     catalog.RequestCapabilities{EstimatedInputTokens: 500},
			}
			routeAndCommit(t, rt, req)

			// Trigger turn: lands on the catch-all; from here on the classifier prefers lite.
			wants = []string{"lite"}
			tc.toCatchAll(cat)
			dec := routeAndCommit(t, rt, req)
			if !dec.SessionEscalated || !dec.UsedCatchAll || dec.Candidates[0].CanonicalID != "local/catchall" {
				t.Fatalf("trigger turn: escalated=%v catchall=%v first=%s", dec.SessionEscalated, dec.UsedCatchAll, dec.Candidates[0].CanonicalID)
			}

			// Several later turns with no trigger: the floor still holds every time.
			for turn := 0; turn < 3; turn++ {
				clf.lastClasses = nil
				dec = routeAndCommit(t, rt, req)
				if dec.SessionEscalated {
					t.Fatalf("turn %d: unexpected escalation %q", turn, dec.EscalationReason)
				}
				if reason, _ := prunedFor(dec, policyLabVM, "lite"); reason != "high_water_mark" || slices.Contains(clf.lastClasses, "lite") {
					t.Fatalf("turn %d: lite must be below the floor: prune reason=%q offered=%v", turn, reason, clf.lastClasses)
				}
				if dec.Candidates[0].CanonicalID != "local/catchall" {
					t.Fatalf("turn %d: landed on %s, want the catch-all", turn, dec.Candidates[0].CanonicalID)
				}
			}

			// Recovery: a class at or above the floor is eligible again and the session
			// goes back up to it; lite is still never offered.
			tc.recover(cat)
			wants = []string{"lite", tc.wantClass}
			clf.lastClasses = nil
			dec = routeAndCommit(t, rt, req)
			if slices.Contains(clf.lastClasses, "lite") || dec.ClassifierChoice != tc.wantClass || dec.Candidates[0].CanonicalID != tc.wantFirst {
				t.Fatalf("recovery: offered=%v choice=%q first=%s, want %s on %s", clf.lastClasses, dec.ClassifierChoice, dec.Candidates[0].CanonicalID, tc.wantClass, tc.wantFirst)
			}
			calls := clf.called
			dec = routeAndCommit(t, rt, req)
			if !dec.SessionHit || clf.called != calls || dec.Candidates[0].CanonicalID != tc.wantFirst {
				t.Fatalf("after recovery: hit=%v classifier calls=%d first=%s, want sticky on %s", dec.SessionHit, clf.called-calls, dec.Candidates[0].CanonicalID, tc.wantFirst)
			}
		})
	}
}

// A session whose first turn lands on the catch-all has reached no class, so it
// has no floor: the next turn may classify into any class, as before.
func TestHighWaterMarkFirstTurnCatchAllHasNoFloor(t *testing.T) {
	wants := []string{}
	clf := preferFirst(&wants)
	rt, _, key := newPolicyRouter(t, "high_water_mark", clf)
	req := Request{
		VirtualKeySecret: key,
		RequestedModel:   policyLabVM,
		SessionID:        "sess",
		Capabilities:     catalog.RequestCapabilities{EstimatedInputTokens: 500},
	}
	dec := routeAndCommit(t, rt, req)
	if !dec.UsedCatchAll {
		t.Fatalf("turn 1 should bail out to the catch-all, got first=%s", dec.Candidates[0].CanonicalID)
	}
	if pin, _ := rt.Sessions().Get(dec.sessionKey); len(pin.Floors) != 0 {
		t.Fatalf("catch-all-only session should have no floor, got %v", pin.Floors)
	}

	wants = []string{"lite"}
	dec = routeAndCommit(t, rt, req)
	if _, pruned := prunedFor(dec, policyLabVM, "lite"); pruned || dec.ClassifierChoice != "lite" || dec.Candidates[0].CanonicalID != "local/lite-vision-64k" {
		t.Fatalf("turn 2: pruned=%+v choice=%q first=%s, want lite", dec.PrunedClasses, dec.ClassifierChoice, dec.Candidates[0].CanonicalID)
	}
}

// With nesting, one session holds a floor in each complex model it was
// classified in, and each model's floor applies only to that model: the outer
// floor still holds when the pin points into the inner model, and the outer
// floor's index is not applied to the inner model's classes.
func TestHighWaterMarkFloorPerNestedModel(t *testing.T) {
	const outer, inner = "virtual/nested-lab", "virtual/inner-lab"
	wants := []string{"outer-nested", "inner-small"}
	clf := preferFirst(&wants)
	rt, cat, key := newPolicyRouter(t, "high_water_mark", clf)
	req := Request{
		VirtualKeySecret: key,
		RequestedModel:   outer,
		SessionID:        "sess",
		Capabilities:     catalog.RequestCapabilities{EstimatedInputTokens: 500},
	}
	dec := routeAndCommit(t, rt, req)
	if dec.Candidates[0].CanonicalID != "local/mid-text-16k" {
		t.Fatalf("turn 1: first=%s, want outer-nested -> inner-small", dec.Candidates[0].CanonicalID)
	}
	pin, _ := rt.Sessions().Get(dec.sessionKey)
	if pin.Floors[outer] != "outer-nested" || pin.Floors[inner] != "inner-small" {
		t.Fatalf("floors after turn 1 = %v", pin.Floors)
	}

	// Trigger: the inner-small target goes unhealthy; the classifier now prefers the
	// smallest class everywhere.
	cat.SetModelHealthForTest("local/mid-text-16k", catalog.StatusUnhealthy, nil)
	wants = []string{"outer-small", "outer-nested", "inner-small", "inner-big"}
	dec = routeAndCommit(t, rt, req)
	if reason, _ := prunedFor(dec, outer, "outer-small"); reason != "high_water_mark" {
		t.Fatalf("outer floor not applied: outer-small prune reason=%q (pruned=%+v)", reason, dec.PrunedClasses)
	}
	if reason, _ := prunedFor(dec, inner, "inner-small"); reason == "high_water_mark" {
		t.Fatalf("outer floor leaked into the inner model: pruned=%+v", dec.PrunedClasses)
	}
	if dec.Candidates[0].CanonicalID != "cloud/big" {
		t.Fatalf("turn 2: first=%s, want outer-nested -> inner-big", dec.Candidates[0].CanonicalID)
	}
	pin, _ = rt.Sessions().Get(dec.sessionKey)
	if pin.Floors[outer] != "outer-nested" || pin.Floors[inner] != "inner-big" {
		t.Fatalf("floors after turn 2 = %v", pin.Floors)
	}
}
