package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mwpastore/marv/internal/config"
)

func TestParseTypeSafeModelsResponse(t *testing.T) {
	models, hasMore, _, err := parseTypeSafeModelsResponse([]byte(`{"models":[{"name":"jev-latest","description":"d","release_date":"2026-10-22T02:00:00+00:00"},{"name":""},{"name":"jev-preview"}]}`))
	if err != nil || hasMore || len(models) != 2 || models["jev-latest"] == nil || models["jev-preview"] == nil {
		t.Fatalf("got models=%v hasMore=%v err=%v", models, hasMore, err)
	}
	if models["jev-latest"].upstreamID != "jev-latest" || models["jev-latest"].capabilities != nil {
		t.Fatalf("unexpected entry %+v", models["jev-latest"])
	}
	if got, _, _, err := parseTypeSafeModelsResponse([]byte(`{"models":[]}`)); err != nil || len(got) != 0 {
		t.Fatalf("an empty list is valid, got %v %v", got, err)
	}
	// An OpenAI-shaped list is not a TypeSafe answer: report it, do not read it as empty.
	if _, _, _, err := parseTypeSafeModelsResponse([]byte(`{"data":[{"id":"gpt"}]}`)); err == nil {
		t.Fatal("expected an error for a body without a models array")
	}
	// And the OpenAI parser reads a TypeSafe list as empty, which is why the dialect matters.
	if got, _, _, err := parseModelsResponse([]byte(`{"models":[{"name":"jev-latest"}]}`)); err != nil || len(got) != 0 {
		t.Fatalf("got %v %v", got, err)
	}
}

// A provider declared typesafe whose server answers in OpenAI's shape is marked unhealthy
// with a reason, instead of looking healthy with no models.
func TestTypeSafeDiscoveryWrongShapeIsReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("expected the bearer key on discovery, got %q", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
	}))
	defer srv.Close()
	cfg, err := config.Load([]byte(`
version: 1
server:
  allow_anonymous: true
providers:
  ts:
    endpoint:
      dialects: [typesafe]
      base_url: `+srv.URL+`
    keys: ["k"]
`), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cat, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	cat.RefreshAll(context.Background())
	status, reason, _, _ := cat.ProviderHealth("ts")
	if status != StatusUnhealthy || !strings.Contains(reason, "models") {
		t.Fatalf("expected unhealthy with a reason naming the models array, got %v (%q)", status, reason)
	}
}
