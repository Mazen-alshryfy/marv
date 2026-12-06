package catalog

import (
	"bytes"
	"encoding/json"
	"math"
	"slices"

	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/thinking"
)

// Vendor model-list metadata discovered from /v1/models-family endpoints
// (issue #34). Hosted vendors publish per-model limits and capability flags on
// their own model lists; marv reads them at discovery time instead of relying
// on the embedded table alone. Discovered values rank above the table in
// resolveCaps, so a vendor row can only ever be overridden here, never the
// reverse.
//
// Hardening rules for everything below: this parser runs for every openai- and
// anthropic-dialect upstream, so OPTIONAL vendor metadata may never fail
// discovery. Each optional field is kept raw (or under a never-failing number
// type) and decoded independently — a malformed field is ignored, never a
// whole envelope, and never a sibling field. And map-only semantics hold: a
// value is mapped when positively stated; anything else stays nil (unknown,
// fail-open).

// capabilitySupport is Anthropic's wrapper object around each boolean support
// flag ("keys are always present for all known capabilities" per the Models
// API reference). Supported is a pointer: an object present WITHOUT a verdict
// ({} or {"supported":null}) states nothing and must not become a known false
// that rejects traffic.
type capabilitySupport struct {
	Supported *bool `json:"supported"`
}

// lenientInt decodes an optionally published JSON number without ever failing
// the enclosing decode: integral values in (0, MaxInt32] (including exponent
// notation like 1e6) come through as n, while strings, nulls, objects,
// non-integral floats and anything beyond MaxInt32 leave zero, which callers
// treat as "not stated". The upper bound is not cosmetic: no token limit
// reaches 2^31, and casting an out-of-range float to int is
// implementation-defined, so the bound makes "never produces garbage" true by
// construction on every platform.
type lenientInt int

func (l *lenientInt) UnmarshalJSON(data []byte) error {
	var f float64
	if err := json.Unmarshal(data, &f); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) &&
		f > 0 && f <= math.MaxInt32 && f == math.Trunc(f) {
		*l = lenientInt(f)
	} else {
		*l = 0
	}
	return nil
}

// tryDecodeLenient decodes raw JSON into v, tolerating absence, an explicit
// JSON null (which unmarshals into structs as a successful no-op, and would
// otherwise read as "stated") and any shape mismatch by leaving v untouched
// and returning false.
func tryDecodeLenient(raw []byte, v any) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	return json.Unmarshal(trimmed, v) == nil
}

// anthropicModelCapabilitiesWire mirrors the subset of Anthropic's
// ModelCapabilities object marv maps (issue #34): image_input,
// structured_outputs, effort and thinking. Members stay raw so one malformed
// sub-object cannot sink its siblings. The API states more (batch, citations,
// code_execution, context_management, pdf_input, server_tools); nothing else
// lines up with current Capabilities fields.
type anthropicModelCapabilitiesWire struct {
	ImageInput        json.RawMessage `json:"image_input"`
	StructuredOutputs json.RawMessage `json:"structured_outputs"`
	Effort            json.RawMessage `json:"effort"`
	Thinking          json.RawMessage `json:"thinking"`
}

// anthropicEffortStates mirrors the effort (reasoning_effort) capability: an
// overall support gate over per-level flags. There is no "minimal" on
// Anthropic's scale.
type anthropicEffortStates struct {
	Supported *bool              `json:"supported"`
	Low       *capabilitySupport `json:"low"`
	Medium    *capabilitySupport `json:"medium"`
	High      *capabilitySupport `json:"high"`
	XHigh     *capabilitySupport `json:"xhigh"`
	Max       *capabilitySupport `json:"max"`
}

// anthropicThinkingStates mirrors the thinking capability: an overall support
// gate plus the thinking type configurations the model accepts. Every member
// stays raw and is decoded on its own, so a foreign value under one of them
// degrades only what that member states.
type anthropicThinkingStates struct {
	Supported json.RawMessage `json:"supported"`
	Types     json.RawMessage `json:"types"`
}

type anthropicThinkingTypes struct {
	Adaptive json.RawMessage `json:"adaptive"`
	Enabled  json.RawMessage `json:"enabled"`
}

// supported returns the overall gate, or nil when it is absent or not a bool.
func (t anthropicThinkingStates) supported() *bool {
	var v bool
	if !tryDecodeLenient(t.Supported, &v) {
		return nil
	}
	return &v
}

// form maps the stated thinking types onto Capabilities.ThinkingForm, or ""
// when the answer is not fully stated. The overall gate comes first, as it
// does for effort: thinking stated unsupported is "none" whatever the types
// say. Otherwise adaptive wins when the model accepts it (a model that
// accepts both has the manual budget deprecated); "manual" and "none" need
// adaptive stated false, and "none" needs enabled stated false too, so a
// missing or malformed member never turns thinking off.
func (t anthropicThinkingStates) form() string {
	if s := t.supported(); s != nil && !*s {
		return config.ThinkingFormNone
	}
	var types anthropicThinkingTypes
	if !tryDecodeLenient(t.Types, &types) {
		return ""
	}
	var adaptive, enabled capabilitySupport
	if !tryDecodeLenient(types.Adaptive, &adaptive) || adaptive.Supported == nil {
		return ""
	}
	if *adaptive.Supported {
		return config.ThinkingFormAdaptive
	}
	if !tryDecodeLenient(types.Enabled, &enabled) || enabled.Supported == nil {
		return ""
	}
	if *enabled.Supported {
		return config.ThinkingFormManual
	}
	return config.ThinkingFormNone
}

