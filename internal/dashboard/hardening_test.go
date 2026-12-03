package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
	dto "github.com/prometheus/client_model/go"
)

// ---------- auth hardening (review items 2, 3, 8) ----------

// Logout must revoke server-side, not just clear the caller's cookies.
func TestDashboardLogoutRevokesReplayedCookie(t *testing.T) {
	gh := newFakeGitHub(t, ghLogin{login: "alice"}, "")
	fx := setupDash(t, gh, testDashCfg())
	client := noRedirectClient()

	_, session := loginAndCallbackCapture(t, fx, client)
	if session == "" {
		t.Fatalf("expected a session cookie")
	}
	if st, _, _ := doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, session); st != http.StatusOK {
		t.Fatalf("expected 200 before logout, got %d", st)
	}

	req, _ := http.NewRequest(http.MethodPost, fx.srv.URL+"/dashboard/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	resp.Body.Close()

	if st, _, _ := doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, session); st != http.StatusUnauthorized {
		t.Fatalf("expected 401 for a cookie replayed after logout, got %d", st)
	}
}

// With both allow-lists configured, a user-authorised session must stay
// revocable by editing allowed_users.
func TestDashboardUserSessionStillRevokedByUserListWhenOrgsConfigured(t *testing.T) {
	cfg := testDashCfg() // allowed_users: [alice]
	cfg.AllowedOrgs = []string{"acme"}
	gh := newFakeGitHub(t, ghLogin{login: "alice", memberships: map[string]string{"acme": "active"}}, "read:org")
	fx := setupDash(t, gh, cfg)
	client := noRedirectClient()

	_, session := loginAndCallbackCapture(t, fx, client)
	if session == "" {
		t.Fatalf("expected a session cookie")
	}
	if st, _, _ := doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, session); st != http.StatusOK {
		t.Fatalf("expected 200 before the allow-list edit, got %d", st)
	}

	fx.dash.setConfig(func(c *config.DashboardConfig) { c.AllowedUsers = []string{"someone-else"} })
	if st, _, _ := doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, session); st != http.StatusUnauthorized {
		t.Fatalf("expected 401 after removing alice from allowed_users, got %d", st)
	}
}

// An org-authorised session stops working once nothing configured could have
// authorised it.
func TestDashboardOrgSessionRefusedWhenNoOrgsConfigured(t *testing.T) {
	cfg := testDashCfg()
	cfg.AllowedUsers = nil
	cfg.AllowedOrgs = []string{"acme"}
	gh := newFakeGitHub(t, ghLogin{login: "mallory", memberships: map[string]string{"acme": "active"}}, "read:org")
	fx := setupDash(t, gh, cfg)
	client := noRedirectClient()

	_, session := loginAndCallbackCapture(t, fx, client)
	if session == "" {
		t.Fatalf("expected a session cookie for an org member")
	}
	fx.dash.setConfig(func(c *config.DashboardConfig) { c.AllowedOrgs = nil })
	if st, _, _ := doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, session); st != http.StatusUnauthorized {
		t.Fatalf("expected 401 once no allowed_orgs are configured, got %d", st)
	}
}

// GitHub answers 403 for a token without read:org; the login must fail closed.
func TestDashboardOrgCheckFailsClosedWithoutScope(t *testing.T) {
	cfg := testDashCfg()
	cfg.AllowedUsers = nil
	cfg.AllowedOrgs = []string{"acme"}
	gh := newFakeGitHub(t, ghLogin{login: "mallory", memberships: map[string]string{"acme": "active"}}, "")
	fx := setupDash(t, gh, cfg)
	client := noRedirectClient()

	if st := loginAndCallback(t, fx, client); st != http.StatusBadGateway {
		t.Fatalf("expected 502 when GitHub refuses the membership check, got %d", st)
	}
}

