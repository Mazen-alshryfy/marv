package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/control"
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
	if st, _, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, session); st != http.StatusOK {
		t.Fatalf("expected 200 before logout, got %d", st)
	}

	req, _ := http.NewRequest(http.MethodPost, fx.srv.URL+"/dashboard/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	resp.Body.Close()

	if st, _, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, session); st != http.StatusUnauthorized {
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
	if st, _, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, session); st != http.StatusOK {
		t.Fatalf("expected 200 before the allow-list edit, got %d", st)
	}

	fx.dash.setConfig(func(c *config.DashboardConfig) { c.AllowedUsers = []string{"someone-else"} })
	if st, _, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, session); st != http.StatusUnauthorized {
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
	if st, _, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, session); st != http.StatusUnauthorized {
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
	if st, _, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, stale); st != http.StatusUnauthorized {
		t.Fatalf("expected 401 for a session older than session_ttl, got %d", st)
	}

	noSource, _ := fx.dash.cookies.sealSession(sessionPayload{Login: "alice", IAT: now, EXP: now + 3600})
	if st, _, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, noSource); st != http.StatusUnauthorized {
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
	status, hdr, body := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/typo", sessionCookieName, sess)
	if status != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown API path, got %d: %s", status, body)
	}
	if !strings.Contains(hdr.Get("Content-Type"), "application/json") {
		t.Fatalf("expected a JSON 404, got content-type %q", hdr.Get("Content-Type"))
	}

	// UI shell: CSP with a per-response nonce matching the inline script tag.
	status, hdr, html := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/", sessionCookieName, sess)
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
	if _, hdr2, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/", sessionCookieName, sess); hdr2.Get("Content-Security-Policy") == csp {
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

	// Real rendered string fields from StateView and SessionView.
	dangerous := []string{
		"id", "name", "status_reason", "avatar", "html_url", "login",
		"target", "local_fallback", "signals", "examples", "when", "scope",
		"reason", "virtual_model", "class_name", "match", "as",
		"engine", "type", "dialect", "dialects", "catch_all",
		"response_model_mode", "escalation_policy", "ttl", "allowed_models",
		"passthrough",
	}
	// DOM/event/element receivers reuse data field names (e.target, el.id) but
	// carry no upstream data.
	skipRecv := map[string]bool{
		"e": true, "ev": true, "event": true, "window": true, "document": true,
		"this": true, "active": true, "dataset": true, "tr": true, "btn": true,
	}
	for _, field := range dangerous {
		for _, loc := range regexp.MustCompile(`\b(\w+)\.`+field+`\b`).FindAllStringSubmatchIndex(page, -1) {
			if skipRecv[page[loc[2]:loc[3]]] {
				continue
			}
			m := loc[:2]
			before := page[max(0, m[0]-28):m[0]]
			after := page[m[1]:min(len(page), m[1]+20)]
			trimmedBefore := strings.TrimRight(before, " \t")
			trimmedAfter := strings.TrimLeft(after, " \t")
			safe := strings.HasSuffix(trimmedBefore, "esc(") ||
				strings.HasSuffix(trimmedBefore, "safeHTTPS(") ||
				strings.HasSuffix(trimmedBefore, "if (") ||
				strings.HasSuffix(trimmedBefore, "&&") ||
				(strings.HasSuffix(trimmedBefore, "(") && strings.HasPrefix(trimmedAfter, "?")) ||
				strings.HasSuffix(trimmedBefore, "[") || // map lookup: vmByID[m.id]
				strings.HasSuffix(trimmedBefore, ".has(") || // expanded.has(m.id)
				strings.HasSuffix(trimmedBefore, ".delete(") ||
				strings.HasSuffix(trimmedBefore, ".add(") ||
				strings.HasPrefix(trimmedAfter, ".map(esc)") ||
				strings.HasPrefix(trimmedAfter, ".toLowerCase()") ||
				strings.HasPrefix(trimmedAfter, ".length") ||
				strings.HasPrefix(trimmedAfter, "===") ||
				strings.HasPrefix(trimmedAfter, "!==") ||
				strings.HasPrefix(trimmedAfter, "&&") ||
				strings.HasPrefix(trimmedAfter, "?") ||
				strings.HasPrefix(trimmedAfter, "] =") ||
				strings.Contains(trimmedBefore, `routeBlock("class " +`) ||
				strings.Contains(trimmedBefore, `routeBlock("catch_all",`) ||
				(strings.Contains(trimmedBefore, "esc(") && strings.HasPrefix(trimmedAfter, "||"))
			if !safe {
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
	fx.cfg.Providers["hiddenprov"].Endpoint.BaseURL = srv.URL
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
	prov.Endpoint.BaseURL = fmt.Sprintf("http://user:%s@hidden.example.invalid:9/v1", urlPassword)
	fx.cfg.Providers["urlcreds"] = &config.ProviderConfig{
		Endpoint: config.ProviderEndpoint{
			Dialects: []string{"openai"},
			BaseURL:  "https://other:pw2@creds.example.invalid?debug=1",
		},
		Local: false,
		Keys:  []string{"sk-other-secret"},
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

// ---------- round 2 regression tests ----------

func TestDashboardMultiOrgSelectiveRevocationAndMaxTTL(t *testing.T) {
	cfg := testDashCfg()
	cfg.AllowedUsers = nil
	cfg.AllowedOrgs = []string{"orgA", "orgB"}
	cfg.SessionTTL = config.Duration{Duration: 12 * time.Hour}

	ghA := newFakeGitHub(t, ghLogin{login: "alice", memberships: map[string]string{"orgA": "active"}}, "read:org")
	fx := setupDash(t, ghA, cfg)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	fx.dash.setClock(func() time.Time { return now })
	client := noRedirectClient()

	stA, sessA := loginAndCallbackCapture(t, fx, client)
	if stA != http.StatusFound || sessA == "" {
		t.Fatalf("expected orgA login to succeed, got status=%d", stA)
	}
	// Also log in a second user via orgB.
	ghB := newFakeGitHub(t, ghLogin{login: "bob", memberships: map[string]string{"orgB": "active"}}, "read:org")
	fx.dash.setGitHubEndpoints(ghB.oauthURL, ghB.apiURL)
	stB, sessB := loginAndCallbackCapture(t, fx, client)
	if stB != http.StatusFound || sessB == "" {
		t.Fatalf("expected orgB login to succeed, got status=%d", stB)
	}

	// Removing orgA from allowed_orgs while keeping orgB must cut off alice's
	// orgA session immediately while bob's orgB session continues working.
	fx.dash.setConfig(func(c *config.DashboardConfig) { c.AllowedOrgs = []string{"orgB"} })
	if st, _, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, sessA); st != http.StatusUnauthorized {
		t.Fatalf("expected 401 for orgA session after removing orgA, got %d", st)
	}
	if st, _, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, sessB); st != http.StatusOK {
		t.Fatalf("expected 200 for orgB session while orgB remains allowed, got %d", st)
	}

	// orgSessionMaxTTL (1h) must be enforced on verify against IAT even if a
	// sealed cookie carries a longer EXP (and session_ttl is 12h).
	forgedLongOrg, err := fx.dash.cookies.sealSession(sessionPayload{
		Login: "bob", JTI: "jti-forged-org", Via: "org", Org: "orgB",
		IAT: now.Add(-61 * time.Minute).Unix(),
		EXP: now.Add(5 * time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("seal forged org session: %v", err)
	}
	if st, _, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, forgedLongOrg); st != http.StatusUnauthorized {
		t.Fatalf("expected 401 when org session exceeds orgSessionMaxTTL on verify, got %d", st)
	}
}

func TestDashboardCookieSealerFailClosed(t *testing.T) {
	for _, bad := range []string{"", "   ", "not-valid-base64!!!", "c2hvcnQ="} {
		if _, err := newCookieSealer(bad); err == nil {
			t.Fatalf("expected newCookieSealer(%q) to fail closed, got nil error", bad)
		}
	}

	// Trimmed and whitespace-padded base64 secrets must derive the exact same key.
	s1, err := newCookieSealer(testSecret)
	if err != nil {
		t.Fatalf("newCookieSealer(trimmed): %v", err)
	}
	s2, err := newCookieSealer("  " + testSecret + "\n")
	if err != nil {
		t.Fatalf("newCookieSealer(padded): %v", err)
	}
	tok, err := s1.sealSession(sessionPayload{Login: "alice", JTI: "j1", Via: "user", IAT: 1, EXP: 2})
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if got, err := s2.openSession(tok); err != nil || got.Login != "alice" {
		t.Fatalf("expected trimmed and padded secrets to match, got %+v err=%v", got, err)
	}
}

func TestDashboardMetricsStatusZeroAndNoAliasDoubleCounting(t *testing.T) {
	fx := setupDash(t, nil, testDashCfg())

	// status=0 records transport/dial/TTFT-timeout failures before an HTTP
	// status was received; it must increment BOTH Requests and Errors.
	fx.tel.RecordDecision(telemetry.DecisionRecord{
		Timestamp: time.Now(), RequestID: "r-net-err", VirtualKeyID: "dev-full",
		RequestedModel: "vllm[iapetus]/qwen3.8-7b", UpstreamProvider: "vllm[iapetus]",
		UpstreamModel: "qwen3.8-7b", StatusCode: 0, DurationMs: 500,
	})
	// Traffic served by an aliased upstream model must appear ONLY on the alias
	// row, never duplicated onto the absorbed raw upstream row.
	fx.tel.RecordDecision(telemetry.DecisionRecord{
		Timestamp: time.Now(), RequestID: "r-alias", VirtualKeyID: "dev-full",
		RequestedModel: "llamacpp[yoshi]/qwen3.8-vl", UpstreamProvider: "llamacpp[yoshi]",
		UpstreamModel: "qwen3.8-vl-unsloth-ud", StatusCode: 200, DurationMs: 300,
	})

	s := fx.dash.buildState()
	vllm := findModel(t, s, "vllm[iapetus]/qwen3.8-7b")
	if vllm.Metrics == nil || vllm.Metrics.Requests != 1 || vllm.Metrics.Errors != 1 {
		t.Fatalf("expected status=0 failure to count as 1 request & 1 error, got %+v", vllm.Metrics)
	}
	alias := findModel(t, s, "llamacpp[yoshi]/qwen3.8-vl")
	if alias.Metrics == nil || alias.Metrics.Requests != 1 {
		t.Fatalf("expected alias row to carry upstream metrics, got %+v", alias.Metrics)
	}
	raw := findModel(t, s, "llamacpp[yoshi]/qwen3.8-vl-unsloth-ud")
	if raw.Metrics != nil {
		t.Fatalf("absorbed raw upstream row must not duplicate alias metrics, got %+v", raw.Metrics)
	}
}

func TestDashboardSnapshotEdgeCases(t *testing.T) {
	t.Run("missingCapabilities handles nil caps without panicking", func(t *testing.T) {
		gaps := missingCapabilities("openai", nil)
		if len(gaps) != 8 {
			t.Fatalf("expected 8 missing attrs for nil caps, got %d: %+v", len(gaps), gaps)
		}
		llamaGaps := missingCapabilities("llamacpp", nil)
		if len(llamaGaps) != 8 {
			t.Fatalf("expected 8 missing attrs for llamacpp nil caps, got %d", len(llamaGaps))
		}
	})

	// A model known to have no reasoning support cannot declare thinking levels:
	// flagging a gap there would be un-clearable noise for operators.
	t.Run("missingCapabilities skips thinking_levels when reasoning is off", func(t *testing.T) {
		no, yes := false, true
		off := missingCapabilities("openai", &config.Capabilities{Reasoning: &no})
		for _, g := range off {
			if g.Name == "thinking_levels" {
				t.Fatalf("reasoning:false must not report a thinking_levels gap: %+v", off)
			}
		}
		// Unknown or true reasoning still reports it when unset.
		trueCaps := missingCapabilities("openai", &config.Capabilities{Reasoning: &yes})
		found := false
		for _, g := range trueCaps {
			if g.Name == "thinking_levels" {
				found = true
			}
		}
		if !found {
			t.Fatalf("reasoning:true with unset levels must report the gap: %+v", trueCaps)
		}
		// Reasoning set but off does clear it even though other fields are unset.
		offFull := missingCapabilities("openai", &config.Capabilities{Reasoning: &no, Vision: &no})
		for _, g := range offFull {
			if g.Name == "thinking_levels" {
				t.Fatalf("reasoning:false must suppress the gap regardless of other attrs: %+v", offFull)
			}
		}
	})

	t.Run("0-hit failing alias stays visible and enters Health.Models", func(t *testing.T) {
		srv := fakeProvider(t, `{"data":[{"id":"unrelated-model"}]}`)
		cfg := &config.Config{
			Version: 2,
			Server: config.ServerConfig{
				Listen: ":8080", MaxNestingDepth: 3, ResponseModelMode: "requested",
				AllowAnonymous: true,
				Timeouts:       config.TimeoutConfig{HealthCheck: config.Duration{Duration: 2 * time.Second}},
			},
			Providers: map[string]*config.ProviderConfig{
				"remote": {
					Endpoint: config.ProviderEndpoint{Dialects: []string{"openai"}, BaseURL: srv.URL},
					Local:    false, Keys: []string{"k"},
					Aliases: []config.AliasRule{{Match: "expected-model*", As: "expected"}},
				},
			},
		}
		if err := config.Validate(cfg); err != nil {
			t.Fatalf("validate: %v", err)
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
		dash, err := New(testDashCfg(), cat, rt, nil, nil, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatalf("dashboard: %v", err)
		}
		s := dash.buildState()
		alias := findModel(t, s, "remote/expected")
		if !alias.Aliased || !alias.Visible || alias.Exposed || alias.Status != "unhealthy" {
			t.Fatalf("expected 0-hit alias to be aliased+visible+unhealthy, got %+v", alias)
		}
		if s.Overview.ModelsFailing != 1 || len(s.Health.Models) != 1 || s.Health.Models[0].ID != "remote/expected" {
			t.Fatalf("expected 0-hit alias in Health.Models, got overview=%+v health=%+v", s.Overview, s.Health.Models)
		}
	})

	t.Run("StatusUnknown provider is excluded from Health.Providers", func(t *testing.T) {
		cfg := loadFixture(t)
		cat, err := catalog.New(cfg, nil)
		if err != nil {
			t.Fatalf("catalog: %v", err)
		}
		// Do NOT call RefreshAll: providers start at StatusUnknown.
		rt, err := router.New(cfg, cat, nil)
		if err != nil {
			t.Fatalf("router: %v", err)
		}
		dash, err := New(testDashCfg(), cat, rt, nil, nil, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatalf("dashboard: %v", err)
		}
		s := dash.buildState()
		if len(s.Health.Providers) != 0 {
			t.Fatalf("unprobed StatusUnknown providers must not appear in Health.Providers, got %+v", s.Health.Providers)
		}
	})

	t.Run("buildState purges expired control override before reading router snapshot", func(t *testing.T) {
		fx := setupDash(t, nil, testDashCfg())
		st0 := fx.mgr.State()
		if _, err := fx.mgr.UpdateRoute(context.Background(), control.UpdateRouteRequest{
			VirtualModel: "virtual/fast", Target: "anthropic/claude-opus-5-5",
			TTL: "15ms", ExpectedVersion: st0.Version,
		}, "test", ""); err != nil {
			t.Fatalf("update route: %v", err)
		}
		time.Sleep(30 * time.Millisecond)
		s := fx.dash.buildState()
		if len(s.Health.Overrides) != 0 {
			t.Fatalf("expected expired override purged, got %+v", s.Health.Overrides)
		}
		vm := findVM(t, s, "virtual/fast")
		if vm.Route.Overridden || vm.Route.Target != "vllm[iapetus]/qwen3.8-7b" {
			t.Fatalf("expected router snapshot to reflect reverted route after purge, got %+v", vm.Route)
		}
	})
}

type errRoundTripper struct{ err error }

func (e errRoundTripper) RoundTrip(*http.Request) (*http.Response, error) { return nil, e.err }

type bodyErrRoundTripper struct {
	status int
	err    error
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }
func (f failingReader) Close() error             { return nil }

func (b bodyErrRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: b.status,
		Body:       failingReader{err: b.err},
		Header:     make(http.Header),
	}, nil
}

func TestDashboardAuthAndRouteHardeningEdgeCases(t *testing.T) {
	client := noRedirectClient()

	t.Run("deny clears pending cookie", func(t *testing.T) {
		gh := newFakeGitHub(t, ghLogin{login: "mallory"}, "")
		fx := setupDash(t, gh, testDashCfg())
		resp, err := client.Get(fx.srv.URL + "/dashboard/login")
		if err != nil {
			t.Fatalf("login: %v", err)
		}
		resp.Body.Close()
		pending, _ := cookieValue(resp, pendingCookieName)
		req, _ := http.NewRequest(http.MethodGet, fx.srv.URL+"/dashboard/auth/callback?state=WRONG&code=x", nil)
		req.AddCookie(&http.Cookie{Name: pendingCookieName, Value: pending})
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("callback: %v", err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", res.StatusCode)
		}
		cleared := false
		for _, c := range res.Cookies() {
			if c.Name == pendingCookieName && c.MaxAge < 0 {
				cleared = true
			}
		}
		if !cleared {
			t.Fatalf("expected deny() to clear pending cookie, cookies=%+v", res.Cookies())
		}
	})

	t.Run("multi-org fallback succeeds past earlier org 403", func(t *testing.T) {
		cfg := testDashCfg()
		cfg.AllowedUsers = nil
		cfg.AllowedOrgs = []string{"org-unapproved", "org-ok"}
		gh := newFakeGitHub(t, ghLogin{
			login:       "carol",
			orgErrors:   map[string]int{"org-unapproved": http.StatusForbidden},
			memberships: map[string]string{"org-ok": "active"},
		}, "read:org")
		fx := setupDash(t, gh, cfg)
		st, sess := loginAndCallbackCapture(t, fx, client)
		if st != http.StatusFound || sess == "" {
			t.Fatalf("expected login to succeed via org-ok despite 403 on org-unapproved, got status=%d", st)
		}
		if st2, _, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, sess); st2 != http.StatusOK {
			t.Fatalf("expected 200 with org-ok session, got %d", st2)
		}
	})

	t.Run("orgMembershipActive returns read error even on 404 status", func(t *testing.T) {
		wantErr := errors.New("connection reset")
		gc := newGitHubClient("c", "s", &http.Client{Transport: bodyErrRoundTripper{status: http.StatusNotFound, err: wantErr}})
		if _, err := gc.orgMembershipActive(context.Background(), "tok", "acme"); !errors.Is(err, wantErr) {
			t.Fatalf("expected body read error %v, got %v", wantErr, err)
		}
		gc2 := newGitHubClient("c", "s", &http.Client{Transport: errRoundTripper{err: wantErr}})
		if _, err := gc2.orgMembershipActive(context.Background(), "tok", "acme"); !errors.Is(err, wantErr) {
			t.Fatalf("expected transport error %v, got %v", wantErr, err)
		}
	})

	t.Run("non-https avatar_url and html_url are stripped", func(t *testing.T) {
		gh := newFakeGitHub(t, ghLogin{
			login:     "alice",
			avatarURL: "http://insecure.example/a.png",
			htmlURL:   "javascript:alert(1)",
		}, "")
		fx := setupDash(t, gh, testDashCfg())
		st, sess := loginAndCallbackCapture(t, fx, client)
		if st != http.StatusFound || sess == "" {
			t.Fatalf("expected login success, got %d", st)
		}
		st2, _, body := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/session", sessionCookieName, sess)
		if st2 != http.StatusOK {
			t.Fatalf("expected 200 session, got %d", st2)
		}
		var view SessionView
		if err := json.Unmarshal(body, &view); err != nil {
			t.Fatalf("unmarshal session: %v", err)
		}
		if view.Avatar != "" || view.HTMLURL != "" {
			t.Fatalf("expected non-https avatar/html_url stripped, got %+v", view)
		}
	})

	t.Run("route hygiene, Allow header, security headers, and logout CSRF protection", func(t *testing.T) {
		fx := setupDash(t, nil, testDashCfg())
		sess, err := fx.dash.cookies.sealSession(sessionPayload{
			Login: "alice", JTI: "jti-route", Via: "user",
			IAT: time.Now().Unix(), EXP: time.Now().Add(time.Hour).Unix(),
		})
		if err != nil {
			t.Fatalf("seal: %v", err)
		}

		// GET /dashboard redirects to /dashboard/ with security headers.
		st, hdr, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard", sessionCookieName, sess)
		if st != http.StatusFound || hdr.Get("Location") != "/dashboard/" {
			t.Fatalf("expected GET /dashboard -> 302 /dashboard/, got %d %q", st, hdr.Get("Location"))
		}
		if hdr.Get("X-Frame-Options") != "DENY" {
			t.Fatalf("expected security headers on /dashboard redirect, got %+v", hdr)
		}

		// GET /dashboard/bogus returns 404 (not 200 HTML) with security headers.
		st, hdr, _ = do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/bogus", sessionCookieName, sess)
		if st != http.StatusNotFound {
			t.Fatalf("expected 404 for /dashboard/bogus, got %d", st)
		}
		if hdr.Get("X-Frame-Options") != "DENY" || hdr.Get("Cache-Control") != "no-store" {
			t.Fatalf("expected security headers on 404, got %+v", hdr)
		}

		// PUT /dashboard/logout returns 405 with Allow: POST (not GET, HEAD, POST).
		st, hdr, _ = do(t, client, http.MethodPut, fx.srv.URL+"/dashboard/logout", sessionCookieName, sess)
		if st != http.StatusMethodNotAllowed {
			t.Fatalf("expected 405 for PUT /dashboard/logout, got %d", st)
		}
		if allow := hdr.Get("Allow"); allow != http.MethodPost {
			t.Fatalf("expected Allow: POST for PUT /dashboard/logout, got %q", allow)
		}
		if hdr.Get("X-Frame-Options") != "DENY" {
			t.Fatalf("expected security headers on 405, got %+v", hdr)
		}

		// POST /dashboard/api/state returns 405 with security headers.
		st, hdr, _ = do(t, client, http.MethodPost, fx.srv.URL+"/dashboard/api/state", sessionCookieName, sess)
		if st != http.StatusMethodNotAllowed {
			t.Fatalf("expected 405 for POST /dashboard/api/state, got %d", st)
		}
		if hdr.Get("X-Frame-Options") != "DENY" {
			t.Fatalf("expected security headers on API 405, got %+v", hdr)
		}

		// Cross-site / sibling-subdomain POST /dashboard/logout rejected with 403.
		for _, tc := range []struct {
			name   string
			header string
			val    string
		}{
			{"cross-site Sec-Fetch-Site", "Sec-Fetch-Site", "cross-site"},
			{"same-site sibling subdomain", "Sec-Fetch-Site", "same-site"},
			{"foreign Origin", "Origin", "https://evil.example"},
		} {
			req, _ := http.NewRequest(http.MethodPost, fx.srv.URL+"/dashboard/logout", nil)
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sess})
			req.Header.Set(tc.header, tc.val)
			res, err := client.Do(req)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusForbidden {
				t.Fatalf("%s: expected 403 CSRF rejection, got %d", tc.name, res.StatusCode)
			}
			if res.Header.Get("X-Frame-Options") != "DENY" {
				t.Fatalf("%s: expected security headers on 403, got %+v", tc.name, res.Header)
			}
		}
		// Session must still be valid after rejected CSRF logout attempts.
		if st, _, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, sess); st != http.StatusOK {
			t.Fatalf("rejected CSRF logout must not revoke session, got %d", st)
		}

		// Same-origin POST /dashboard/logout succeeds and revokes the session.
		req, _ := http.NewRequest(http.MethodPost, fx.srv.URL+"/dashboard/logout", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sess})
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("same-origin logout: %v", err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusFound {
			t.Fatalf("expected 302 on same-origin logout, got %d", res.StatusCode)
		}
		if st, _, _ := do(t, client, http.MethodGet, fx.srv.URL+"/dashboard/api/state", sessionCookieName, sess); st != http.StatusUnauthorized {
			t.Fatalf("expected session revoked after same-origin logout, got %d", st)
		}
	})
}
