package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

// newModelsTestServer starts a data-plane server over one local provider with
// three discovered models, one cloud provider with a healthy and an unhealthy
// passthrough model plus a route-only (unexposed) model, and two virtual
// models. Keys: vk-open (no allow-list), vk-virtual (virtual/* only) and
// vk-none (an allow-list that matches nothing).
func newModelsTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"alpha"},{"id":"bravo"},{"id":"charlie"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(localSrv.Close)
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"qwen/qwen4-max"},{"id":"qwen/route-only"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(cloudSrv.Close)

	rawYAML := `
version: 1
providers:
  "llamacpp[yoshi]":
    type: llamacpp
    dialect: openai
    local: true
    base_url: ` + localSrv.URL + `
    discover: true
    models:
      alpha:
        capabilities:
          max_input_tokens: 30000
          context_window: 32768
          max_output_tokens: 4096
  openrouter:
    type: openrouter
    dialect: openai
    local: false
    base_url: ` + cloudSrv.URL + `
    keys: ["or-secret"]
    passthrough:
      - "qwen/qwen4-max"
      - "qwen/not-listed-model"
    models:
      "qwen/qwen4-max":
        capabilities:
          context_window: 131072
virtual_keys:
  open:
    name: Open
    key: vk-open
  virtual-only:
    name: Virtual only
    key: vk-virtual
    allowed_models: ["virtual/*"]
  none:
    name: None
    key: vk-none
    allowed_models: ["nothing/*"]
virtual_providers:
  virtual:
    models:
      medium:
        type: simple
        route:
          target: llamacpp[yoshi]/alpha
          fallbacks:
            - target: openrouter/qwen/route-only
              weight: 100
      large:
        type: simple
        route:
          target: openrouter/qwen/qwen4-max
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
	rt, err := router.New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	srv := New(rt, cat, telemetry.New(cfg.Telemetry, nil))
	dataSrv := httptest.NewServer(srv.DataHandler())
	t.Cleanup(dataSrv.Close)
	return dataSrv
}

// The full, unfiltered list vk-open must see, in order.
var allModelIDs = []string{
	"llamacpp[yoshi]/alpha",
	"llamacpp[yoshi]/bravo",
	"llamacpp[yoshi]/charlie",
	"openrouter/qwen/not-listed-model",
	"openrouter/qwen/qwen4-max",
	"virtual/large",
	"virtual/medium",
}

type modelsPage struct {
	Object  string            `json:"object"`
	Data    []json.RawMessage `json:"data"`
	HasMore *bool             `json:"has_more"`
	FirstID *string           `json:"first_id"`
	LastID  *string           `json:"last_id"`
	raw     map[string]json.RawMessage
}

func (p modelsPage) ids(t *testing.T) []string {
	t.Helper()
	out := []string{}
	for _, d := range p.Data {
		var m struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(d, &m); err != nil {
			t.Fatalf("decode model: %v", err)
		}
		out = append(out, m.ID)
	}
	return out
}

func getJSON(t *testing.T, rawURL string, header http.Header) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatalf("new request %q: %v", rawURL, err)
	}
	req.Header = header
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %q: %v", rawURL, err)
	}
	defer resp.Body.Close()
	var buf json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&buf); err != nil {
		t.Fatalf("decode %q: %v", rawURL, err)
	}
	return resp.StatusCode, buf
}

func bearer(key string) http.Header {
	return http.Header{"Authorization": []string{"Bearer " + key}}
}

func listModels(t *testing.T, base, key, query string) modelsPage {
	t.Helper()
	u := base + "/v1/models"
	if query != "" {
		u += "?" + query
	}
	code, body := getJSON(t, u, bearer(key))
	if code != http.StatusOK {
		t.Fatalf("GET %s: status %d body %s", u, code, body)
	}
	var p modelsPage
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if err := json.Unmarshal(body, &p.raw); err != nil {
		t.Fatalf("decode page keys: %v", err)
	}
	return p
}

func assertPage(t *testing.T, label string, p modelsPage, wantIDs []string, wantHasMore bool) {
	t.Helper()
	if got := p.ids(t); !(len(got) == 0 && len(wantIDs) == 0) && !reflect.DeepEqual(got, wantIDs) {
		t.Errorf("%s: ids = %v, want %v", label, got, wantIDs)
	}
	if p.HasMore == nil || *p.HasMore != wantHasMore {
		t.Errorf("%s: has_more = %s, want %v", label, p.raw["has_more"], wantHasMore)
	}
	for _, k := range []string{"first_id", "last_id", "has_more"} {
		if _, ok := p.raw[k]; !ok {
			t.Errorf("%s: top-level %q missing", label, k)
		}
	}
	if len(wantIDs) == 0 {
		if string(p.raw["data"]) != "[]" {
			t.Errorf("%s: data = %s, want []", label, p.raw["data"])
		}
		if string(p.raw["first_id"]) != "null" || string(p.raw["last_id"]) != "null" {
			t.Errorf("%s: first_id/last_id = %s/%s, want null/null", label, p.raw["first_id"], p.raw["last_id"])
		}
		return
	}
	if p.FirstID == nil || *p.FirstID != wantIDs[0] {
		t.Errorf("%s: first_id = %s, want %q", label, p.raw["first_id"], wantIDs[0])
	}
	if p.LastID == nil || *p.LastID != wantIDs[len(wantIDs)-1] {
		t.Errorf("%s: last_id = %s, want %q", label, p.raw["last_id"], wantIDs[len(wantIDs)-1])
	}
}

// Expected Anthropic token limits as raw JSON, per model. alpha sets all
// three limits (max_input_tokens wins over context_window), qwen4-max only
// context_window (the fallback for max_input_tokens), virtual/medium and
// virtual/large inherit from their targets, the rest nothing.
var wantTokenLimits = map[string][2]string{
	"llamacpp[yoshi]/alpha":            {"30000", "4096"},
	"llamacpp[yoshi]/bravo":            {"null", "null"},
	"openrouter/qwen/qwen4-max":        {"131072", "null"},
	"openrouter/qwen/not-listed-model": {"null", "null"},
	"virtual/large":                    {"131072", "null"},
	"virtual/medium":                   {"30000", "4096"},
}

// assertAnthropicNullables checks the ModelInfo keys that are always present
// but nullable.
func assertAnthropicNullables(t *testing.T, id string, model []byte) {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(model, &m); err != nil {
		t.Fatalf("%s: decode: %v", id, err)
	}
	for _, k := range []string{"capabilities", "deprecated_at", "retires_at", "line"} {
		if v, ok := m[k]; !ok || string(v) != "null" {
			t.Errorf("%s: %s = %q (present %v), want null", id, k, v, ok)
		}
	}
	want := wantTokenLimits[id]
	for i, k := range []string{"max_input_tokens", "max_tokens"} {
		if v, ok := m[k]; !ok || string(v) != want[i] {
			t.Errorf("%s: %s = %q (present %v), want %s", id, k, v, ok, want[i])
		}
	}
}

func TestListModelsSupersetEnvelope(t *testing.T) {
	base := newModelsTestServer(t).URL

	p := listModels(t, base, "vk-open", "")
	if p.Object != "list" {
		t.Errorf("object = %q, want list", p.Object)
	}
	// The unexposed route-only target must never be listed.
	assertPage(t, "full list", p, allModelIDs, false)

	byID := map[string]map[string]any{}
	for _, d := range p.Data {
		var m map[string]any
		if err := json.Unmarshal(d, &m); err != nil {
			t.Fatalf("decode model: %v", err)
		}
		byID[m["id"].(string)] = m
		if _, ok := wantTokenLimits[m["id"].(string)]; ok {
			assertAnthropicNullables(t, m["id"].(string), d)
		}
	}
	for id := range wantTokenLimits {
		if _, ok := byID[id]; !ok {
			t.Errorf("%s: missing from list", id)
		}
	}
	wantOwner := map[string]string{
		"llamacpp[yoshi]/alpha":            "llamacpp[yoshi]",
		"openrouter/qwen/not-listed-model": "openrouter",
		"virtual/medium":                   "virtual",
	}
	for id, owner := range wantOwner {
		m := byID[id]
		// OpenAI fields, unchanged apart from the new created.
		if m["object"] != "model" || m["owned_by"] != owner {
			t.Errorf("%s: object/owned_by = %v/%v, want model/%s", id, m["object"], m["owned_by"], owner)
		}
		if c, ok := m["created"].(float64); !ok || c != 0 {
			t.Errorf("%s: created = %#v, want number 0", id, m["created"])
		}
		// Anthropic fields.
		if m["type"] != "model" || m["display_name"] != id || m["lifecycle"] != "active" {
			t.Errorf("%s: type/display_name/lifecycle = %v/%v/%v", id, m["type"], m["display_name"], m["lifecycle"])
		}
		ca, ok := m["created_at"].(string)
		if !ok {
			t.Fatalf("%s: created_at = %#v, want string", id, m["created_at"])
		}
		if ts, err := time.Parse(time.RFC3339, ca); err != nil || !ts.Equal(time.Unix(0, 0)) {
			t.Errorf("%s: created_at = %q (err %v), want RFC 3339 Unix epoch", id, ca, err)
		}
		// marv annotations.
		if _, ok := m["marv_status"].(string); !ok {
			t.Errorf("%s: marv_status = %#v, want string", id, m["marv_status"])
		}
		if _, ok := m["marv_local"].(bool); !ok {
			t.Errorf("%s: marv_local = %#v, want bool", id, m["marv_local"])
		}
	}
	if m := byID["llamacpp[yoshi]/alpha"]; m["marv_local"] != true || m["marv_virtual"] != false {
		t.Errorf("alpha: marv_local/marv_virtual = %v/%v", m["marv_local"], m["marv_virtual"])
	}
	if m := byID["virtual/medium"]; m["marv_virtual"] != true {
		t.Errorf("virtual/medium: marv_virtual = %v", m["marv_virtual"])
	}
	if m := byID["openrouter/qwen/not-listed-model"]; m["marv_status"] != "unhealthy" {
		t.Errorf("not-listed-model: marv_status = %v, want unhealthy", m["marv_status"])
	}

	// An Anthropic-style request (x-api-key + anthropic-version) gets the same body.
	_, openAIBody := getJSON(t, base+"/v1/models", bearer("vk-open"))
	_, anthropicBody := getJSON(t, base+"/v1/models", http.Header{
		"X-Api-Key":         []string{"vk-open"},
		"Anthropic-Version": []string{"2023-06-01"},
	})
	if string(openAIBody) != string(anthropicBody) {
		t.Errorf("bodies differ by dialect:\n%s\n%s", openAIBody, anthropicBody)
	}
}

func TestListModelsFiltersApplyBeforePagination(t *testing.T) {
	base := newModelsTestServer(t).URL

	assertPage(t, "allow-list matches nothing", listModels(t, base, "vk-none", ""), nil, false)
	assertPage(t, "allow-list virtual/*", listModels(t, base, "vk-virtual", ""),
		[]string{"virtual/large", "virtual/medium"}, false)
	assertPage(t, "allow-list virtual/* limit=1", listModels(t, base, "vk-virtual", "limit=1"),
		[]string{"virtual/large"}, true)
	assertPage(t, "allow-list virtual/* after_id", listModels(t, base, "vk-virtual", "limit=1&after_id=virtual/large"),
		[]string{"virtual/medium"}, false)

	healthy := []string{
		"llamacpp[yoshi]/alpha",
		"llamacpp[yoshi]/bravo",
		"llamacpp[yoshi]/charlie",
		"openrouter/qwen/qwen4-max",
		"virtual/large",
		"virtual/medium",
	}
	assertPage(t, "healthy_only", listModels(t, base, "vk-open", "healthy_only=true"), healthy, false)
	// Filtering after pagination would return the unhealthy model's slot short
	// and report has_more=true.
	assertPage(t, "healthy_only limit=4", listModels(t, base, "vk-open", "healthy_only=true&limit=4"),
		healthy[:4], true)
	assertPage(t, "healthy_only limit=6", listModels(t, base, "vk-open", "healthy_only=true&limit=6"),
		healthy, false)
}

func TestListModelsPagination(t *testing.T) {
	base := newModelsTestServer(t).URL
	all := allModelIDs
	q := func(kv ...string) string {
		v := url.Values{}
		for i := 0; i < len(kv); i += 2 {
			v.Set(kv[i], kv[i+1])
		}
		return v.Encode()
	}

	assertPage(t, "limit=2", listModels(t, base, "vk-open", q("limit", "2")), all[:2], true)
	assertPage(t, "limit=7", listModels(t, base, "vk-open", q("limit", "7")), all, false)
	assertPage(t, "limit=1000", listModels(t, base, "vk-open", q("limit", "1000")), all, false)

	// Walk forward the way the Anthropic SDK does: after_id = last_id until has_more is false.
	var walked []string
	query := q("limit", "3")
	for i := 0; ; i++ {
		if i > len(all) {
			t.Fatalf("forward walk did not terminate")
		}
		p := listModels(t, base, "vk-open", query)
		walked = append(walked, p.ids(t)...)
		if !*p.HasMore {
			break
		}
		query = q("limit", "3", "after_id", *p.LastID)
	}
	if !reflect.DeepEqual(walked, all) {
		t.Errorf("forward walk = %v, want %v", walked, all)
	}

	// Walk backward: before_id = first_id until has_more is false.
	var back []string
	query = q("limit", "3", "before_id", "zzz")
	for i := 0; ; i++ {
		if i > len(all) {
			t.Fatalf("backward walk did not terminate")
		}
		p := listModels(t, base, "vk-open", query)
		back = append(p.ids(t), back...)
		if !*p.HasMore {
			break
		}
		query = q("limit", "3", "before_id", *p.FirstID)
	}
	if !reflect.DeepEqual(back, all) {
		t.Errorf("backward walk = %v, want %v", back, all)
	}

	assertPage(t, "after_id mid", listModels(t, base, "vk-open", q("after_id", all[2])), all[3:], false)
	assertPage(t, "after_id mid limit", listModels(t, base, "vk-open", q("after_id", all[2], "limit", "2")), all[3:5], true)
	assertPage(t, "before_id mid", listModels(t, base, "vk-open", q("before_id", all[4])), all[:4], false)
	assertPage(t, "before_id mid limit", listModels(t, base, "vk-open", q("before_id", all[4], "limit", "2")), all[2:4], true)
	assertPage(t, "after_id last", listModels(t, base, "vk-open", q("after_id", all[len(all)-1])), nil, false)
	assertPage(t, "before_id first", listModels(t, base, "vk-open", q("before_id", all[0])), nil, false)

	// Unknown cursors resume at the position the ID would occupy.
	between := "llamacpp[yoshi]/bravo-gone" // sorts between bravo and charlie
	if !sort.StringsAreSorted([]string{all[1], between, all[2]}) {
		t.Fatalf("test cursor %q does not sort between %q and %q", between, all[1], all[2])
	}
	assertPage(t, "unknown after_id", listModels(t, base, "vk-open", q("after_id", between, "limit", "2")), all[2:4], true)
	assertPage(t, "unknown before_id", listModels(t, base, "vk-open", q("before_id", between)), all[:2], false)
	assertPage(t, "after_id past end", listModels(t, base, "vk-open", q("after_id", "zzz")), nil, false)

	for _, bad := range []string{
		q("limit", "0"),
		q("limit", "1001"),
		q("limit", "-1"),
		q("limit", "two"),
		q("after_id", all[0], "before_id", all[3]),
	} {
		code, body := getJSON(t, base+"/v1/models?"+bad, bearer("vk-open"))
		if code != http.StatusBadRequest {
			t.Errorf("?%s: status %d body %s, want 400", bad, code, body)
		}
	}
}

func TestGetModel(t *testing.T) {
	base := newModelsTestServer(t).URL

	for _, tc := range []struct {
		path, key string
		wantCode  int
		wantID    string
	}{
		{"/v1/models/llamacpp[yoshi]/alpha", "vk-open", http.StatusOK, "llamacpp[yoshi]/alpha"},
		{"/v1/models/" + url.PathEscape("llamacpp[yoshi]/alpha"), "vk-open", http.StatusOK, "llamacpp[yoshi]/alpha"},
		{"/v1/models/openrouter/qwen/not-listed-model", "vk-open", http.StatusOK, "openrouter/qwen/not-listed-model"},
		{"/v1/models/openrouter/qwen/qwen4-max", "vk-open", http.StatusOK, "openrouter/qwen/qwen4-max"},
		{"/v1/models/virtual/medium", "vk-virtual", http.StatusOK, "virtual/medium"},
		// Not on the key's allow-list: same 404 as a model that does not exist.
		{"/v1/models/llamacpp[yoshi]/alpha", "vk-virtual", http.StatusNotFound, ""},
		// Tracked as a route target but not exposed.
		{"/v1/models/openrouter/qwen/route-only", "vk-open", http.StatusNotFound, ""},
		{"/v1/models/no/such-model", "vk-open", http.StatusNotFound, ""},
		{"/v1/models/llamacpp[yoshi]/alpha", "vk-wrong", http.StatusUnauthorized, ""},
	} {
		code, body := getJSON(t, base+tc.path, bearer(tc.key))
		if code != tc.wantCode {
			t.Errorf("%s as %s: status %d body %s, want %d", tc.path, tc.key, code, body, tc.wantCode)
			continue
		}
		if tc.wantID == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if m["id"] != tc.wantID || m["object"] != "model" || m["type"] != "model" || m["display_name"] != tc.wantID {
			t.Errorf("%s: body %s", tc.path, body)
		}
		assertAnthropicNullables(t, tc.wantID, body)
	}
}

func TestListAndGetVirtualModelCapabilities(t *testing.T) {
	vllmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"small-model","max_model_len":65536},{"id":"large-model","max_model_len":262144},{"id":"opaque"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(vllmSrv.Close)

	rawYAML := `
version: 1
providers:
  local:
    type: vllm
    dialect: openai
    local: true
    base_url: ` + vllmSrv.URL + `
    discover: true
    embedded_capabilities: false
    models:
      small-model:
        capabilities:
          max_output_tokens: 8192
      large-model:
        capabilities:
          max_output_tokens: 32768
virtual_keys:
  virtual-only:
    name: Virtual only
    key: vk-virtual
    allowed_models: ["virtual/*"]
virtual_providers:
  virtual:
    models:
      coder:
        type: complex
        capabilities_from: large
        classifier: { target: local/opaque }
        catch_all: { target: local/small-model }
        classes:
          - name: small
            signals: ["short"]
            examples: ["hi"]
            route: { target: local/small-model }
          - name: large
            signals: ["deep"]
            examples: ["design"]
            route: { target: local/large-model }
      coder_default:
        type: complex
        classifier: { target: local/opaque }
        catch_all: { target: local/large-model }
        classes:
          - name: small
            signals: ["short"]
            examples: ["hi"]
            route: { target: local/small-model }
          - name: large
            signals: ["deep"]
            examples: ["design"]
            route: { target: local/large-model }
      coder_manual:
        type: complex
        capabilities:
          context_window: 100000
          max_output_tokens: 16384
        classifier: { target: local/opaque }
        catch_all: { target: local/large-model }
        classes:
          - name: small
            signals: ["short"]
            examples: ["hi"]
            route: { target: local/small-model }
          - name: large
            signals: ["deep"]
            examples: ["design"]
            route: { target: local/large-model }
      coder_override:
        type: complex
        capabilities_from: large
        capabilities:
          context_window: 131072
        classifier: { target: local/opaque }
        catch_all: { target: local/small-model }
        classes:
          - name: small
            signals: ["short"]
            examples: ["hi"]
            route: { target: local/small-model }
          - name: large
            signals: ["deep"]
            examples: ["design"]
            route: { target: local/large-model }
      opaque_vm:
        type: simple
        route: { target: local/opaque }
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
	rt, err := router.New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	srv := New(rt, cat, telemetry.New(cfg.Telemetry, nil))
	dataSrv := httptest.NewServer(srv.DataHandler())
	t.Cleanup(dataSrv.Close)

	check := func(id string, body []byte, wantIn, wantOut string, wantHasCaps bool) {
		t.Helper()
		var m map[string]json.RawMessage
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatalf("%s: decode: %v", id, err)
		}
		if got := string(m["max_input_tokens"]); got != wantIn {
			t.Errorf("%s: max_input_tokens = %s, want %s", id, got, wantIn)
		}
		if got := string(m["max_tokens"]); got != wantOut {
			t.Errorf("%s: max_tokens = %s, want %s", id, got, wantOut)
		}
		_, hasCaps := m["marv_capabilities"]
		if hasCaps != wantHasCaps {
			t.Errorf("%s: marv_capabilities present=%v, want %v (body=%s)", id, hasCaps, wantHasCaps, body)
		}
		// Never leak operator-only provenance or backing target IDs to /v1/models clients.
		for _, forbidden := range []string{"capabilities_from", "marv_capabilities_from", "capability_sources"} {
			if _, leaked := m[forbidden]; leaked {
				t.Errorf("%s: leaked operator field %q in /v1/models response", id, forbidden)
			}
		}
	}

	// Verify both GET /v1/models and GET /v1/models/{id}.
	p := listModels(t, dataSrv.URL, "vk-virtual", "")
	byID := make(map[string]json.RawMessage, len(p.Data))
	for _, raw := range p.Data {
		var hdr struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &hdr)
		byID[hdr.ID] = raw
	}

	expectations := []struct {
		id          string
		wantIn      string
		wantOut     string
		wantHasCaps bool
	}{
		{"virtual/coder", "262144", "32768", true},
		{"virtual/coder_default", "null", "null", false},
		{"virtual/coder_manual", "100000", "16384", true},
		{"virtual/coder_override", "131072", "32768", true},
		{"virtual/opaque_vm", "null", "null", false},
	}
	for _, exp := range expectations {
		if raw, ok := byID[exp.id]; !ok {
			t.Fatalf("missing %s from GET /v1/models", exp.id)
		} else {
			check(exp.id+" (list)", raw, exp.wantIn, exp.wantOut, exp.wantHasCaps)
		}
		code, body := getJSON(t, dataSrv.URL+"/v1/models/"+exp.id, bearer("vk-virtual"))
		if code != http.StatusOK {
			t.Fatalf("GET /v1/models/%s: status %d body %s", exp.id, code, body)
		}
		check(exp.id+" (get)", body, exp.wantIn, exp.wantOut, exp.wantHasCaps)
	}
}

