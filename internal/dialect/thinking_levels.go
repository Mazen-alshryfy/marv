package dialect

import (
	"github.com/mwpastore/marv/internal/thinking"
)

// Per-direction fallback level sets used when the target model declares no
// thinking_levels. They preserve marv's pre-table behavior:
//
//   - Anthropic adaptive thinking (output_config.effort) is only guaranteed
//     low/medium/high; not every adaptive-thinking model accepts xhigh, so
//     xhigh is not in the default set.
//   - OpenAI's reasoning_effort accepts low/medium/high everywhere. A provider
//     whose upstream accepts wider levels (e.g. an aggregator serving xhigh)
//     declares them per-model, and the mapping uses them.
var (
	defaultAdaptiveThinkingLevels = []string{"low", "medium", "high"}
	defaultOpenAIReasoningLevels  = []string{"low", "medium", "high"}
)

// mapThinkingLevel maps a requested thinking level onto the target model's
// supported set (per-model declaration when present, fallback otherwise)
// using marv's mismatch policy: nearest supported level, ties broken upward.
// When the level changes, opts.OnThinkingAdjustment (if set) is notified so
// the mapping is observable in the decision record / debug log.
func mapThinkingLevel(opts *RequestOptions, requested string, fallback []string) string {
	if requested == "" {
		return ""
	}
	levels := opts.ThinkingLevels
	if len(levels) == 0 {
		levels = fallback
	}
	mapped, changed := thinking.Map(requested, levels)
	if changed && opts.OnThinkingAdjustment != nil {
		opts.OnThinkingAdjustment(requested, mapped)
	}
	return mapped
}