func TestDashboardOrgScopeRequestedOnlyWhenNeeded(t *testing.T) {
	client := noRedirectClient()

	cfg := testDashCfg()
	cfg.AllowedOrgs = []string{"acme"}
	gh := newFakeGitHub(t, ghLogin{login: "alice", memberships: map[string]string{"acme": "active"}}, "read:org")
	fx := setupDash(t, gh, cfg)

	resp, err := client.Get(fx.srv.URL + "/dashboard/login")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	resp.Body.Close()
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse redirect: %v", err)
	}
	if !strings.HasPrefix(loc.String(), gh.oauthURL+"/login/oauth/authorize") {
		t.Fatalf("authorize redirect must target the OAuth web base %s, got %q", gh.oauthURL, loc.String())
	}
	if got := loc.Query().Get("scope"); got != "read:org" {
		t.Fatalf("expected scope=read:org for an org allow-list, got %q", got)
	}
}

// Only active membership counts; pending/inactive are not access, and an org
// the user is not in answers 404.
func TestDashboardOrgMembershipStates(t *testing.T) {
	client := noRedirectClient()
	for _, tc := range []struct {
		name  string
		state string
		want  int
	}{
		{"active grants access", "active", http.StatusFound},
		{"pending is denied", "pending", http.StatusForbidden},
		{"inactive is denied", "inactive", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testDashCfg()
			cfg.AllowedUsers = nil
			cfg.AllowedOrgs = []string{"acme"}
			gh := newFakeGitHub(t, ghLogin{login: "mallory", memberships: map[string]string{"acme": tc.state}}, "read:org")
			fx := setupDash(t, gh, cfg)
			if st := loginAndCallback(t, fx, client); st != tc.want {
				t.Fatalf("state %q: want %d, got %d", tc.state, tc.want, st)
			}
		})
	}

	cfg := testDashCfg()
	cfg.AllowedUsers = nil
	cfg.AllowedOrgs = []string{"not-my-org"}
	gh := newFakeGitHub(t, ghLogin{login: "mallory", memberships: map[string]string{"acme": "active"}}, "read:org")
	fx := setupDash(t, gh, cfg)
	if st := loginAndCallback(t, fx, client); st != http.StatusForbidden {
		t.Fatalf("expected 403 for a non-member org, got %d", st)
	}
}

// GitHub returns error=access_denied (with state) when the user cancels; that
// must be surfaced instead of surfacing as "missing authorization code".
func TestDashboardCallbackReportsGitHubError(t *testing.T) {
	gh := newFakeGitHub(t, ghLogin{login: "alice"}, "")
	fx := setupDash(t, gh, testDashCfg())
	client := noRedirectClient()

	resp, err := client.Get(fx.srv.URL + "/dashboard/login")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	resp.Body.Close()
	pending, _ := cookieValue(resp, pendingCookieName)
	pp, err := fx.dash.cookies.openPending(pending)
	if err != nil {
		t.Fatalf("open pending: %v", err)
	}
	req, _ := http.NewRequest(http.MethodGet,
		fx.srv.URL+"/dashboard/auth/callback?state="+url.QueryEscape(pp.State)+"&error=access_denied&error_description=user+canceled", nil)
	req.AddCookie(&http.Cookie{Name: pendingCookieName, Value: pending})
	res, err := client.Do(req)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for access_denied, got %d: %s", res.StatusCode, body)
	}
	if !strings.Contains(string(body), "access_denied") {
		t.Fatalf("expected the error name surfaced to the operator, got %q", body)
	}
}

// The two cookies are sealed under different keys AND different additional
// data, so neither can be replayed as the other.
func TestDashboardCookieDomainSeparation(t *testing.T) {
	fx := setupDash(t, nil, testDashCfg())

	pending, err := fx.dash.cookies.sealPending(pendingPayload{State: "s", CodeVerifier: "v", EXP: time.Now().Add(time.Minute).Unix()})
	if err != nil {
		t.Fatalf("seal pending: %v", err)
	}
	if _, err := fx.dash.cookies.openSession(pending); err == nil {
		t.Fatalf("a pending cookie must not open as a session cookie")
	}

	sess, err := fx.dash.cookies.sealSession(sessionPayload{Login: "alice", JTI: "j", Via: "user", IAT: time.Now().Unix(), EXP: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatalf("seal session: %v", err)
	}
	if _, err := fx.dash.cookies.openPending(sess); err == nil {
		t.Fatalf("a session cookie must not open as a pending cookie")
	}
}

// A sealed cookie cannot outlive the configured TTL by claiming a far-future
// exp, and must carry an authorization source.
func TestDashboardSessionIssueTimeBoundedByTTL(t *testing.T) {
	cfg := testDashCfg()
	cfg.SessionTTL = config.Duration{Duration: time.Hour}
	fx := setupDash(t, nil, cfg)
	client := noRedirectClient()

	now := time.Now().Unix()
	stale, err := fx.dash.cookies.sealSession(sessionPayload{
		Login: "alice", JTI: "jti-stale", Via: "user",
		IAT: now - int64(72*time.Hour/time.Second),     // issued three days ago
		EXP: now + int64(365*24*time.Hour/time.Second), // claims a year left
	})
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if st, _, _ := doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, stale); st != http.StatusUnauthorized {
		t.Fatalf("expected 401 for a session older than session_ttl, got %d", st)
	}

	noSource, _ := fx.dash.cookies.sealSession(sessionPayload{Login: "alice", IAT: now, EXP: now + 3600})
	if st, _, _ := doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, noSource); st != http.StatusUnauthorized {
		t.Fatalf("expected 401 for a session without via/jti, got %d", st)
	}
}