// canonicalThinkingLevels filters candidate level names down to the canonical
// scale, emitted in scale order. "none" is dropped even when upstream lists
// it: asking for no thinking stays an explicit request-level decision, so a
// discovered set must never carry it (spec §Thinking Levels).
func canonicalThinkingLevels(candidates []string) []string {
	if len(candidates) == 0 {
		return nil
	}
	allowed := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		allowed[c] = true
	}
	var out []string
	for _, level := range thinking.Scale {
		if level != "none" && allowed[level] {
			out = append(out, level)
		}
	}
	return out
}

// modelListEntry is one entry of a /v1/models-shaped list. Optional vendor
// fields carry the union of the shapes marv understands so the body is decoded
// ONCE and each entry is interpreted by whichever fields it actually carries —
// no global shape sniffing, no misrouting when two upstreams add overlapping
// key names, and a foreign value under any of these keys degrades that field
// only. max_model_len keeps its original strictly typed decode (pre-existing
// behaviour, unchanged).
type modelListEntry struct {
	ID          string `json:"id"`
	MaxModelLen int    `json:"max_model_len"` // vLLM field

	// Anthropic Models API (all optional).
	MaxInputTokens json.RawMessage `json:"max_input_tokens"`
	MaxTokens      json.RawMessage `json:"max_tokens"`
	Capabilities   json.RawMessage `json:"capabilities"`

	// OpenRouter model list (all optional).
	ContextLength       lenientInt      `json:"context_length"`
	Architecture        json.RawMessage `json:"architecture"`
	TopProvider         json.RawMessage `json:"top_provider"`
	SupportedParameters json.RawMessage `json:"supported_parameters"`
	Reasoning           json.RawMessage `json:"reasoning"`
}

// openRouterArchitecture carries the input-modality enumeration marv maps.
type openRouterArchitecture struct {
	InputModalities []string `json:"input_modalities"`
}

// openRouterReasoning is the reasoning object OpenRouter attaches to models:
// support flags plus the effort levels it accepts.
type openRouterReasoning struct {
	SupportedEfforts []string `json:"supported_efforts"`
}

