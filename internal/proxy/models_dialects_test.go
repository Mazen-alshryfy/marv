package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
)

type dialectModelsPage struct {
	Object string `json:"object"`
	Data   []struct {
		ID           string   `json:"id"`
		MarvDialects []string `json:"marv_dialects"`
	} `json:"data"`
	HasMore bool `json:"has_more"`
	Models  *[]struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		ReleaseDate string `json:"release_date"`
	} `json:"models"`
}

func (p dialectModelsPage) dataIDs() []string {
	out := []string{}
	for _, d := range p.Data {
		out = append(out, d.ID)
	}
	return out
}

func (p dialectModelsPage) modelNames() []string {
	out := []string{}
	if p.Models != nil {
		for _, m := range *p.Models {
			out = append(out, m.Name)
		}
	}
	return out
}

func newDialectModelsServer(t *testing.T, withTypeSafe bool) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"models":[{"name":"jev-latest","description":"Latest Jev","release_date":"2026-10-22T02:00:00+00:00"},{"name":"jev-preview","description":"Preview","release_date":"2026-10-14T20:14:00+00:00"},{"name":"jev-hidden","description":"h","release_date":"2026-01-01T00:00:00+00:00"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(ts.Close)
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(chat.Close)
	typeSafe := ""
	typeSafeVMs := ""
	if withTypeSafe {
		typeSafe = `
  ts:
    endpoint:
      dialects: [typesafe]
      base_url: ` + ts.URL + `
    keys: ["k"]
    discover: true
    passthrough: ["jev-latest", "jev-preview", "jev-alias"]
    aliases:
      - match: "jev-hidden"
        as: "jev-alias"
  home:
    local: true
    endpoint:
      dialects: [typesafe]
      base_url: ` + ts.URL + `
    passthrough: ["jev-latest"]
  down:
    endpoint:
      dialects: [typesafe]
      base_url: http://127.0.0.1:1
    keys: ["k"]
    passthrough: ["jev-latest"]`
		typeSafeVMs = `
      answers:
        type: simple
        route:
          target: ts/jev-latest
          local_fallback: home/jev-latest
      answers-or-chat:
        type: simple
        route:
          target: ts/jev-latest
          fallbacks:
            - target: chat/m
              weight: 100
      triage:
        type: simple
        dialects: [openai, anthropic, typesafe]
        route:
          target: chat/m`
	}
	srv, _ := newReviewTestServer(t, `
version: 2
providers:
  chat:
    endpoint:
      base_url: `+chat.URL+`
    keys: ["k"]
    passthrough: ["m"]`+typeSafe+`
virtual_keys:
  open:
    name: Open
    key: vk-open
  narrow:
    name: Narrow
    key: vk-narrow
    allowed_models: ["chat/*", "ts/jev-preview", "virtual/answers"]
virtual_providers:
  virtual:
    models:
      plain:
        type: simple
        route:
          target: chat/m`+typeSafeVMs+`
`)
	return srv.URL
}

func getDialectModels(t *testing.T, base, key, query string) dialectModelsPage {
	t.Helper()
	status, body := getJSON(t, base+"/v1/models"+query, http.Header{"Authorization": {"Bearer " + key}})
	if status != http.StatusOK {
		t.Fatalf("GET /v1/models%s: %d %s", query, status, body)
	}
	var p dialectModelsPage
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return p
}

// One response serves every kind of client. `data` (the OpenAI and Anthropic list) has
// the models a chat client can use. `models` (the TypeSafe list) has the models meant for
// POST /v1/systemone: those that serve nothing else, and virtual models that declare
// typesafe. Other chat models can be named there too, but are not listed twice.
func TestListModelsSplitsByDialect(t *testing.T) {
	base := newDialectModelsServer(t, true)
	p := getDialectModels(t, base, "vk-open", "")

	if got, want := p.dataIDs(), []string{"chat/m", "virtual/plain", "virtual/triage"}; !slices.Equal(got, want) {
		t.Fatalf("data = %v, want %v", got, want)
	}
	for _, d := range p.Data {
		if !slices.Equal(d.MarvDialects, []string{"openai", "anthropic", "typesafe"}) {
			t.Errorf("%s: marv_dialects = %v", d.ID, d.MarvDialects)
		}
	}
	wantModels := []string{
		"down/jev-latest",
		"home/jev-latest", "home/jev-latest:local-only",
		"ts/jev-alias", "ts/jev-latest", "ts/jev-preview",
		"virtual/answers", "virtual/answers-or-chat", "virtual/answers:local-only",
		"virtual/triage", // declares typesafe next to the chat dialects: in both lists
	}
	if got := p.modelNames(); !slices.Equal(got, wantModels) {
		t.Fatalf("models = %v, want %v", got, wantModels)
	}
	byName := map[string][2]string{}
	for _, m := range *p.Models {
		byName[m.Name] = [2]string{m.Description, m.ReleaseDate}
	}
	for name, want := range map[string][2]string{
		// What the upstream's own list says is relayed.
		"ts/jev-latest":              {"Latest Jev", "2026-10-22T02:00:00+00:00"},
		"home/jev-latest:local-only": {"Latest Jev", "2026-10-22T02:00:00+00:00"},
		// Not for a model behind an alias (its upstream identity is not shown), a model
		// whose provider could not be listed, or a virtual model: those get the epoch.
		"ts/jev-alias":    {"", modelCreatedRFC3339},
		"down/jev-latest": {"", modelCreatedRFC3339},
		"virtual/answers": {"", modelCreatedRFC3339},
	} {
		if byName[name] != want {
			t.Errorf("%s: description/release_date = %q, want %q", name, byName[name], want)
		}
	}

	// The key's allow-list and healthy_only apply to both lists.
	narrow := getDialectModels(t, base, "vk-narrow", "")
	if got, want := narrow.modelNames(), []string{"ts/jev-preview", "virtual/answers", "virtual/answers:local-only"}; !slices.Equal(got, want) {
		t.Fatalf("allow-listed models = %v, want %v", got, want)
	}
	if got, want := narrow.dataIDs(), []string{"chat/m"}; !slices.Equal(got, want) {
		t.Fatalf("allow-listed data = %v, want %v", got, want)
	}
	if healthy := getDialectModels(t, base, "vk-open", "?healthy_only=true").modelNames(); slices.Contains(healthy, "down/jev-latest") || !slices.Contains(healthy, "ts/jev-latest") {
		t.Fatalf("healthy_only models = %v", healthy)
	}

	// Pagination walks `data`; `models` has no pages, so every page carries all of it.
	page := getDialectModels(t, base, "vk-open", "?limit=1")
	if got := page.dataIDs(); !slices.Equal(got, []string{"chat/m"}) || !page.HasMore {
		t.Fatalf("page 1 data = %v has_more=%v", got, page.HasMore)
	}
	if got := page.modelNames(); !slices.Equal(got, wantModels) {
		t.Fatalf("page 1 models = %v", got)
	}
	page = getDialectModels(t, base, "vk-open", "?limit=1&after_id=chat/m")
	if got := page.dataIDs(); !slices.Equal(got, []string{"virtual/plain"}) || !page.HasMore {
		t.Fatalf("page 2 data = %v has_more=%v", got, page.HasMore)
	}
	page = getDialectModels(t, base, "vk-open", "?limit=1&after_id=virtual/plain")
	if got := page.dataIDs(); !slices.Equal(got, []string{"virtual/triage"}) || page.HasMore {
		t.Fatalf("page 3 data = %v has_more=%v (a TypeSafe model must not take a place in the pages)", got, page.HasMore)
	}

	// A single model is still looked up by ID, whatever its dialect, and says what it serves.
	for id, want := range map[string][]string{
		"ts/jev-latest":              {"typesafe"},
		"virtual/answers":            {"typesafe"},
		"virtual/answers:local-only": {"typesafe"},
		"virtual/answers-or-chat":    {"typesafe"},
		"virtual/plain":              {"openai", "anthropic", "typesafe"},
		"chat/m":                     {"openai", "anthropic", "typesafe"},
	} {
		status, body := getJSON(t, base+"/v1/models/"+id, http.Header{"Authorization": {"Bearer vk-open"}})
		var m struct {
			ID           string   `json:"id"`
			MarvDialects []string `json:"marv_dialects"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &m) != nil || m.ID != id || !reflect.DeepEqual(m.MarvDialects, want) {
			t.Errorf("GET /v1/models/%s: %d %s", id, status, body)
		}
	}
	if status, _ := getJSON(t, base+"/v1/models/ts/jev-latest", http.Header{"Authorization": {"Bearer vk-narrow"}}); status != http.StatusNotFound {
		t.Errorf("a model outside the allow-list must stay hidden, got %d", status)
	}
}

// With no TypeSafe model, `models` is an empty array, not absent: a TypeSafe client
// reads an empty list instead of failing on the shape.
func TestListModelsEmptyTypeSafeList(t *testing.T) {
	base := newDialectModelsServer(t, false)
	p := getDialectModels(t, base, "vk-open", "")
	if p.Models == nil || len(*p.Models) != 0 {
		t.Fatalf("models = %v, want an empty array", p.Models)
	}
	if got, want := p.dataIDs(), []string{"chat/m", "virtual/plain"}; !slices.Equal(got, want) {
		t.Fatalf("data = %v, want %v", got, want)
	}
}
