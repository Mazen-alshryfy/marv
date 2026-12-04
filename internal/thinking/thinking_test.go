package thinking

import (
	"reflect"
	"testing"
)

func TestRankAndIsValid(t *testing.T) {
	if got := Rank("High"); got != 4 {
		t.Fatalf(`Rank("High") = %d, want 4`, got)
	}
	if got := Rank("ultra"); got != -1 {
		t.Fatalf(`Rank("ultra") = %d, want -1`, got)
	}
	if !IsValid("none") || !IsValid(" xhigh ") || IsValid("ultra") || IsValid("") {
		t.Fatalf("IsValid wrong: none=%v xhigh=%v ultra=%v empty=%v",
			IsValid("none"), IsValid(" xhigh "), IsValid("ultra"), IsValid(""))
	}
}

func TestNormalize(t *testing.T) {
	got, err := Normalize([]string{"XHIGH", "low", " xhigh ", "medium"})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if want := []string{"low", "medium", "xhigh"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Normalize = %v, want %v", got, want)
	}
	if out, err := Normalize(nil); err != nil || out != nil {
		t.Fatalf("Normalize(nil) = %v, %v; want nil, nil", out, err)
	}
	if _, err := Normalize([]string{"low", "ultra"}); err == nil {
		t.Fatal("Normalize must reject unknown level names")
	}
}

func TestMapPolicy(t *testing.T) {
	cases := []struct {
		name      string
		requested string
		supported []string
		want      string
		changed   bool
	}{
		// The motivating case from issue #57: ties break upward.
		{"high on {medium,xhigh} goes up", "high", []string{"medium", "xhigh"}, "xhigh", true},
		{"even tie down-or-up goes up", "medium", []string{"low", "high"}, "high", true},
		// Undeclared-set defaults: {low,medium,high} preserves the old ladder.
		{"xhigh on defaults", "xhigh", []string{"low", "medium", "high"}, "high", true},
		{"max on defaults", "max", []string{"low", "medium", "high"}, "high", true},
		{"minimal on defaults", "minimal", []string{"low", "medium", "high"}, "low", true},
		{"high on defaults identity", "high", []string{"low", "medium", "high"}, "high", false},
		{"xhigh when declared", "xhigh", []string{"low", "medium", "high", "xhigh"}, "xhigh", false},
		{"max with xhigh declared", "max", []string{"low", "medium", "high", "xhigh"}, "xhigh", true},
		// none is neither a mapping target nor a source: asking for no thinking
		// is a request-level decision that mapping must never reverse.
		{"minimal never maps to none", "minimal", []string{"none", "medium"}, "medium", true},
		{"low with only none stays", "low", []string{"none"}, "low", false},
		{"none identity when declared", "none", []string{"none", "low"}, "none", false},
		{"none is never escalated into a level", "none", []string{"low", "medium", "high"}, "none", false},
		{"none stays none next to nearer levels", "NONE", []string{"low", "high"}, "NONE", false},
		// Passthrough cases: no change.
		{"empty supported", "high", nil, "high", false},
		{"unknown requested", "ultra", []string{"low", "high"}, "ultra", false},
		{"empty requested", "", []string{"low", "high"}, "", false},
		{"unknown requested nearest nothing", "ultra", nil, "ultra", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := Map(tc.requested, tc.supported)
			if got != tc.want || changed != tc.changed {
				t.Fatalf("Map(%q, %v) = %q, %v; want %q, %v", tc.requested, tc.supported, got, changed, tc.want, tc.changed)
			}
		})
	}
}