// ---------- routes & response headers (review item 12) ----------

func TestDashboardRoutesAndSecurityHeaders(t *testing.T) {
	fx := setupDash(t, nil, testDashCfg())
	client := noRedirectClient()

	sess, err := fx.dash.cookies.sealSession(sessionPayload{
		Login: "alice", JTI: "jti-ok", Via: "user",
		IAT: time.Now().Unix(), EXP: time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("seal: %v", err)
	}

	// GET on the POST-only logout route must be 405, not the UI shell.
	req, _ := http.NewRequest(http.MethodGet, fx.srv.URL+"/dashboard/logout", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET logout: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET /dashboard/logout, got %d", resp.StatusCode)
	}
	if allow := resp.Header.Get("Allow"); allow != http.MethodPost {
		t.Fatalf("expected Allow: POST, got %q", allow)
	}

	// An unknown API path must 404 as JSON, not serve HTML with a 200.
	status, hdr, body := doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/typo", sessionCookieName, sess)
	if status != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown API path, got %d: %s", status, body)
	}
	if !strings.Contains(hdr.Get("Content-Type"), "application/json") {
		t.Fatalf("expected a JSON 404, got content-type %q", hdr.Get("Content-Type"))
	}

	// UI shell: CSP with a per-response nonce matching the inline script tag.
	status, hdr, html := doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/", sessionCookieName, sess)
	if status != http.StatusOK {
		t.Fatalf("expected 200 for the UI, got %d", status)
	}
	csp := hdr.Get("Content-Security-Policy")
	m := regexp.MustCompile(`script-src 'nonce-([^']+)'`).FindStringSubmatch(csp)
	if m == nil {
		t.Fatalf("expected a nonce-bearing CSP, got %q", csp)
	}
	nonce := m[1]
	if !strings.Contains(string(html), `<script nonce="`+nonce+`">`) {
		t.Fatalf("the inline script tag must carry the CSP nonce %s", nonce)
	}
	if strings.Contains(string(html), cspNoncePlaceholder) {
		t.Fatalf("the CSP nonce placeholder was not substituted")
	}
	for _, want := range []string{"default-src 'none'", "connect-src 'self'", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'self'"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("CSP missing %q: %s", want, csp)
		}
	}
	if hdr.Get("X-Frame-Options") != "DENY" || hdr.Get("X-Content-Type-Options") != "nosniff" || hdr.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("missing baseline security headers: %+v", hdr)
	}

	// A second response must get a different nonce.
	if _, hdr2, _ := doWithCookie(t, client, http.MethodGet, fx.srv.URL+"/dashboard/", sessionCookieName, sess); hdr2.Get("Content-Security-Policy") == csp {
		t.Fatalf("the CSP nonce was reused across responses")
	}
}

