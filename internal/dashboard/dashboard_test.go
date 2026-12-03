package dashboard

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/control"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

// ---------- fixture ----------

type dashFixture struct {
	dash *Dashboard
	mgr  *control.Manager
	cat  *catalog.Catalog
	tel  *telemetry.Collector
	cfg  *config.Config
	srv  *httptest.Server
}

func fakeProvider(t *testing.T, modelsJSON string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Write([]byte(modelsJSON))
		case "/props":
			w.Write([]byte(`{"total_slots":2,"modalities":{"vision":true},"default_generation_settings":{"n_ctx":32768}}`))
		case "/slots":
			w.Write([]byte(`[{"is_processing":true},{"is_processing":false}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fakeGitHub(t *testing.T, login string, orgs []string, verif *atomic.Value) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/login/oauth/access_token" && r.Method == http.MethodPost:
			_ = r.ParseForm()
			if r.PostFormValue("client_id") != "client-1" || r.PostFormValue("client_secret") != "shhh" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"bad_client"}`))
				return
			}
			if code := r.PostFormValue("code"); code == "bad-code" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"bad_verification_code"}`))
				return
			}
			v := r.PostFormValue("code_verifier")
			if v == "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"missing_code_verifier"}`))
				return
			}
			verif.Store(v)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok-1","token_type":"bearer","scope":""}`))
		case r.URL.Path == "/user" && r.Method == http.MethodGet:
			if r.Header.Get("Authorization") != "Bearer tok-1" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"login":%q,"avatar_url":"http://avatar.example/%s.png","html_url":"https://github.com/%s"}`, login, login, login)
		case r.URL.Path == "/user/orgs" && r.Method == http.MethodGet:
			if r.Header.Get("Authorization") != "Bearer tok-1" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			var parts []string
			for _, o := range orgs {
				parts = append(parts, fmt.Sprintf(`{"login":%q}`, o))
			}
			_, _ = w.Write([]byte("[" + strings.Join(parts, ",") + "]"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func loadFixture(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.LoadFile(filepath.Join("..", "..", "configs", "testdata", "valid-full-dsl.yaml"), config.LoadOptions{AllowMissingEnv: true})
	if err != nil {
		t.Fatalf("load fixture config: %v", err)
	}
	// Point every provider at a live fake so health checks are deterministic.
	cfg.Providers["llamacpp[yoshi]"].BaseURL = fakeProvider(t, `{"data":[{"id":"qwen3.8-vl-unsloth-ud"},{"id":"qwen3.8-flash-7b-instruct"},{"id":"extra-hidden-model"}]}`).URL
	cfg.Providers["vllm[iapetus]"].BaseURL = fakeProvider(t, `{"data":[{"id":"qwen3.8-7b","max_model_len":32768}]}`).URL
	cfg.Providers["anthropic"].BaseURL = fakeProvider(t, `{"data":[{"id":"claude-opus-5-5"},{"id":"claude-sonnet-5-5"}]}`).URL
	cfg.Providers["openai"].BaseURL = fakeProvider(t, `{"data":[{"id":"gpt-5-mini"},{"id":"gpt-5-nano"},{"id":"gpt-5"}]}`).URL

	// A non-local provider with discovered-but-never-surfaced models: drives
	// the hidden-model path in the dashboard state.
	cfg.Providers["hiddenprov"] = &config.ProviderConfig{
		Type:    "openai-compatible",
		Dialect: "openai",
		Local:   false,
		BaseURL: fakeProvider(t, `{"data":[{"id":"phantom-a"},{"id":"phantom-b"},{"id":"aliased-shadow"}]}`).URL,
		Keys:    []string{"k"},
		Aliases: []config.AliasRule{{Match: "aliased-shadow*", As: "shadow"}},
	}

	// A referenced-only model on a provider that does not expose it downstream:
	// it must appear as visible + referenced + not exposed.
	cfg.Providers["refonly"] = &config.ProviderConfig{
		Type: "openai-compatible", Dialect: "openai", Local: false,
		BaseURL: fakeProvider(t, `{"data":[{"id":"secret-model"}]}`).URL,
		Keys:    []string{"k"},
	}
	cfg.VirtualProviders["virtual"].Models["review"].Route.Fallbacks = []config.FallbackTarget{
		{Target: "openai/gpt-5", Weight: 90},
		{Target: "refonly/secret-model", Weight: 10},
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatalf("validate modified fixture: %v", err)
	}
	return cfg
}

func setupDash(t *testing.T, gh *httptest.Server, dashCfg config.DashboardConfig) *dashFixture {
	t.Helper()
	cfg := loadFixture(t)
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	initCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	cat.RefreshAll(initCtx)
	cancel()

	rt, err := router.New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	tel := telemetry.New(cfg.Telemetry, nil)
	mgr, err := control.NewManager(cfg, rt, cat, tel)
	if err != nil {
		t.Fatalf("new control manager: %v", err)
	}
	dash, err := New(dashCfg, cat, rt, tel, mgr, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new dashboard: %v", err)
	}
	if gh != nil {
		dash = dash.WithGitHubAPIBase(gh.URL)
	}
	mux := http.NewServeMux()
	dash.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &dashFixture{dash: dash, mgr: mgr, cat: cat, tel: tel, cfg: cfg, srv: srv}
}

func testDashCfg() config.DashboardConfig {
	return config.DashboardConfig{
		Enabled:       true,
		SessionSecret: "unit-test-session-secret-1234",
		SessionTTL:    config.Duration{Duration: time.Hour},
		GitHub:        config.GitHubOAuth{ClientID: "client-1", ClientSecret: "shhh"},
		AllowedUsers:  []string{"alice"},
	}
}

func noRedirectClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func cookieValue(resp *http.Response, name string) (string, bool) {
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c.Value, true
		}
	}
	return "", false
}

// do performs a request (never following redirects) and returns the response
// with the body already read and closed.
func do(t *testing.T, client *http.Client, method, targetURL, cookieName, cookieVal string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, targetURL, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if cookieVal != "" {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: cookieVal})
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request %s: %v", targetURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, resp.Header, body
}

// ---------- state snapshot tests ----------

func findModel(t *testing.T, s *StateView, id string) *ModelView {
	t.Helper()
	for i := range s.Models {
		if s.Models[i].ID == id {
			return &s.Models[i]
		}
	}
	t.Fatalf("model %q not found in state (have %d models)", id, len(s.Models))
	return nil
}

func findProvider(t *testing.T, s *StateView, id string) *ProviderView {
	t.Helper()
	for i := range s.Providers {
		if s.Providers[i].ID == id {
			return &s.Providers[i]
		}
	}
	t.Fatalf("provider %q not found", id)
	return nil
}

func findVM(t *testing.T, s *StateView, id string) *VirtualModelView {
	t.Helper()
	for i := range s.VirtualModels {
		if s.VirtualModels[i].ID == id {
			return &s.VirtualModels[i]
		}
	}
	t.Fatalf("virtual model %q not found", id)
	return nil
}

func findGap(t *testing.T, s *StateView, id string) *ModelCapabilityGap {
	t.Helper()
	for i := range s.CapabilityGaps {
		if s.CapabilityGaps[i].ID == id {
			return &s.CapabilityGaps[i]
		}
	}
	return nil
}

func TestDashboardStateSnapshot(t *testing.T) {
	fx := setupDash(t, nil, testDashCfg())
	s := fx.dash.buildState()

	// Providers: 6 total, all healthy after the deterministic sweep.
	if len(s.Providers) != 6 {
		t.Fatalf("expected 6 providers, got %d", len(s.Providers))
	}
	if s.Overview.ProvidersHealthy != 6 {
		t.Fatalf("expected all providers healthy, got %+v", s.Overview)
	}
	llama := findProvider(t, s, "llamacpp[yoshi]")
	if llama.DiscoveredCount != 3 || len(llama.Aliases) != 2 {
		t.Fatalf("llamacpp provider view wrong: %+v", llama)
	}
	if llama.Slots == nil || llama.Slots.Total != 2 || llama.Slots.Busy != 1 {
		t.Fatalf("expected slot stats 1/2, got %+v", llama.Slots)
	}

	// Aliased local model: visible, exposed, aliased.
	vl := findModel(t, s, "llamacpp[yoshi]/qwen3.8-vl")
	if !vl.Visible || !vl.Exposed || !vl.Aliased || !vl.Local {
		t.Fatalf("alias entry flags wrong: %+v", vl)
	}
	if vl.Capabilities == nil || vl.Capabilities.Vision == nil || !*vl.Capabilities.Vision {
		t.Fatalf("expected merged vision=true capabilities, got %+v", vl.Capabilities)
	}

	// Raw upstream model behind the alias: hidden (absorbed by alias).
	raw := findModel(t, s, "llamacpp[yoshi]/qwen3.8-vl-unsloth-ud")
	if raw.Visible || !raw.Aliased {
		t.Fatalf("raw upstream behind alias should be hidden+aliased, got %+v", raw)
	}

	// Discovered but not surfaced on a non-local provider: hidden "other".
	phantom := findModel(t, s, "hiddenprov/phantom-a")
	if phantom.Visible || phantom.Aliased {
		t.Fatalf("phantom model should be hidden non-aliased, got %+v", phantom)
	}
	if !strings.Contains(phantom.StatusReason, "not exposed downstream") {
		t.Fatalf("expected hidden-reason for phantom model, got %q", phantom.StatusReason)
	}
	// Its alias absorption: hidden but aliased.
	shadow := findModel(t, s, "hiddenprov/aliased-shadow")
	if shadow.Visible || !shadow.Aliased {
		t.Fatalf("aliased-shadow should be hidden+aliased, got %+v", shadow)
	}
	// The alias name itself: visible, not exposed (non-local without passthrough).
	shadowName := findModel(t, s, "hiddenprov/shadow")
	if !shadowName.Visible || shadowName.Exposed || !shadowName.Aliased {
		t.Fatalf("shadow alias entry should be visible+aliased+not exposed, got %+v", shadowName)
	}

	// Referenced-only model: visible, health-checked, NOT exposed downstream.
	secret := findModel(t, s, "refonly/secret-model")
	if !secret.Visible || secret.Exposed || !secret.Referenced {
		t.Fatalf("secret-model should be visible+referenced+not exposed, got %+v", secret)
	}

	// Passthrough non-local model: visible + passthrough + referenced.
	nano := findModel(t, s, "openai/gpt-5-nano")
	if !nano.Visible || !nano.Passthrough || !nano.Referenced {
		t.Fatalf("gpt-5-nano should be visible+passthrough+referenced, got %+v", nano)
	}

	// Virtual models with local-capability badges.
	fast := findModel(t, s, "virtual/fast")
	if !fast.Virtual || !fast.FullyLocal {
		t.Fatalf("virtual/fast should be virtual+fully-local, got %+v", fast)
	}
	review := findModel(t, s, "virtual/review")
	if !review.Virtual || review.FullyLocal {
		t.Fatalf("virtual/review should be virtual+NOT fully-local, got %+v", review)
	}

	// Routing view: rules in order, scopes, catch-all, key policy (no secrets).
	if len(s.Routing.Rules) != 3 || s.Routing.Rules[0].Name != "ci-fast-path" ||
		s.Routing.Rules[0].Scope != "ci-bot" || s.Routing.Rules[1].Scope != "all" {
		t.Fatalf("routing rules view wrong: %+v", s.Routing.Rules)
	}
	if s.Routing.CatchAll != "virtual/router-root" {
		t.Fatalf("expected catch_all virtual/router-root, got %q", s.Routing.CatchAll)
	}
	if len(s.Routing.VirtualKeys) != 3 {
		t.Fatalf("expected 3 virtual keys, got %d", len(s.Routing.VirtualKeys))
	}
	for _, k := range s.Routing.VirtualKeys {
		if strings.Contains(fmt.Sprintf("%+v", k), "placeholder-") {
			t.Fatalf("virtual key view must not leak env placeholder secrets: %+v", k)
		}
	}

	// Virtual model rendered summaries.
	vmFast := findVM(t, s, "virtual/fast")
	if vmFast.Type != "simple" || vmFast.Route == nil || vmFast.Route.Target != "vllm[iapetus]/qwen3.8-7b" {
		t.Fatalf("virtual/fast view wrong: %+v", vmFast)
	}
	if len(vmFast.Route.Fallbacks) != 2 || vmFast.Route.LocalFallback != "llamacpp[yoshi]/qwen3.8-flash" {
		t.Fatalf("virtual/fast fallbacks/local_fallback wrong: %+v", vmFast.Route)
	}
	joined := strings.Join(vmFast.Summary, "\n")
	for _, want := range []string{
		"route: vllm[iapetus]/qwen3.8-7b",
		"fallback[1] (60%): llamacpp[yoshi]/qwen3.8-flash",
		"local_fallback: llamacpp[yoshi]/qwen3.8-flash",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("virtual/fast summary missing %q in:\n%s", want, joined)
		}
	}
	vmSub := findVM(t, s, "virtual/code-sub")
	if vmSub.Type != "complex" || !vmSub.FullyLocal || len(vmSub.Classes) != 2 {
		t.Fatalf("virtual/code-sub view wrong: %+v", vmSub)
	}
	if vmSub.Classifier == nil || vmSub.Classifier.Target != "openai/gpt-5-nano" ||
		vmSub.Classifier.LocalFallback != "vllm[iapetus]/qwen3.8-7b" {
		t.Fatalf("virtual/code-sub classifier view wrong: %+v", vmSub.Classifier)
	}

	// Capability gaps: fully-specified model absent; openai model has manual gaps.
	if findGap(t, s, "anthropic/claude-opus-5-5") != nil {
		t.Fatalf("claude-opus-5-5 has full capabilities, should have no gap entry")
	}
	gap := findGap(t, s, "openai/gpt-5-nano")
	if gap == nil {
		t.Fatalf("expected capability gap for openai/gpt-5-nano")
	}
	if len(gap.MissingAttrs) != 7 {
		t.Fatalf("expected all 7 attributes unknown for gpt-5-nano, got %+v", gap.MissingAttrs)
	}
	for _, a := range gap.MissingAttrs {
		if a.Discoverable {
			t.Fatalf("openai provider has no auto-discovery, %s must be manual", a.Name)
		}
	}
	// llamacpp alias entry: only structured_outputs + reasoning unknown, both manual.
	vlGap := findGap(t, s, "llamacpp[yoshi]/qwen3.8-vl")
	if vlGap == nil {
		t.Fatalf("expected capability gap for llamacpp[yoshi]/qwen3.8-vl")
	}
	if len(vlGap.MissingAttrs) != 2 {
		t.Fatalf("expected 2 unknown attrs for qwen3.8-vl (structured_outputs, reasoning), got %+v", vlGap.MissingAttrs)
	}

	// Health view: all healthy -> empty failing lists.
	if len(s.Health.Providers) != 0 || len(s.Health.Models) != 0 {
		t.Fatalf("expected no failing entries, got %+v", s.Health)
	}
	if len(s.Health.Drains) != 0 || len(s.Health.Overrides) != 0 {
		t.Fatalf("expected no drains/overrides, got %+v", s.Health)
	}

	// Live override flagging: mutate virtual/fast via the control plane.
	st0 := fx.mgr.State()
	if _, err := fx.mgr.UpdateRoute(context.Background(), control.UpdateRouteRequest{
		VirtualModel: "virtual/fast", Target: "anthropic/claude-opus-5-5", ExpectedVersion: st0.Version,
	}, "test", ""); err != nil {
		t.Fatalf("update route: %v", err)
	}
	s2 := fx.dash.buildState()
	vmFast2 := findVM(t, s2, "virtual/fast")
	if !vmFast2.Route.Overridden || vmFast2.Route.Target != "anthropic/claude-opus-5-5" {
		t.Fatalf("expected overridden rendered route, got %+v", vmFast2.Route)
	}
	if len(s2.Health.Overrides) != 1 || s2.Health.Overrides[0].VirtualModel != "virtual/fast" {
		t.Fatalf("expected override info in health view, got %+v", s2.Health.Overrides)
	}
	// The original base config must remain pristine (overrides live in the router snapshot).
	if got := fx.cfg.VirtualProviders["virtual"].Models["fast"].Route.Target; got != "vllm[iapetus]/qwen3.8-7b" {
		t.Fatalf("base config must be immutable, got target %q", got)
	}

	// Failing model shows up in the health view.
	fx.cat.SetModelHealthForTest("openai/gpt-5-mini", catalog.StatusUnhealthy, nil)
	s3 := fx.dash.buildState()
	if s3.Overview.ModelsFailing == 0 {
		t.Fatalf("expected failing model count > 0, got %+v", s3.Overview)
	}
	found := false
	for _, m := range s3.Health.Models {
		if m.ID == "openai/gpt-5-mini" && m.Status == "unhealthy" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected openai/gpt-5-mini in health.models, got %+v", s3.Health.Models)
	}
}

// ---------- metrics tests ----------

func TestDashboardMetricsExtraction(t *testing.T) {
	fx := setupDash(t, nil, testDashCfg())

	fx.tel.RecordDecision(telemetry.DecisionRecord{
		Timestamp: time.Now(), RequestID: "r1", VirtualKeyID: "dev-full",
		RequestedModel: "virtual/fast", UpstreamProvider: "vllm[iapetus]",
		UpstreamModel: "qwen3.8-7b", StatusCode: 200, TTFTMs: 250, DurationMs: 1000,
	})
	fx.tel.RecordDecision(telemetry.DecisionRecord{
		Timestamp: time.Now(), RequestID: "r2", VirtualKeyID: "dev-full",
		RequestedModel: "virtual/review", UpstreamProvider: "anthropic",
		UpstreamModel: "claude-opus-5-5", StatusCode: 502, DurationMs: 90,
	})
	fx.tel.RecordFallback("vllm[iapetus]/qwen3.8-7b", "anthropic/claude-opus-5-5", "502")

	m := extractMetrics(fx.tel)
	if mm, ok := m[metricsKey("vllm[iapetus]", "qwen3.8-7b")]; !ok {
		t.Fatalf("expected metrics for vllm[iapetus]/qwen3.8-7b, got %v", m)
	} else {
		if mm.Requests != 1 || mm.Errors != 0 || mm.Fallbacks != 1 {
			t.Fatalf("expected 1 request, 0 errors, 1 fallback, got %+v", mm)
		}
		if mm.P50Ms == nil || *mm.P50Ms <= 0 || *mm.P50Ms > 1000 {
			t.Fatalf("expected duration p50 in (0,1000]ms, got %v", mm.P50Ms)
		}
		if mm.TTFTP50Ms == nil || *mm.TTFTP50Ms <= 0 || *mm.TTFTP50Ms > 250 {
			t.Fatalf("expected ttft p50 in (0,250]ms, got %v", mm.TTFTP50Ms)
		}
	}
	if mm, ok := m[metricsKey("anthropic", "claude-opus-5-5")]; !ok {
		t.Fatalf("expected metrics for anthropic/claude-opus-5-5, got %v", m)
	} else {
		if mm.Requests != 1 || mm.Errors != 1 {
			t.Fatalf("expected 1 request / 1 error, got %+v", mm)
		}
	}

	s := fx.dash.buildState()
	v := findModel(t, s, "vllm[iapetus]/qwen3.8-7b")
	if v.Metrics == nil || v.Metrics.Requests != 1 || v.Metrics.Fallbacks != 1 {
		t.Fatalf("expected model metrics attached, got %+v", v.Metrics)
	}
}

// ---------- auth flow tests ----------

func doWithCookie(t *testing.T, client *http.Client, method, targetURL, cookieName, cookieVal string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, targetURL, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if cookieVal != "" {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: cookieVal})
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request %s: %v", targetURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, resp.Header, body
}

func TestDashboardAuthFlow(t *testing.T) {
	verif := &atomic.Value{}
	gh := fakeGitHub(t, "alice", []string{"acme"}, verif)
	fx := setupDash(t, gh, testDashCfg())
	client := noRedirectClient()

	// Unauthenticated: API returns 401, UI redirects to login.
	status, _, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", "", "")
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401 without session, got %d", status)
	}
	status, hdr, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/", "", "")
	if status != http.StatusFound || hdr.Get("Location") != "/dashboard/login" {
		t.Fatalf("expected redirect to /dashboard/login, got %d %q", status, hdr.Get("Location"))
	}

	// Successful login.
	resp, err := client.Get(fx.srv.URL + "/dashboard/login")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 from /dashboard/login, got %d", resp.StatusCode)
	}
	redir, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse redirect: %v", err)
	}
	q := redir.Query()
	if q.Get("client_id") != "client-1" || q.Get("code_challenge_method") != "S256" ||
		q.Get("state") == "" || q.Get("code_challenge") == "" {
		t.Fatalf("authorize query missing pieces: %+v", q)
	}
	pending, ok := cookieValue(resp, pendingCookieName)
	if !ok {
		t.Fatalf("expected pending auth cookie")
	}
	var pp pendingPayload
	if err := fx.dash.crypto.open(pending, &pp); err != nil {
		t.Fatalf("open pending cookie: %v", err)
	}
	cbReq, err := http.NewRequest(http.MethodGet,
		fx.srv.URL+"/dashboard/auth/callback?state="+url.QueryEscape(pp.State)+"&code=good-code", nil)
	if err != nil {
		t.Fatalf("build callback: %v", err)
	}
	cbReq.AddCookie(&http.Cookie{Name: pendingCookieName, Value: pending})
	resp2, err := client.Do(cbReq)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusFound || resp2.Header.Get("Location") != "/dashboard/" {
		t.Fatalf("expected 302 to /dashboard/ after callback, got %d %q", resp2.StatusCode, resp2.Header.Get("Location"))
	}
	session, ok := cookieValue(resp2, sessionCookieName)
	if !ok || session == "" {
		t.Fatalf("expected session cookie after successful callback")
	}

	// PKCE: the verifier GitHub received must hash to the challenge we sent.
	v, _ := verif.Load().(string)
	if v == "" {
		t.Fatalf("fake github never received a code verifier")
	}
	sum := sha256.Sum256([]byte(v))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != q.Get("code_challenge") {
		t.Fatalf("PKCE mismatch: verifier does not hash to challenge")
	}

	// Session grants access to the API and UI.
	status, _, body := doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, session)
	if status != http.StatusOK {
		t.Fatalf("expected 200 with session, got %d", status)
	}
	var sv StateView
	if err := json.Unmarshal(body, &sv); err != nil {
		t.Fatalf("decode state: %v (body: %s)", err, body)
	}
	if len(sv.Providers) != 6 {
		t.Fatalf("expected 6 providers in API state, got %d", len(sv.Providers))
	}
	status, _, html := doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/", sessionCookieName, session)
	if status != http.StatusOK {
		t.Fatalf("expected 200 UI with session, got %d", status)
	}
	if !strings.Contains(string(html), "marv") || !strings.Contains(string(html), "admin dashboard") {
		t.Fatalf("expected UI html, got: %s", string(html[:min(200, len(html))]))
	}

	// Session endpoint returns the public identity.
	status, _, sessBody := doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/session", sessionCookieName, session)
	if status != http.StatusOK {
		t.Fatalf("expected 200 session, got %d", status)
	}
	var sessOut sessionPayload
	if err := json.Unmarshal(sessBody, &sessOut); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	if sessOut.Login != "alice" || sessOut.Avatar == "" {
		t.Fatalf("expected session identity alice, got %+v", sessOut)
	}

	// Bad state in the callback is rejected.
	resp3, err := client.Get(fx.srv.URL + "/dashboard/login")
	if err != nil {
		t.Fatalf("login3: %v", err)
	}
	resp3.Body.Close()
	pending2, _ := cookieValue(resp3, pendingCookieName)
	status, _, _ = doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/auth/callback?state=WRONG&code=good-code", pendingCookieName, pending2)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for state mismatch, got %d", status)
	}

	// Bad OAuth code (token exchange error) is a 502.
	resp4, err := client.Get(fx.srv.URL + "/dashboard/login")
	if err != nil {
		t.Fatalf("login4: %v", err)
	}
	resp4.Body.Close()
	pending3, _ := cookieValue(resp4, pendingCookieName)
	var pp3 pendingPayload
	_ = fx.dash.crypto.open(pending3, &pp3)
	status, _, _ = doWithCookie(t, client, http.MethodGet,
		fx.srv.URL+"/dashboard/auth/callback?state="+url.QueryEscape(pp3.State)+"&code=bad-code",
		pendingCookieName, pending3)
	if status != http.StatusBadGateway {
		t.Fatalf("expected 502 for token exchange failure, got %d", status)
	}

	// Tampered session cookie is rejected.
	tampered := session[:len(session)-4] + "AAAA"
	status, _, _ = doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, tampered)
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401 for tampered cookie, got %d", status)
	}

	// Logout clears the session.
	resp5, err := func() (*http.Response, error) {
		req, e := http.NewRequest(http.MethodPost, fx.srv.URL+"/dashboard/logout", nil)
		if e != nil {
			return nil, e
		}
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
		return client.Do(req)
	}()
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	defer resp5.Body.Close()
	if resp5.StatusCode != http.StatusFound || resp5.Header.Get("Location") != "/dashboard/login" {
		t.Fatalf("expected logout redirect, got %d %q", resp5.StatusCode, resp5.Header.Get("Location"))
	}
	cleared := false
	for _, c := range resp5.Cookies() {
		if c.Name == sessionCookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("expected session cookie cleared on logout")
	}
}

func TestDashboardAuthDenialAndOrgAllow(t *testing.T) {
	client := noRedirectClient()

	// Denied: user not in allowed_users.
	verif := &atomic.Value{}
	gh := fakeGitHub(t, "mallory", []string{}, verif)
	fx := setupDash(t, gh, testDashCfg())
	status := loginAndCallback(t, fx, client)
	if status != http.StatusForbidden {
		t.Fatalf("expected 403 for denied user, got %d", status)
	}

	// Allowed via org membership.
	verif2 := &atomic.Value{}
	gh2 := fakeGitHub(t, "mallory", []string{"acme"}, verif2)
	orgCfg := testDashCfg()
	orgCfg.AllowedUsers = nil
	orgCfg.AllowedOrgs = []string{"acme"}
	fx2 := setupDash(t, gh2, orgCfg)
	status2, session := loginAndCallbackCapture(t, fx2, client)
	if status2 != http.StatusFound || session == "" {
		t.Fatalf("expected session for allowed org member, got status=%d session=%q", status2, session)
	}
	if status3, _, _ := doWithCookie(t, client, http.MethodGet, fx2.srv.URL+"/dashboard/api/state", sessionCookieName, session); status3 != http.StatusOK {
		t.Fatalf("expected 200 with org-allowed session, got %d", status3)
	}
}

// loginAndCallback runs the full OAuth round-trip and returns the callback
// status code (session cookie dropped).
func loginAndCallback(t *testing.T, fx *dashFixture, client *http.Client) int {
	status, _ := loginAndCallbackCapture(t, fx, client)
	return status
}

// loginAndCallbackCapture runs the full OAuth round-trip and returns the
// callback status code and the session cookie value (if any).
func loginAndCallbackCapture(t *testing.T, fx *dashFixture, client *http.Client) (int, string) {
	t.Helper()
	resp, err := client.Get(fx.srv.URL + "/dashboard/login")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 from login, got %d", resp.StatusCode)
	}
	pending, ok := cookieValue(resp, pendingCookieName)
	if !ok {
		t.Fatalf("expected pending cookie")
	}
	var pp pendingPayload
	if err := fx.dash.crypto.open(pending, &pp); err != nil {
		t.Fatalf("open pending: %v", err)
	}
	req, err := http.NewRequest(http.MethodGet,
		fx.srv.URL+"/dashboard/auth/callback?state="+url.QueryEscape(pp.State)+"&code=good-code", nil)
	if err != nil {
		t.Fatalf("build callback: %v", err)
	}
	req.AddCookie(&http.Cookie{Name: pendingCookieName, Value: pending})
	resp2, err := client.Do(req)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	defer resp2.Body.Close()
	var session string
	for _, c := range resp2.Cookies() {
		if c.Name == sessionCookieName {
			session = c.Value
		}
	}
	return resp2.StatusCode, session
}

func TestDashboardSessionExpiry(t *testing.T) {
	verif := &atomic.Value{}
	gh := fakeGitHub(t, "alice", nil, verif)
	cfg := testDashCfg()
	cfg.SessionTTL = config.Duration{Duration: time.Millisecond}
	fx := setupDash(t, gh, cfg)
	client := noRedirectClient()
	status, session := loginAndCallbackCapture(t, fx, client)
	if status != http.StatusFound {
		t.Fatalf("expected successful login, got %d", status)
	}
	time.Sleep(10 * time.Millisecond)
	status3, _, _ := doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, session)
	if status3 != http.StatusUnauthorized {
		t.Fatalf("expected 401 for expired session, got %d", status3)
	}
}
