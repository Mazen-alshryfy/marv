package router

import (
	"context"
	"errors"
	"testing"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
)

// End to end through catalog.rebuildEntries and Route: the embedded capability
// table must not reject a request to a model it does not name (the regression a
// family wildcard such as `claude-opus-4*` caused), while a named model is held
// to its vendor-published limits.
func TestEmbeddedCapabilityTableRouting(t *testing.T) {
	rawYAML := `
version: 2
providers:
  cloud:
    endpoint:
      dialects: [anthropic]
      base_url: http://127.0.0.1:1
    keys: [sk-test]
    passthrough: [claude-opus-5-6, claude-haiku-4-5, claude-sonnet-4-6]
virtual_keys:
  tester:
    name: Tester
    key: vk-test
`
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	cat.RefreshAll(context.Background())
	rt, err := New(cfg, cat, &stubClassifier{})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	route := func(model string, caps catalog.RequestCapabilities) error {
		_, err := rt.Route(context.Background(), Request{VirtualKeySecret: "vk-test", RequestedModel: model, Capabilities: caps})
		return err
	}

	// Not in the table (a hypothetical future release): passes as it would
	// without the table, whatever its limits turn out to be.
	if err := route("cloud/claude-opus-5-6", catalog.RequestCapabilities{RequestedMaxOutput: 200000, EstimatedInputTokens: 900000}); err != nil {
		t.Fatalf("claude-opus-5-6 (not in table) rejected: %v", err)
	}
	// In the table at its documented 1M / 128k.
	if err := route("cloud/claude-sonnet-4-6", catalog.RequestCapabilities{RequestedMaxOutput: 64000, EstimatedInputTokens: 500000}); err != nil {
		t.Fatalf("claude-sonnet-4-6 500k request rejected: %v", err)
	}
	// In the table at 200k / 64k: an over-limit request is a capability mismatch.
	if err := route("cloud/claude-haiku-4-5", catalog.RequestCapabilities{RequestedMaxOutput: 100000}); !errors.Is(err, ErrCapabilityMismatch) {
		t.Fatalf("claude-haiku-4-5 100k max_tokens: want ErrCapabilityMismatch, got %v", err)
	}
}
