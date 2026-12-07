package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/control"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

// TestDashboardStateJSONContract pins two wire-format invariants the UI relies on:
//  1. Every array field in StateView marshals as `[]`, never `null`, even on a
//     minimal healthy cluster with no rules, keys, gaps, drains, breakers, or overrides.
//  2. Zero OpenUntil / ExpiresAt timestamps are omitted (never "0001-01-01T00:00:00Z"),
//     while non-zero timestamps are serialized normally.
func TestDashboardStateJSONContract(t *testing.T) {
	srv := fakeProvider(t, `{"data":[{"id":"m1"}]}`)
	boolTrue := true
	ctxWin := 32768
	maxIn := 16384
	maxOut := 4096
	fullCaps := &config.Capabilities{
		Vision:            &boolTrue,
		Tools:             &boolTrue,
		StructuredOutputs: &boolTrue,
		Reasoning:         &boolTrue,
		ContextWindow:     &ctxWin,
		MaxInputTokens:    &maxIn,
		MaxOutputTokens:   &maxOut,
	}
	cfg := &config.Config{
		Version: 2,
		Server: config.ServerConfig{
			Listen: ":8080", MaxNestingDepth: 3, ResponseModelMode: "requested",
			AllowAnonymous: true,
			Timeouts:       config.TimeoutConfig{HealthCheck: config.Duration{Duration: 2 * time.Second}},
		},
		Providers: map[string]*config.ProviderConfig{
			"local": {
				Endpoint: config.ProviderEndpoint{Engine: config.EngineLlamaCpp, Dialects: []string{"openai"}, BaseURL: srv.URL},
				Local:    true, Discover: true,
				DefaultCapabilities: fullCaps,
			},
		},
		VirtualProviders: map[string]*config.VirtualProvider{
			"virtual": {
				Models: map[string]*config.VirtualModel{
					"fast": {
						Type:  "simple",
						Route: &config.RouteSpec{Target: "local/m1"},
					},
				},
			},
		},
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatalf("validate minimal config: %v", err)
	}
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	cat.RefreshAll(context.Background())
	rt, err := router.New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("router: %v", err)
	}
	tel := telemetry.New(cfg.Telemetry, nil)
	mgr, err := control.NewManager(cfg, rt, cat, tel)
	if err != nil {
		t.Fatalf("control: %v", err)
	}
	dash, err := New(testDashCfg(), cat, rt, tel, mgr, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("dashboard: %v", err)
	}

	// 1. Minimal healthy cluster: zero JSON null values anywhere.
	healthyState := dash.buildState()
	if healthyState.Overview.MarvVersion == "" {
		t.Fatalf("expected non-empty default overview.marv_version")
	}
	healthyRaw, err := json.Marshal(healthyState)
	if err != nil {
		t.Fatalf("marshal healthy state: %v", err)
	}
	assertNoJSONNulls(t, healthyRaw)
	dash.SetBuildVersion("v0.2.0")
	if got := dash.buildState().Overview.MarvVersion; got != "v0.2.0" {
		t.Fatalf("after SetBuildVersion: got %q, want v0.2.0", got)
	}

	// 2. Closed breaker, indefinite drain, permanent override: zero timestamps omitted.
	tok, ok, _, _ := rt.Breaker().AcquireTokenWithRetryAfter("local/m1", "local", cfg.Providers["local"])
	if !ok {
		t.Fatalf("expected breaker token acquire to succeed")
	}
	rt.Breaker().ReleaseWithToken(tok, "local/m1", "local", cfg.Providers["local"], 0, 0, router.OutcomeSuccess, "")
	if _, _, err := mgr.Drain(context.Background(), control.DrainRequest{
		Target: "local", Reason: "indefinite maint",
	}, "test", ""); err != nil {
		t.Fatalf("indefinite drain: %v", err)
	}
	st1 := mgr.State()
	if _, err := mgr.UpdateRoute(context.Background(), control.UpdateRouteRequest{
		VirtualModel: "virtual/fast", Target: "local/m1", ExpectedVersion: st1.Version,
	}, "test", ""); err != nil {
		t.Fatalf("permanent override: %v", err)
	}
	zeroTSRaw, err := json.Marshal(dash.buildState())
	if err != nil {
		t.Fatalf("marshal zero-ts state: %v", err)
	}
	if strings.Contains(string(zeroTSRaw), "0001-01-01") {
		t.Fatalf("zero time.Time leaked into StateView JSON: %s", zeroTSRaw)
	}
	var zeroDoc struct {
		Health struct {
			Breakers  []map[string]any `json:"breakers"`
			Drains    []map[string]any `json:"drains"`
			Overrides []map[string]any `json:"overrides"`
		} `json:"health"`
	}
	if err := json.Unmarshal(zeroTSRaw, &zeroDoc); err != nil {
		t.Fatalf("unmarshal zero-ts state: %v", err)
	}
	for _, b := range zeroDoc.Health.Breakers {
		if _, has := b["open_until"]; has {
			t.Fatalf("closed breaker must omit open_until, got %v", b)
		}
	}
	if len(zeroDoc.Health.Drains) != 1 {
		t.Fatalf("expected 1 drain, got %d", len(zeroDoc.Health.Drains))
	}
	if _, has := zeroDoc.Health.Drains[0]["expires_at"]; has {
		t.Fatalf("indefinite drain must omit expires_at, got %v", zeroDoc.Health.Drains[0])
	}
	if len(zeroDoc.Health.Overrides) != 1 {
		t.Fatalf("expected 1 override, got %d", len(zeroDoc.Health.Overrides))
	}
	if _, has := zeroDoc.Health.Overrides[0]["expires_at"]; has {
		t.Fatalf("permanent override must omit expires_at, got %v", zeroDoc.Health.Overrides[0])
	}

	// 3. Timed drain & timed override: non-zero timestamps serialized.
	if _, _, err := mgr.Drain(context.Background(), control.DrainRequest{
		Target: "local/m1", Reason: "timed maint", TTL: 30 * time.Minute,
	}, "test", ""); err != nil {
		t.Fatalf("timed drain: %v", err)
	}
	st2 := mgr.State()
	if _, err := mgr.UpdateRoute(context.Background(), control.UpdateRouteRequest{
		VirtualModel: "virtual/fast", Target: "local/m1", TTL: "45m", ExpectedVersion: st2.Version,
	}, "test", ""); err != nil {
		t.Fatalf("timed override: %v", err)
	}
	timedRaw, err := json.Marshal(dash.buildState())
	if err != nil {
		t.Fatalf("marshal timed state: %v", err)
	}
	var timedDoc struct {
		Health struct {
			Drains    []map[string]any `json:"drains"`
			Overrides []map[string]any `json:"overrides"`
		} `json:"health"`
	}
	if err := json.Unmarshal(timedRaw, &timedDoc); err != nil {
		t.Fatalf("unmarshal timed state: %v", err)
	}
	foundTimedDrain := false
	for _, d := range timedDoc.Health.Drains {
		if d["target"] == "local/m1" {
			if _, ok := d["expires_at"].(string); !ok {
				t.Fatalf("timed drain must include expires_at, got %v", d)
			}
			foundTimedDrain = true
		}
	}
	if !foundTimedDrain {
		t.Fatalf("timed drain local/m1 not found in %+v", timedDoc.Health.Drains)
	}
	if _, ok := timedDoc.Health.Overrides[0]["expires_at"].(string); !ok {
		t.Fatalf("timed override must include expires_at, got %v", timedDoc.Health.Overrides[0])
	}
}

