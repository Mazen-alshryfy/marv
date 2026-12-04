package catalog

import (
	_ "embed"
	"fmt"
	"strings"
	"sync"

	"github.com/gobwas/glob"
	"github.com/mwpastore/marv/internal/config"
	"go.yaml.in/yaml/v3"
)

//go:embed capabilities_table.yaml
var embeddedCapabilitiesYAML []byte

type embeddedCapRule struct {
	Match        string               `yaml:"match"`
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
		var doc struct {
			Models []embeddedCapRule `yaml:"models"`
		}
		if err := yaml.Unmarshal(embeddedCapabilitiesYAML, &doc); err != nil {
			embeddedCapsErr = fmt.Errorf("parse embedded capabilities table: %w", err)
			return
		}
		for i := range doc.Models {
			pat := strings.ToLower(strings.TrimSpace(doc.Models[i].Match))
			if pat == "" {
				embeddedCapsErr = fmt.Errorf("embedded capabilities entry %d has empty match", i)
				return
			}
			g, err := glob.Compile(pat)
			if err != nil {
				embeddedCapsErr = fmt.Errorf("compile embedded capabilities glob %q: %w", pat, err)
				return
			}
			doc.Models[i].Match = pat
			doc.Models[i].compiled = g
		}
		embeddedCapsRules = doc.Models
	})
	return embeddedCapsRules, embeddedCapsErr
}

// openRouterRoutingTags are suffix tags appended by aggregators like OpenRouter that do
// not change the underlying model identity.
var openRouterRoutingTags = []string{
	":free",
	":beta",
	":nitro",
	":floor",
	":online",
	":exacto",
	":extended",
	":thinking",
}

// LookupEmbeddedCapabilities looks up offline static capabilities for a well-known model ID
// without ever contacting external APIs (spec §2.1). Returns a fresh copy on match, or nil
// when the model is unknown so capability checks fail open.
func LookupEmbeddedCapabilities(modelID string) *config.Capabilities {
	rules, err := loadEmbeddedCapabilities()
	if err != nil || len(rules) == 0 {
		return nil
	}

	candidates := normalizeModelCandidates(modelID)
	if len(candidates) == 0 {
		return nil
	}

	for _, rule := range rules {
		for _, cand := range candidates {
			if rule.compiled.Match(cand) {
				// Return a fresh deep copy via Merge so callers can never mutate table state.
				return (*config.Capabilities)(nil).Merge(rule.Capabilities)
			}
		}
	}
	return nil
}

func normalizeModelCandidates(modelID string) []string {
	s := strings.ToLower(strings.TrimSpace(modelID))
	if s == "" {
		return nil
	}
	for _, tag := range openRouterRoutingTags {
		if strings.HasSuffix(s, tag) {
			s = strings.TrimSuffix(s, tag)
			break
		}
	}
	if s == "" {
		return nil
	}
	out := []string{s}
	// Strip HuggingFace / OpenRouter org prefix (e.g. "qwen/qwen2.5-coder-32b-instruct").
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 && idx+1 < len(s) {
		base := s[idx+1:]
		if base != "" {
			out = append(out, base)
		}
	}
	return out
}
