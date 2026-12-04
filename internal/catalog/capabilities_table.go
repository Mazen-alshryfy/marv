package catalog

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"

	"github.com/gobwas/glob"
	"github.com/mwpastore/marv/internal/config"
	"go.yaml.in/yaml/v4"
)

//go:embed capabilities_table.yaml
var embeddedCapabilitiesYAML []byte

type embeddedCapRule struct {
	Match string `yaml:"match"`
	// Source cites where the values come from (vendor doc or model card).
	Source string `yaml:"source"`
	// Examples are IDs that must select this rule; the tests check that no
	// earlier rule shadows them.
	Examples     []string             `yaml:"examples"`
	Capabilities *config.Capabilities `yaml:"capabilities"`
	compiled     *glob.Pattern
}

var (
	embeddedCapsOnce  sync.Once
	embeddedCapsRules []embeddedCapRule
	embeddedCapsErr   error
)

func loadEmbeddedCapabilities() ([]embeddedCapRule, error) {
	embeddedCapsOnce.Do(func() {
		rules, err := parseEmbeddedCapabilities(embeddedCapabilitiesYAML)
		embeddedCapsRules, embeddedCapsErr = rules, err
	})
	return embeddedCapsRules, embeddedCapsErr
}

// parseEmbeddedCapabilities decodes the table strictly: an unknown key (such as a
// misspelled capability) or a rule without a match, source or capabilities is an
// error rather than a silently dropped field.
func parseEmbeddedCapabilities(data []byte) ([]embeddedCapRule, error) {
	var doc struct {
		Models []embeddedCapRule `yaml:"models"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse embedded capabilities table: %w", err)
	}
	if len(doc.Models) == 0 {
		return nil, errors.New("embedded capabilities table has no models")
	}
	for i := range doc.Models {
		pat := strings.ToLower(strings.TrimSpace(doc.Models[i].Match))
		if pat == "" {
			return nil, fmt.Errorf("embedded capabilities entry %d has empty match", i)
		}
		if doc.Models[i].Capabilities == nil {
			return nil, fmt.Errorf("embedded capabilities entry %q has no capabilities", pat)
		}
		if strings.TrimSpace(doc.Models[i].Source) == "" {
			return nil, fmt.Errorf("embedded capabilities entry %q has no source", pat)
		}
		// A thinking_levels typo in the table would otherwise ship silently into
		// translation for every model matching this rule; validate and normalize it
		// like a config override would be.
		if errs := config.ValidateCapabilityLevels(fmt.Sprintf("embedded capabilities entry %q", pat), doc.Models[i].Capabilities); len(errs) > 0 {
			return nil, errs[0]
		}
		g, err := glob.Compile(pat)
		if err != nil {
			return nil, fmt.Errorf("compile embedded capabilities glob %q: %w", pat, err)
		}
		doc.Models[i].Match = pat
		doc.Models[i].compiled = g
	}
	return doc.Models, nil
}

// openRouterRoutingTags are suffix tags appended by aggregators like OpenRouter that do
// not change the underlying model's capabilities. Tags that select a different variant
// (":thinking", ":extended") or different limits (":batch") are deliberately absent, so
// such IDs stay unmatched and fail open.
var openRouterRoutingTags = []string{
	":free",
	":beta",
	":nitro",
	":floor",
	":online",
	":exacto",
}

// LookupEmbeddedCapabilities looks up offline static capabilities for a well-known model ID
// without ever contacting external APIs (spec §2.1). Returns a fresh copy on match, or nil
// when the model is unknown so capability checks fail open.
func LookupEmbeddedCapabilities(modelID string) *config.Capabilities {
	caps, _ := lookupEmbeddedCapabilities(modelID)
	return caps
}

// lookupEmbeddedCapabilities is LookupEmbeddedCapabilities plus the provenance
// of the match: the rule's match pattern and its source URL.
func lookupEmbeddedCapabilities(modelID string) (*config.Capabilities, config.CapabilitySource) {
	rules, err := loadEmbeddedCapabilities()
	if err != nil || len(rules) == 0 {
		return nil, config.CapabilitySource{}
	}

	candidates := normalizeModelCandidates(modelID)
	if len(candidates) == 0 {
		return nil, config.CapabilitySource{}
	}

	if i := matchEmbeddedRule(rules, candidates); i >= 0 {
		// Return a fresh deep copy via Merge so callers can never mutate table state.
		return (*config.Capabilities)(nil).Merge(rules[i].Capabilities), config.CapabilitySource{
			Kind: config.SourceEmbeddedTable,
			Rule: rules[i].Match,
			URL:  strings.TrimSpace(rules[i].Source),
		}
	}
	return nil, config.CapabilitySource{}
}

// matchEmbeddedRule returns the index of the first rule matching any candidate, or -1.
func matchEmbeddedRule(rules []embeddedCapRule, candidates []string) int {
	for i, rule := range rules {
		for _, cand := range candidates {
			if rule.compiled.Match(cand) {
				return i
			}
		}
	}
	return -1
}

func normalizeModelCandidates(modelID string) []string {
	s := strings.ToLower(strings.TrimSpace(modelID))
	if s == "" {
		return nil
	}
	// Strip routing tags repeatedly so stacked tags (":free:online") are all removed.
	for stripped := true; stripped; {
		stripped = false
		for _, tag := range openRouterRoutingTags {
			if strings.HasSuffix(s, tag) {
				s = strings.TrimSuffix(s, tag)
				stripped = true
			}
		}
	}
	if s == "" {
		return nil
	}
	out := []string{s}
	// Strip HuggingFace / OpenRouter org prefix (e.g. "qwen/qwen2.5-coder-32b-instruct").
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 && idx+1 < len(s) {
		out = append(out, s[idx+1:])
	}
	// OpenRouter spells Claude versions with a dot ("claude-opus-4.5"); Anthropic
	// uses a dash ("claude-opus-4-5").
	for _, c := range out {
		if strings.HasPrefix(c, "claude-") {
			if d := claudeDottedVersion.ReplaceAllString(c, "$1-$2"); d != c {
				out = append(out, d)
			}
		}
	}
	return out
}

var claudeDottedVersion = regexp.MustCompile(`(\d)\.(\d)`)