// The per-response nonce is only a real defense while the page carries no
// inline handlers or un-nonceable scripts.
func TestDashboardUIHasNoInlineHandlers(t *testing.T) {
	page := string(uiHTML)
	for _, re := range []*regexp.Regexp{
		regexp.MustCompile(`\son[a-z]+\s*=\s*"`),
		regexp.MustCompile(`javascript:`),
	} {
		if got := re.FindString(page); got != "" {
			t.Fatalf("UI shell contains a CSP-hostile construct %q (matched %s)", got, re)
		}
	}
	// Every <script> tag must be the nonce-bearing one.
	for _, tag := range regexp.MustCompile(`<script[^>]*>`).FindAllString(page, -1) {
		if !strings.Contains(tag, "nonce=") {
			t.Fatalf("script tag without a CSP nonce: %s", tag)
		}
	}
}

// The dashboard table rows are built by string concatenation, so esc() is the
// only thing between an upstream-supplied model ID / probe reason and script
// execution in an authenticated admin origin. Pin both halves: the escape set
// itself, and the fact that upstream-controlled fields go through it.
func TestDashboardUIEscapesUpstreamStrings(t *testing.T) {
	page := string(uiHTML)

	esc := regexp.MustCompile(`const esc = [^\n]*`).FindString(page)
	if esc == "" {
		t.Fatalf("UI defines no esc() helper")
	}
	for _, class := range []string{`&`, `<`, `>`, `"`, `'`} {
		if !strings.Contains(esc, class) {
			t.Fatalf("esc() no longer escapes %s: %s", class, esc)
		}
	}

	dangerous := []string{
		"status_reason", "avatar_url", "base_url", "upstream_model", "requested_model",
		"login", "target", "local_fallback", "pattern", "classifier_model",
	}
	// DOM/event receivers reuse data field names (e.target) but carry no data.
	skipRecv := map[string]bool{"e": true, "ev": true, "event": true, "window": true, "document": true, "this": true}
	for _, field := range dangerous {
		for _, loc := range regexp.MustCompile(`\b(\w+)\.`+field+`\b`).FindAllStringSubmatchIndex(page, -1) {
			if skipRecv[page[loc[2]:loc[3]]] {
				continue
			}
			m := loc[:2]
			before := page[max(0, m[0]-8):m[0]]
			after := page[m[1]:min(len(page), m[1]+12)]
			trimmed := strings.TrimRight(before, " \t")
			escaped := strings.HasSuffix(trimmed, "esc(") || // interpolated through the escape
				strings.HasPrefix(after, ".map(esc)") || // array form: examples.map(esc)
				strings.HasSuffix(trimmed, "if (") // truthiness guard, not interpolation
			if !escaped {
				line := 1 + strings.Count(page[:m[0]], "\n")
				t.Fatalf("UI interpolates .%s without escaping at line %d: ...%s%s...",
					field, line, before, after)
			}
		}
	}
}

// ---------- snapshot correctness (review items 6, 7, 9, 10) ----------