func assertNoJSONNulls(t *testing.T, raw []byte) {
	t.Helper()
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal json: %v", err)
	}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		if v == nil {
			t.Errorf("JSON field %s marshaled as null (expected [] or omitted)", path)
			return
		}
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				walk(path+"."+k, val)
			}
		case []any:
			for i, val := range x {
				walk(path+"[]", val)
				_ = i
			}
		}
	}
	walk("$", doc)
}

// TestDashboardUIRenderersInNode executes the real embedded UI JavaScript in
// Node against real marshaled StateView JSON (healthy, degraded, and defensive
// null-slice payloads) to catch runtime TypeErrors, broken HTML tags, and
// timestamp/state-diffing regressions before they reach a browser.
func TestDashboardUIRenderersInNode(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found in PATH; skipping live JS UI execution test")
	}

	// Build a realistic healthy StateView and a realistic degraded StateView.
	fx := setupDash(t, nil, testDashCfg())
	healthyJSON, err := json.Marshal(fx.dash.buildState())
	if err != nil {
		t.Fatalf("marshal healthy state: %v", err)
	}

	// Populate failing model, open breaker, indefinite & timed drains, timed override, metrics, max_input_tokens.
	fx.cat.SetModelHealthForTest("openai/gpt-5-mini", catalog.StatusUnhealthy, nil)
	if _, _, err := fx.mgr.Drain(context.Background(), control.DrainRequest{
		Target: "anthropic", Reason: "indefinite maint",
	}, "test", ""); err != nil {
		t.Fatalf("indefinite drain: %v", err)
	}
	if _, _, err := fx.mgr.Drain(context.Background(), control.DrainRequest{
		Target: "openai/gpt-5", Reason: "timed maint", TTL: 30 * time.Minute,
	}, "test", ""); err != nil {
		t.Fatalf("timed drain: %v", err)
	}
	st := fx.mgr.State()
	if _, err := fx.mgr.UpdateRoute(context.Background(), control.UpdateRouteRequest{
		VirtualModel: "virtual/fast", Target: "anthropic/claude-opus-5-5",
		TTL: "45m", ExpectedVersion: st.Version,
	}, "test", ""); err != nil {
		t.Fatalf("override: %v", err)
	}
	fx.tel.RecordDecision(telemetry.DecisionRecord{
		Timestamp: time.Now(), RequestID: "r-node", VirtualKeyID: "dev-full",
		RequestedModel: "vllm[iapetus]/qwen3.8-7b", UpstreamProvider: "vllm[iapetus]",
		UpstreamModel: "qwen3.8-7b", StatusCode: 200, TTFTMs: 120, DurationMs: 650,
	})
	degraded := fx.dash.buildState()
	// Also include an open breaker with a future open_until and a closed breaker with nil open_until,
	// plus a model carrying max_input_tokens so we exercise every rendering branch.
	future := time.Now().Add(20 * time.Minute).UTC()
	degraded.Health.Breakers = append(degraded.Health.Breakers,
		BreakerInfo{Scope: "openai/gpt-5-mini", State: "open", Reason: "5xx burst", ConsecutiveErrors: 5, OpenUntil: &future},
		BreakerInfo{Scope: "anthropic/claude-opus-5-5", State: "closed", InFlight: 0},
	)
	degraded.Health.Drains = append(degraded.Health.Drains,
		DrainInfo{Target: "llamacpp[yoshi]", Reason: "indefinite maint", CreatedAt: time.Now().Add(-5 * time.Minute).UTC()},
	)
	degraded.Health.Overrides = append(degraded.Health.Overrides,
		OverrideInfo{VirtualModel: "virtual/review", Target: "anthropic/claude-opus-5-5", UpdatedAt: time.Now().Add(-10 * time.Minute).UTC()},
	)
	degraded.Overview.BreakersOpen = 1
	maxIn := 65536
	for i := range degraded.Models {
		if degraded.Models[i].ID == "vllm[iapetus]/qwen3.8-7b" && degraded.Models[i].Capabilities != nil {
			degraded.Models[i].Capabilities.MaxInputTokens = &maxIn
		}
	}
	degradedJSON, err := json.Marshal(degraded)
	if err != nil {
		t.Fatalf("marshal degraded state: %v", err)
	}

	// Extract the inline <script> body from uiHTML.
	re := regexp.MustCompile(`(?s)<script[^>]*>(.*)</script>`)
	m := re.FindSubmatch(uiHTML)
	if len(m) < 2 {
		t.Fatalf("could not extract inline script from uiHTML")
	}
	script := string(m[1])

	// Minimal Node harness: stub DOM globals, load the real UI script, and run
	// every tab renderer + helper assertion.
	harness := `
const assert = require("node:assert/strict");
const elements = {};
function makeEl(id) {
  const listeners = {};
  const el = {
    id,
    innerHTML: "",
    textContent: "",
    style: {},
    dataset: {},
    classList: {
      add() {},
      remove() {},
      toggle() {},
    },
    addEventListener(ev, fn) { listeners[ev] = fn; },
    dispatch(ev, e) { if (listeners[ev]) listeners[ev](e); },
    querySelector() { return null; },
    appendChild() {},
    focus() {},
    submit() {},
  };
  return el;
}
global.document = {
  activeElement: null,
  body: makeEl("body"),
  getElementById(id) {
    if (!elements[id]) elements[id] = makeEl(id);
    return elements[id];
  },
  querySelectorAll() { return []; },
  createElement(tag) { return makeEl(tag); },
  getSelection() { return { isCollapsed: true, toString() { return ""; } }; },
};
global.window = { scrollY: 0, scrollTo() {} };
global.location = { href: "/dashboard/" };
global.setInterval = () => 0;
global.fetch = async () => ({ status: 200, ok: true, json: async () => ({}) });

` + script + `

const healthy = JSON.parse(process.env.HEALTHY_JSON);
const degraded = JSON.parse(process.env.DEGRADED_JSON);
const nullArrays = {
  generated_at: "2026-06-01T00:00:00Z",
  overview: healthy.overview,
  routing: { rules: null, virtual_keys: null, max_nesting_depth: 3, response_model_mode: "requested", sessions: { enabled: false } },
  providers: null,
  models: null,
  virtual_models: null,
  health: { providers: null, models: null, breakers: null, drains: null, overrides: null },
  capability_gaps: null,
};

function checkTagBalance(name, html) {
  const tdOpen = (html.match(/<td\b/g) || []).length;
  const tdClose = (html.match(/<\/td>/g) || []).length;
  assert.equal(tdOpen, tdClose, name + ": unbalanced <td> (" + tdOpen + " open vs " + tdClose + " close)");
  const trOpen = (html.match(/<tr\b/g) || []).length;
  const trClose = (html.match(/<\/tr>/g) || []).length;
  assert.equal(trOpen, trClose, name + ": unbalanced <tr> (" + trOpen + " open vs " + trClose + " close)");
}

for (const [label, payload] of [["healthy", healthy], ["degraded", degraded], ["nullArrays", nullArrays]]) {
  STATE = payload;
  for (const [tab, fn] of Object.entries(RENDERERS)) {
    const html = fn();
    assert.equal(typeof html, "string", label + "/" + tab + " did not return string");
    checkTagBalance(label + "/" + tab, html);
    assert.ok(!html.includes("739952d"), label + "/" + tab + " rendered zero-time 739952d");
  }
}

// Specific degraded UI assertions:
STATE = degraded;
const healthHTML = renderHealth();
assert.ok(healthHTML.includes("<td>in 20m</td>"), "open breaker open_until must render as 'in 20m': " + healthHTML);
assert.ok(healthHTML.includes("<td>in 30m</td>"), "timed drain expires_at must render as 'in 30m': " + healthHTML);
assert.ok(healthHTML.includes("<td>in 45m</td>"), "timed override expires_at must render as 'in 45m': " + healthHTML);
assert.ok(healthHTML.includes("<td>indefinite</td>"), "indefinite drain must render 'indefinite': " + healthHTML);
assert.ok(healthHTML.includes("<td>permanent</td>"), "permanent override must render 'permanent': " + healthHTML);
assert.ok(healthHTML.includes("<td>—</td>"), "closed breaker must render '—' for open_until: " + healthHTML);
assert.equal(timeUntil(new Date(Date.now() - 5000).toISOString()), "expired", "past timestamp in timeUntil must render 'expired'");

const modelsHTML = renderModels();
assert.ok(modelsHTML.includes('for="show-hidden"'), "show-hidden label must be linked via for='show-hidden'");
assert.ok(modelsHTML.includes("maxin 65,536") || modelsHTML.includes("maxin 65536"), "capsCompact must render max_input_tokens: " + modelsHTML);
// Table-filled values are marked and carry their rule and source in the title.
assert.ok(modelsHTML.includes("maxout 128,000†") || modelsHTML.includes("maxout 128000†"), "table-filled value must be marked †: " + modelsHTML);
assert.ok(modelsHTML.includes("rule claude-sonnet-5-5") && modelsHTML.includes("sonnet-5-5/overview"), "table value title must name rule and source: " + modelsHTML);
assert.ok(modelsHTML.includes("from per-model config"), "config value title must name its source: " + modelsHTML);
// claude-opus-5-5 declares thinking_levels [low, medium, high] in the fixture;
// capsCompact must render the ordered set (the separator is HTML-escaped).
assert.ok(modelsHTML.includes("levels low &lt; medium &lt; high"), "capsCompact must render thinking_levels: " + modelsHTML);
// The same fixture model declares the request forms and Responses API fields.
for (const want of ["thinking adaptive", "no sampling", "limit max_tokens", "no responses", "no hosted tools"]) {
  assert.ok(modelsHTML.includes(want), "capsCompact must render " + JSON.stringify(want) + ": " + modelsHTML);
}
// Virtual models display inherited capabilities and their source target.
assert.ok(modelsHTML.includes("from <code>anthropic/claude-opus-5-5</code>"), "virtual model must render capabilities_from: " + modelsHTML);
assert.ok(modelsHTML.includes("capabilities_from: anthropic/claude-opus-5-5"), "expanded virtual model detail must include capabilities_from: " + modelsHTML);
const gapsHTML = renderGaps();
assert.ok(gapsHTML.includes("max_output_tokens from table"), "gaps view must mark table-filled attributes: " + gapsHTML);
assert.ok(gapsHTML.includes('href="https://platform.claude.com/docs/en/models/sonnet-5-5/overview"'), "gaps view must link the rule source: " + gapsHTML);
assert.equal(sourceLink("javascript:alert(1)"), "", "sourceLink must only link https URLs");

// Issue #54: legends are per-entry lists, not run-on lines. Pin the structure
// so a legend cannot regress to '·'-joined definitions or anonymous divs.
function legendEntries(html, label) {
  const m = html.match(/<div class="legend"><ul role="list">([\s\S]*?)<\/ul><\/div>/);
  assert.ok(m, label + " legend must be a ul inside div.legend");
  assert.ok(!m[1].includes("·"), label + " legend must not join entries with '·': " + m[1]);
  return (m[1].match(/<li>/g) || []).length;
}
assert.equal(legendEntries(modelsHTML, "models"), 6, "models legend must have six entries (LOCAL, LOCAL-CAPABLE, VIRTUAL, ALIASED/PASSTHROUGH/HEALTH-CHECKED, †, click hint)");
assert.equal(legendEntries(gapsHTML, "gaps"), 4, "gaps legend must have four entries (manual, auto*, from table, virtual note)");

// reRenderPaused must only pause for expanded rows when on the models tab.
expanded.clear();
expanded.add("virtual/fast");
activeTab = "overview";
assert.equal(reRenderPaused(), "", "expanded row on Models must not pause Overview");
activeTab = "models";
assert.equal(reRenderPaused(), "row expanded", "expanded row on Models must pause Models");
expanded.clear();

// stateFingerprint must ignore generated_at changes but detect real changes.
const h1 = Object.assign({}, healthy, { generated_at: "2026-06-01T00:00:01Z" });
const h2 = Object.assign({}, healthy, { generated_at: "2026-06-01T00:00:11Z" });
assert.equal(stateFingerprint(h1), stateFingerprint(h2), "stateFingerprint must ignore generated_at");
const h3 = Object.assign({}, healthy, { overview: Object.assign({}, healthy.overview, { version: 999 }) });
assert.notEqual(stateFingerprint(h1), stateFingerprint(h3), "stateFingerprint must detect real changes");

// Chevron toggle on expand/collapse.
const toggleEl = { textContent: "▸ expand" };
const expandRow = makeEl("vmx-0");
expandRow.style.display = "none";
elements["vmx-0"] = expandRow;
const clickEvent = {
  target: {
    closest() {
      return {
        dataset: { id: "virtual/fast", vmx: "vmx-0" },
        querySelector(sel) { return sel === ".vm-toggle" ? toggleEl : null; },
      };
    },
  },
};
elements["tab-models"].dispatch("click", clickEvent);
assert.equal(toggleEl.textContent, "▾ expand", "expanding must flip chevron to ▾");
assert.equal(expandRow.style.display, "", "expanding must reveal detail row");
elements["tab-models"].dispatch("click", clickEvent);
assert.equal(toggleEl.textContent, "▸ expand", "collapsing must flip chevron back to ▸");
assert.equal(expandRow.style.display, "none", "collapsing must hide detail row");

// Status banner separates marv build version from config version and keeps paused suffix.
STATE = Object.assign({}, degraded, { overview: Object.assign({}, degraded.overview, { marv_version: "v0.2.0", version: 42 }) });
expanded.clear();
activeTab = "overview";
const bannerRelease = statusText();
assert.ok(bannerRelease.startsWith("marv v0.2.0 · config v42 · updated "), "unexpected release banner: " + bannerRelease);
expanded.add("virtual/fast");
activeTab = "models";
const bannerPaused = statusText();
assert.ok(bannerPaused.includes("re-render paused (row expanded)"), "paused banner missing suffix: " + bannerPaused);
expanded.clear();
STATE = Object.assign({}, degraded, { overview: Object.assign({}, degraded.overview, { marv_version: "(devel)", version: 7 }) });
assert.ok(statusText().startsWith("marv (devel) · config v7 · updated "), "unexpected devel banner: " + statusText());
STATE = Object.assign({}, degraded, { overview: Object.assign({}, degraded.overview, { marv_version: "sha-0123456789abcdef0123456789abcdef01234567", version: 7 }) });
assert.ok(statusText().startsWith("marv sha-0123456789ab · config v7 · updated "), "unexpected sha banner: " + statusText());
`

	cmd := exec.Command(nodeBin, "-")
	cmd.Stdin = strings.NewReader(harness)
	cmd.Env = append(cmd.Environ(),
		"HEALTHY_JSON="+string(healthyJSON),
		"DEGRADED_JSON="+string(degradedJSON),
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("Node UI verification failed: %v\nstdout: %s\nstderr: %s", err, out, stderr.String())
	}
}
