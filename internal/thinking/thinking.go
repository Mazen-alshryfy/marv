// Package thinking defines marv's canonical thinking-level scale and the
// mismatch policy used when a client requests a level the target model does
// not support.
//
// The canonical scale (ascending) is:
//
//	none < minimal < low < medium < high < xhigh < max
//
// A model's supported set is recorded in config.Capabilities.ThinkingLevels
// and sourced like every other capability: embedded table, provider defaults,
// discovery, per-model override. Level names are as the upstream accepts them
// on the wire it speaks, so the same model reached through two providers with
// different dialects may declare different sets.
package thinking

import (
	"fmt"
	"strings"
)

// Scale lists the canonical levels in ascending order.
var Scale = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

var ranks = func() map[string]int {
	m := make(map[string]int, len(Scale))
	for i, l := range Scale {
		m[l] = i
	}
	return m
}()

// Rank returns the position of level on the canonical scale (-1 if unknown).
func Rank(level string) int {
	if r, ok := ranks[normalize(level)]; ok {
		return r
	}
	return -1
}

// IsValid reports whether level names a canonical thinking level.
func IsValid(level string) bool {
	_, ok := ranks[normalize(level)]
	return ok
}

func normalize(level string) string {
	return strings.ToLower(strings.TrimSpace(level))
}

// Normalize validates a declared level set: every entry must name a canonical
// level, duplicates and surrounding whitespace are collapsed, and the result
// is sorted ascending on the scale. An empty or nil input normalizes to nil.
func Normalize(levels []string) ([]string, error) {
	if len(levels) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(levels))
	ranked := make([]string, 0, len(levels))
	for _, l := range levels {
		n := normalize(l)
		if _, ok := ranks[n]; !ok {
			return nil, fmt.Errorf("unknown thinking level %q (valid: %s)", strings.TrimSpace(l), strings.Join(Scale, ", "))
		}
		if !seen[n] {
			seen[n] = true
			ranked = append(ranked, n)
		}
	}
	sortByRank(ranked)
	return ranked, nil
}

func sortByRank(levels []string) {
	for i := 1; i < len(levels); i++ {
		for j := i; j > 0 && ranks[levels[j]] < ranks[levels[j-1]]; j-- {
			levels[j], levels[j-1] = levels[j-1], levels[j]
		}
	}
}

// Map applies marv's mismatch policy: a requested level the model does not
// support is mapped to the nearest supported level on the canonical scale,
// ties broken upward — a user who asks for high on a model supporting
// {medium, xhigh} probably wants xhigh, not medium (owner decision, 2026-12-05).
//
// "none" is never a mapping target: omitting thinking is a request-level
// decision, not a downgrade between thinking levels.
//
// It returns requested unchanged with changed=false when supported is empty,
// requested is empty or not a canonical level (an unknown effort string is
// the caller's problem to drop or forward), or requested is already supported.
func Map(requested string, supported []string) (effective string, changed bool) {
	r := normalize(requested)
	rr, ok := ranks[r]
	// An explicit "none" asks for no thinking: omitting thinking is a request-level
	// decision, so it is never mapped either way — not into an active level here,
	// and (above the loop) no supported level ever targets it.
	if !ok || r == "none" || len(supported) == 0 {
		return requested, false
	}
	for _, s := range supported {
		if normalize(s) == r {
			return r, false
		}
	}
	best, bestDist := "", -1
	for _, s := range supported {
		s = normalize(s)
		sr, ok := ranks[s]
		if !ok || s == "none" {
			continue
		}
		dist := sr - rr
		if dist < 0 {
			dist = -dist
		}
		if bestDist < 0 || dist < bestDist || (dist == bestDist && sr > ranks[best]) {
			best, bestDist = s, dist
		}
	}
	if best == "" {
		return requested, false
	}
	return best, true
}