// A provider outage must be reported once, on the provider row — not as one
// "failing model" per discovered model behind it.
func TestDashboardProviderOutageDoesNotFloodHealthView(t *testing.T) {
	var failing atomic.Bool
	models := `{"data":[{"id":"phantom-a"},{"id":"phantom-b"},{"id":"phantom-c"},{"id":"phantom-d"},{"id":"aliased-shadow"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if failing.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
			return
		}
		_, _ = w.Write([]byte(models))
	}))
	t.Cleanup(srv.Close)

	fx := setupDash(t, nil, testDashCfg())
	fx.cfg.Providers["hiddenprov"].BaseURL = srv.URL
	refresh := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		fx.cat.RefreshAll(ctx)
	}
	refresh()

	before := fx.dash.buildState()
	if len(before.Health.Models) != 0 || len(before.Health.Providers) != 0 {
		t.Fatalf("expected a clean health view, got %+v / %+v", before.Health.Models, before.Health.Providers)
	}
	hiddenBefore := 0
	for _, m := range before.Models {
		if m.Provider == "hiddenprov" && !m.Visible {
			hiddenBefore++
		}
	}
	if hiddenBefore < 3 {
		t.Fatalf("fixture expected several hidden discovered models, got %d", hiddenBefore)
	}

	failing.Store(true)
	refresh()

	after := fx.dash.buildState()
	if len(after.Health.Providers) != 1 || after.Health.Providers[0].ID != "hiddenprov" {
		t.Fatalf("expected exactly the provider itself in health.providers, got %+v", after.Health.Providers)
	}
	for _, m := range after.Health.Models {
		if strings.HasPrefix(m.ID, "hiddenprov/phantom-") || m.ID == "hiddenprov/aliased-shadow" {
			t.Fatalf("hidden discovered model %q must not be reported as a failing model", m.ID)
		}
	}
	// Only hiddenprov's configured alias (hiddenprov/shadow) may be reported
	// failing — never the 4 hidden discovered models behind it.
	if len(after.Health.Models) != 1 || after.Health.Models[0].ID != "hiddenprov/shadow" {
		t.Fatalf("expected only the configured alias hiddenprov/shadow failing, got %+v", after.Health.Models)
	}
	if after.Overview.ModelsFailing != 1 {
		t.Fatalf("a provider outage must not mark hidden never-routed models failing, got %d", after.Overview.ModelsFailing)
	}
	hiddenAfter := 0
	for _, m := range after.Models {
		if m.Provider == "hiddenprov" && !m.Visible {
			hiddenAfter++
		}
	}
	if hiddenAfter != hiddenBefore {
		t.Fatalf("expected the hidden rows to survive the outage (stale discovery kept), got %d vs %d", hiddenAfter, hiddenBefore)
	}
}

// base_url may legitimately contain userinfo; the state document may not.
func TestDashboardStateNeverSurfacesSecrets(t *testing.T) {
	fx := setupDash(t, nil, testDashCfg())

	const (
		upstreamKey   = "sk-upstream-SUPERSECRET-000"
		virtualSecret = "vk-virtual-SUPERSECRET-111"
		urlPassword   = "hunter2"
	)
	prov := fx.cfg.Providers["hiddenprov"]
	prov.Keys = []string{upstreamKey}
	prov.BaseURL = fmt.Sprintf("http://user:%s@hidden.example.invalid:9/v1", urlPassword)
	fx.cfg.Providers["urlcreds"] = &config.ProviderConfig{
		Type: "openai-compatible", Dialect: "openai", Local: false,
		BaseURL: "https://other:pw2@creds.example.invalid?debug=1",
		Keys:    []string{"sk-other-secret"},
	}
	fx.cfg.Server.AdminKey = "admin-SUPERSECRET-222"
	fx.cfg.Dashboard.SessionSecret = testSecret
	for _, vk := range fx.cfg.VirtualKeys {
		vk.Key = virtualSecret
	}

	s := fx.dash.buildState()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	body := string(raw)
	for _, secret := range []string{upstreamKey, virtualSecret, "admin-SUPERSECRET-222", testSecret, urlPassword, "pw2", "sk-other-secret", "debug=1"} {
		if strings.Contains(body, secret) {
			t.Fatalf("state leaked %q", secret)
		}
	}
	if v := findProvider(t, s, "hiddenprov").BaseURL; !strings.Contains(v, "hidden.example.invalid") {
		t.Fatalf("expected a still-useful sanitized base_url, got %q", v)
	} else if strings.Contains(v, "user@") {
		t.Fatalf("sanitized base_url still carries userinfo: %q", v)
	}
}

// Fallback counters are recorded per canonical model; they must land on the
// alias row clients actually address, and hidden rows must get metrics too.
func TestDashboardFallbacksAttributedToCanonicalModel(t *testing.T) {
	fx := setupDash(t, nil, testDashCfg())

	fx.tel.RecordFallback("llamacpp[yoshi]/qwen3.8-vl", "openai/gpt-5-mini", "502")
	fx.tel.RecordDecision(telemetry.DecisionRecord{
		Timestamp: time.Now(), RequestID: "r1", VirtualKeyID: "dev-full",
		RequestedModel: "hiddenprov/phantom-a", UpstreamProvider: "hiddenprov",
		UpstreamModel: "phantom-a", StatusCode: 500, DurationMs: 120,
	})

	s := fx.dash.buildState()
	alias := findModel(t, s, "llamacpp[yoshi]/qwen3.8-vl")
	if alias.Metrics == nil || alias.Metrics.Fallbacks != 1 {
		t.Fatalf("expected the fallback attributed to the alias row, got %+v", alias.Metrics)
	}
	raw := findModel(t, s, "llamacpp[yoshi]/qwen3.8-vl-unsloth-ud")
	if raw.Metrics != nil && raw.Metrics.Fallbacks != 0 {
		t.Fatalf("the fallback must not be attributed to the raw upstream row, got %+v", raw.Metrics)
	}
	hidden := findModel(t, s, "hiddenprov/phantom-a")
	if hidden.Visible {
		t.Fatalf("expected phantom-a to stay hidden in this fixture")
	}
	if hidden.Metrics == nil || hidden.Metrics.Requests != 1 || hidden.Metrics.Errors != 1 {
		t.Fatalf("expected metrics on the hidden row too, got %+v", hidden.Metrics)
	}
}

// LOCAL-CAPABLE means "a :local-only request still has a local candidate" —
// strictly weaker than LOCAL. Pinning the semantics here keeps the badge, the
// legend, and the predicate from drifting apart again.
func TestDashboardVirtualModelLocalCapableSemantics(t *testing.T) {
	fx := setupDash(t, nil, testDashCfg())
	s := fx.dash.buildState()

	if findVM(t, s, "virtual/review").LocalCapable {
		t.Fatalf("virtual/review has no local target at all and must not be local-capable")
	}
	if !findVM(t, s, "virtual/fast").LocalCapable {
		t.Fatalf("virtual/fast's primary is a local provider and should be local-capable")
	}

	// A cloud-primary route whose only local option is a fallback IS
	// local-capable: that is why the UI must not render it as LOCAL.
	snap := &router.Snapshot{
		Cfg: fx.cfg,
		VirtualModels: map[string]*config.VirtualModel{
			"virtual/cloud-with-local": {
				Type: "simple",
				Route: &config.RouteSpec{
					Target:        "anthropic/claude-opus-5-5",
					LocalFallback: "llamacpp[yoshi]/qwen3.8-flash",
				},
			},
			// A complex model whose classifier has no local option is not
			// local-capable even when its catch_all is local (mirrors the
			// router's :local-only pruning, which refuses the model outright).
			"virtual/no-local-clf": {
				Type:       "complex",
				Classifier: &config.RouteSpec{Target: "openai/gpt-5-nano"},
				CatchAll:   &config.RouteSpec{Target: "llamacpp[yoshi]/qwen3.8-flash"},
			},
		},
	}
	if !snap.VirtualModelLocalCapable("virtual/cloud-with-local") {
		t.Fatalf("expected local-capable for a route with a local_fallback")
	}
	if snap.VirtualModelLocalCapable("virtual/no-local-clf") {
		t.Fatalf("a complex model with a cloud-only classifier must not be local-capable")
	}

	// A virtual cycle must terminate: the visited set is threaded through the
	// traversal rather than reset per call.
	cyclicSnap := &router.Snapshot{
		Cfg: fx.cfg,
		VirtualModels: map[string]*config.VirtualModel{
			"cyc/a": {Type: "simple", Route: &config.RouteSpec{Target: "cyc/b"}},
			"cyc/b": {Type: "simple", Route: &config.RouteSpec{Target: "cyc/a"}},
		},
	}
	done := make(chan bool, 1)
	go func() {
		done <- cyclicSnap.VirtualModelLocalCapable("cyc/a")
	}()
	select {
	case got := <-done:
		if got {
			t.Fatalf("a pure cycle of virtual models has no local target")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("VirtualModelLocalCapable did not terminate on a virtual cycle")
	}
}

// ---------- metrics (review item 4) ----------

func TestDashboardQuantileOverflowIsLowerBound(t *testing.T) {
	// Ten 45s observations against the old prometheus.DefBuckets shape (top
	// bucket 10s) used to report "no data" — precisely when an operator looks.
	oldShape := &dto.Histogram{
		SampleCount: u64(10),
		Bucket:      buckets([]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}, []uint64{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}),
	}
	v, ok, lower := histogramQuantile(oldShape, 0.95)
	if !ok || !lower {
		t.Fatalf("expected a lower-bound quantile for samples above the top bucket, got v=%v ok=%v lower=%v", v, ok, lower)
	}
	if v != 10 {
		t.Fatalf("expected the highest finite bound (10s), got %v", v)
	}

	// The widened production buckets keep ordinary long completions inside the
	// histogram, and still bound the pathological case.
	widened := []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60, 90, 120, 300, 600}
	inRange := &dto.Histogram{SampleCount: u64(10), Bucket: buckets(widened, cumFor(widened, 45))}
	if v, ok, lower := histogramQuantile(inRange, 0.95); !ok || lower || v < 30 || v > 60 {
		t.Fatalf("expected a 45s-class p95 inside the widened buckets, got v=%v ok=%v lower=%v", v, ok, lower)
	}
	past := &dto.Histogram{SampleCount: u64(4), Bucket: buckets(widened, cumFor(widened, 700))}
	if v, ok, lower := histogramQuantile(past, 0.95); !ok || !lower || v != 600 {
		t.Fatalf("expected a 600s lower bound for observations past the top bucket, got v=%v ok=%v lower=%v", v, ok, lower)
	}

	// A genuine sub-millisecond result must survive: the old `q > 0` guard
	// discarded real values, and int64 truncation then rendered them as 0.
	// Reaching this through extractMetrics keeps the millisecond conversion in
	// the assertion (a 0.75ms interpolated p50 must report 1ms, not 0ms).
	fast := &dto.Histogram{SampleCount: u64(1), Bucket: buckets([]float64{0.0015}, []uint64{1})}
	v, ok, lower = histogramQuantile(fast, 0.5)
	if !ok || lower || v <= 0 {
		t.Fatalf("expected the sub-millisecond quantile preserved, got v=%v ok=%v lower=%v", v, ok, lower)
	}
	if ms := msFromSeconds(v); ms != 1 {
		t.Fatalf("expected 0.75ms to round to 1ms (truncation reported 0ms), got %dms", ms)
	}
	if ms := msFromSeconds(0.9996); ms != 1000 {
		t.Fatalf("expected 999.6ms to round to 1000ms, got %dms", ms)
	}

	if _, ok, _ := histogramQuantile(&dto.Histogram{SampleCount: u64(0)}, 0.5); ok {
		t.Fatalf("an empty histogram must report no data")
	}
	if _, ok, _ := histogramQuantile(&dto.Histogram{SampleCount: u64(3)}, 0.5); ok {
		t.Fatalf("a histogram without buckets must report no data rather than 0ms")
	}
}

// Through buildState, a slow model must show a latency column rather than "—".
func TestDashboardSlowModelKeepsLatencyColumns(t *testing.T) {
	fx := setupDash(t, nil, testDashCfg())
	fx.tel.RecordDecision(telemetry.DecisionRecord{
		Timestamp: time.Now(), RequestID: "slow", VirtualKeyID: "dev-full",
		RequestedModel: "vllm[iapetus]/qwen3.8-7b", UpstreamProvider: "vllm[iapetus]",
		UpstreamModel: "qwen3.8-7b", StatusCode: 200, DurationMs: 45_000, TTFTMs: 40_000,
	})
	mm := findModel(t, fx.dash.buildState(), "vllm[iapetus]/qwen3.8-7b").Metrics
	if mm == nil || mm.P95Ms == nil || mm.TTFTP99Ms == nil {
		t.Fatalf("expected latency quantiles for a slow model, got %+v", mm)
	}
	if *mm.P95Ms < 30_000 || *mm.TTFTP99Ms < 30_000 {
		t.Fatalf("expected 40-45s observations reflected in the quantiles, got p95=%d ttft_p99=%d", *mm.P95Ms, *mm.TTFTP99Ms)
	}
}

// ---------- helpers ----------

func u64(n uint64) *uint64 { return &n }

func buckets(bounds []float64, cums []uint64) []*dto.Bucket {
	out := make([]*dto.Bucket, 0, len(bounds))
	for i, b := range bounds {
		bb, cc := b, cums[i]
		out = append(out, &dto.Bucket{UpperBound: &bb, CumulativeCount: &cc})
	}
	return out
}

// cumFor returns cumulative counts for `bounds` with `count` observations all
// landing in the first bucket whose upper bound is >= value.
func cumFor(bounds []float64, value float64) []uint64 {
	out := make([]uint64, len(bounds))
	start := 0
	for i, b := range bounds {
		if b < value {
			start = i + 1
		}
	}
	for i := range out {
		if i >= start {
			out[i] = 10
		}
	}
	return out
}