func TestListModelsAnnotatesServingTierVariants(t *testing.T) {
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[
				{"id":"google/gemini-2.5-pro"},
				{"id":"google/gemini-2.5-pro:free"}
			]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(cloudSrv.Close)

	rawYAML := `
version: 1
providers:
  aggregator:
    type: openai-compatible
    dialect: openai
    local: false
    base_url: ` + cloudSrv.URL + `
    keys: ["agg-secret"]
    passthrough:
      - "*-2.5-pro"
virtual_keys:
  open:
    name: Open
    key: vk-open
  variants-only:
    name: Variants only
    key: vk-variants
    allowed_models: ["aggregator/*:free"]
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
	rt, err := router.New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	srv := New(rt, cat, telemetry.New(cfg.Telemetry, nil))
	dataSrv := httptest.NewServer(srv.DataHandler())
	t.Cleanup(dataSrv.Close)

	listModels := func(key string) []map[string]any {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, dataSrv.URL+"/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/models: status %d", resp.StatusCode)
		}
		var page struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
			t.Fatal(err)
		}
		return page.Data
	}

	// Unrestricted key: the variant (exposed by inheriting its glob-named base's
	// exposure — "*-2.5-pro" matches the base, NOT the ":free" sibling) carries
	// marv_variant_of; the base's JSON omits the key entirely (omitempty).
	baseID := "aggregator/google/gemini-2.5-pro"
	variantID := baseID + ":free"
	byID := map[string]map[string]any{}
	for _, m := range listModels("vk-open") {
		byID[m["id"].(string)] = m
	}
	if _, ok := byID[baseID]; !ok {
		t.Fatalf("missing base in listing: %v", byID)
	}
	variant, ok := byID[variantID]
	if !ok {
		t.Fatalf("variant missing from listing (exposure inheritance not applied?): %v", byID)
	}
	if got := variant["marv_variant_of"]; got != baseID {
		t.Fatalf("variant marv_variant_of = %v, want %q", got, baseID)
	}
	if _, present := byID[baseID]["marv_variant_of"]; present {
		t.Fatalf("base must omit marv_variant_of, got %v", byID[baseID]["marv_variant_of"])
	}

	// GET /v1/models/{id}: colon IDs resolve raw and percent-encoded ...
	getModel := func(key, path string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, dataSrv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	for _, p := range []string{"/v1/models/" + variantID, "/v1/models/aggregator/google/gemini-2.5-pro%3Afree"} {
		if code := getModel("vk-open", p); code != http.StatusOK {
			t.Fatalf("GET %s: status %d, want 200", p, code)
		}
	}

	// A key allowed only ":free" variants sees the variant but NO link to the
	// base it may not itself see, and the base 404s for it on both endpoints.
	variantByKey := listModels("vk-variants")
	if len(variantByKey) != 1 || variantByKey[0]["id"] != variantID {
		t.Fatalf("restricted key should see only the variant, got %v", variantByKey)
	}
	if _, present := variantByKey[0]["marv_variant_of"]; present {
		t.Fatalf("marv_variant_of must be suppressed when the key cannot see the base, got %v", variantByKey[0]["marv_variant_of"])
	}
	if code := getModel("vk-variants", "/v1/models/"+baseID); code != http.StatusNotFound {
		t.Fatalf("restricted key GET base: status %d, want 404", code)
	}
	if code := getModel("vk-variants", "/v1/models/"+variantID); code != http.StatusOK {
		t.Fatalf("restricted key GET variant: status %d, want 200", code)
	}
}
