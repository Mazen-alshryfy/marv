package dashboard

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mwpastore/marv/internal/config"
)

// The model view carries each capability's source, and the capability-gaps view
// lists table-filled attributes with the matched rule and its source URL.
func TestDashboardCapabilityProvenance(t *testing.T) {
	fx := setupDash(t, nil, testDashCfg())
	s := fx.dash.buildState()

	// claude-sonnet-5-5: discovered and passed through, with no config: every
	// value is the embedded table's.
	sonnet := findModel(t, s, "anthropic/claude-sonnet-5-5")
	src := sonnet.CapabilitySources["max_output_tokens"]
	if src.Kind != config.SourceEmbeddedTable || src.Rule != "claude-sonnet-5-5" ||
		src.URL != "https://platform.claude.com/docs/en/models/sonnet-5-5/overview" {
		t.Fatalf("sonnet max_output_tokens source = %+v", src)
	}
	gap := findGap(t, s, "anthropic/claude-sonnet-5-5")
	if gap == nil {
		t.Fatalf("a model with table-filled values must appear in capability gaps")
	}
	if len(gap.TableAttrs) != 6 || gap.TableAttrs[0].Name != "vision" || gap.TableAttrs[0].Rule != "claude-sonnet-5-5" || gap.TableAttrs[0].URL == "" {
		t.Fatalf("sonnet table attrs = %+v", gap.TableAttrs)
	}
	if len(gap.MissingAttrs) != 2 || gap.MissingAttrs[0].Name != "thinking_levels" || gap.MissingAttrs[1].Name != "max_input_tokens" {
		t.Fatalf("sonnet missing attrs = %+v", gap.MissingAttrs)
	}

	// claude-opus-5-5: per-model config sets everything, so no table values and no gap.
	opus := findModel(t, s, "anthropic/claude-opus-5-5")
	for _, f := range config.CapabilityFields {
		if opus.CapabilitySources[f].Kind != config.SourceModelConfig {
			t.Errorf("opus %s source = %+v, want model_config", f, opus.CapabilitySources[f])
		}
	}
	if findGap(t, s, "anthropic/claude-opus-5-5") != nil {
		t.Fatalf("opus has no unknown or table-filled values; it must not be a gap")
	}

	// vLLM with embedded_capabilities: false: discovery beats provider defaults.
	vllm := findModel(t, s, "vllm[iapetus]/qwen3.8-7b")
	if vllm.CapabilitySources["context_window"].Kind != config.SourceDiscovery ||
		vllm.CapabilitySources["max_output_tokens"].Kind != config.SourceProviderDefault {
		t.Fatalf("vllm sources = %+v", vllm.CapabilitySources)
	}

	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"capability_sources":{`) || !strings.Contains(string(raw), `"table_attrs":[`) {
		t.Fatalf("state JSON lacks capability_sources / table_attrs")
	}
}