// vendorEntryCaps maps one list entry's stated vendor metadata into
// capabilities, leaving every field nil unless positively stated.
//
// The window and input maximum always come from exactly ONE stated source,
// resolved in a fixed precedence that governs all three of them —
// max_model_len > Anthropic max_input_tokens > OpenRouter context_length
// (first stated wins; the pair is set together or not at all, and an
// unusable higher-ranked value falls through rather than blocking the next)
// — so one entry never mixes two sources into one limit pair. On hosts
// without max_model_len a bare context_length often means the TRAINED context
// rather than the served window, which is why the more specific figures win.
// The bullets below describe each source's mapping once it has won that
// resolution; the output cap (max_tokens) is its own concept and maps
// independently of the window source.
//
//   - vLLM max_model_len -> ContextWindow + MaxInputTokens (a local server's
//     served window IS its input maximum);
//   - Anthropic max_input_tokens -> ContextWindow + MaxInputTokens (the API
//     defines it as the maximum input context window size); Anthropic
//     max_tokens -> MaxOutputTokens. That is the synchronous Messages limit;
//     the Batch API publishes a different output limit and marv does not proxy
//     batches (issue #34 note);
//   - Anthropic capabilities.image_input / structured_outputs / thinking
//     .supported -> Vision / StructuredOutputs / Reasoning; capabilities.effort
//     per-level flags (gated on effort.supported) -> ThinkingLevels;
//     capabilities.thinking.types.adaptive / .enabled -> ThinkingForm (see
//     anthropicThinkingStates.form);
//   - OpenRouter top-level context_length -> ContextWindow ONLY.
//     top_provider.max_completion_tokens is deliberately NOT mapped: it
//     describes a single endpoint whose fan-out marv does not see, and 124 of
//     474 live entries carry a value synthesized as exactly 0.9 x the window —
//     turning that into a hard reject would fail traffic that one of the other
//     endpoints could serve (PR #72 review). Mapping the window from
//     top_provider too would mix sources; the top-level figure is the
//     model-wide advertised one.
//   - OpenRouter architecture.input_modalities containing "image" -> Vision,
//     and false when enumerated without image (that enumeration is exhaustive
//     for inputs, unlike supported_parameters).
//   - OpenRouter supported_parameters: tools / structured_outputs /
//     reasoning|reasoning_effort|include_reasoning -> the matching flag true;
//     a reasoning OBJECT present also implies Reasoning (single source: either
//     signal states reasoning support). Presence-only throughout — absence
//     stays unknown because an under-reported parameter must not reject
//     traffic; the table or config may still state a false the list omits.
//   - OpenRouter reasoning.supported_efforts -> ThinkingLevels via the
//     canonical scale.
//
// Tools for Anthropic remain unmapped: the Models API states no tools
// capability, so it stays unknown here and comes from the embedded table or
// config.
func vendorEntryCaps(item modelListEntry) *config.Capabilities {
	caps := &config.Capabilities{}
	stated := false

	// Window + input maximum: exactly one stated source, fixed precedence
	// (PR #72 review): a local server's served window (max_model_len) outranks
	// Anthropic's stated input window, which outranks a generic
	// context_length — on hosts without max_model_len a bare context_length
	// often means the TRAINED context rather than the served window.
	switch {
	case item.MaxModelLen > 0:
		n := item.MaxModelLen
		caps.ContextWindow = &n
		caps.MaxInputTokens = &n
		stated = true
	default:
		var maxIn lenientInt
		var anthropicInOK bool
		if tryDecodeLenient(item.MaxInputTokens, &maxIn) && maxIn > 0 {
			anthropicInOK = true
		}
		if anthropicInOK {
			n := int(maxIn)
			caps.ContextWindow = &n
			caps.MaxInputTokens = &n
			stated = true
		} else if item.ContextLength > 0 {
			n := int(item.ContextLength)
			caps.ContextWindow = &n
			stated = true
		}
	}
	// Output cap is its own concept and maps independently of the window
	// source.
	var maxOut lenientInt
	if tryDecodeLenient(item.MaxTokens, &maxOut) && maxOut > 0 {
		n := int(maxOut)
		caps.MaxOutputTokens = &n
		stated = true
	}

	if len(item.Capabilities) > 0 {
		var wire anthropicModelCapabilitiesWire
		if tryDecodeLenient(item.Capabilities, &wire) {
			var img capabilitySupport
			if tryDecodeLenient(wire.ImageInput, &img) && img.Supported != nil {
				v := *img.Supported
				caps.Vision = &v
				stated = true
			}
			var so capabilitySupport
			if tryDecodeLenient(wire.StructuredOutputs, &so) && so.Supported != nil {
				v := *so.Supported
				caps.StructuredOutputs = &v
				stated = true
			}
			var th anthropicThinkingStates
			if tryDecodeLenient(wire.Thinking, &th) {
				if v := th.supported(); v != nil {
					caps.Reasoning = v
					stated = true
				}
				if form := th.form(); form != "" {
					caps.ThinkingForm = form
					stated = true
				}
			}
			var effort anthropicEffortStates
			if tryDecodeLenient(wire.Effort, &effort) && effort.Supported != nil && *effort.Supported {
				var candidates []string
				for _, lvl := range []struct {
					name string
					src  *capabilitySupport
				}{
					{"low", effort.Low},
					{"medium", effort.Medium},
					{"high", effort.High},
					{"xhigh", effort.XHigh},
					{"max", effort.Max},
				} {
					if lvl.src != nil && lvl.src.Supported != nil && *lvl.src.Supported {
						candidates = append(candidates, lvl.name)
					}
				}
				if levels := canonicalThinkingLevels(candidates); len(levels) > 0 {
					caps.ThinkingLevels = levels
					stated = true
				}
			}
		}
	}

	// top_provider is deliberately unread: its max_completion_tokens is
	// endpoint-scoped and often synthesized, and reading its context_length
	// would mix sources with the model-wide figure above (see doc comment).
	if len(item.Architecture) > 0 {
		var arch openRouterArchitecture
		if tryDecodeLenient(item.Architecture, &arch) && len(arch.InputModalities) > 0 {
			vision := slices.Contains(arch.InputModalities, "image")
			caps.Vision = &vision
			stated = true
		}
	}
	if len(item.SupportedParameters) > 0 {
		var params []string
		if tryDecodeLenient(item.SupportedParameters, &params) {
			if slices.Contains(params, "tools") {
				v := true
				caps.Tools = &v
				stated = true
			}
			if slices.Contains(params, "structured_outputs") {
				v := true
				caps.StructuredOutputs = &v
				stated = true
			}
			if slices.Contains(params, "reasoning") ||
				slices.Contains(params, "reasoning_effort") ||
				slices.Contains(params, "include_reasoning") {
				v := true
				caps.Reasoning = &v
				stated = true
			}
		}
	}
	// The reasoning object alone does NOT assert support (mere presence is not
	// a positive statement — {"mandatory":false} or {"supported":false} would
	// flip it optimistic against a table/config false). Only the one
	// genuinely positive sub-statement implies it: a non-empty
	// supported_efforts, which is also exactly the case where levels would
	// otherwise be set with reasoning unknown.
	if len(item.Reasoning) > 0 {
		var reasoning openRouterReasoning
		if tryDecodeLenient(item.Reasoning, &reasoning) {
			if levels := canonicalThinkingLevels(reasoning.SupportedEfforts); len(levels) > 0 {
				if caps.Reasoning == nil {
					v := true
					caps.Reasoning = &v
				}
				caps.ThinkingLevels = levels
				stated = true
			}
		}
	}

	if !stated {
		return nil
	}
	return caps
}
