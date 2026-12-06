package dashboard

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/control"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

// Dashboard is the read-only SSO admin dashboard. It is mounted on the
// isolated admin listener under /dashboard/ and exposes no mutation surface.
type Dashboard struct {
	cfgMu        sync.RWMutex
	cfg          config.DashboardConfig
	buildVersion string
	clock        func() time.Time
	cookies      *cookieSealer
	revoked      *revokedSessions
	github       *githubClient
	catalog      *catalog.Catalog
	router       *router.Router
	telemetry    *telemetry.Collector
	control      *control.Manager
	logger       *slog.Logger
}

const develBuildVersion = "(devel)"

func defaultBuildVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := strings.TrimSpace(bi.Main.Version); v != "" {
			return v
		}
	}
	return develBuildVersion
}

// SetBuildVersion overrides the reported marv binary version (e.g. from -ldflags).
// It must be called before the dashboard serves requests.
func (d *Dashboard) SetBuildVersion(v string) {
	if trimmed := strings.TrimSpace(v); trimmed != "" {
		d.buildVersion = trimmed
	}
}

// New constructs the dashboard for an enabled dashboard config. control may be
// nil (override markers are then omitted).
func New(cfg config.DashboardConfig, cat *catalog.Catalog, rt *router.Router, tel *telemetry.Collector, mgr *control.Manager, logger *slog.Logger) (*Dashboard, error) {
	cookies, err := newCookieSealer(cfg.SessionSecret)
	if err != nil {
		return nil, fmt.Errorf("init dashboard session crypto: %w", err)
	}
	if logger == nil {
		logger = slog.Default()
	}
	d := &Dashboard{
		cfg:          cfg,
		buildVersion: defaultBuildVersion(),
		clock:        time.Now,
		cookies:      cookies,
		github:       newGitHubClient(cfg.GitHub.ClientID, cfg.GitHub.ClientSecret, &http.Client{Timeout: 15 * time.Second}),
		catalog:      cat,
		router:       rt,
		telemetry:    tel,
		control:      mgr,
		logger:       logger,
	}
	d.revoked = newRevokedSessions(d.now)
	return d, nil
}

func (d *Dashboard) now() time.Time {
	d.cfgMu.RLock()
	fn := d.clock
	d.cfgMu.RUnlock()
	if fn == nil {
		return time.Now()
	}
	return fn()
}

// setClock overrides the clock used for cookie/session timestamps (tests only).
func (d *Dashboard) setClock(fn func() time.Time) {
	d.cfgMu.Lock()
	d.clock = fn
	d.cfgMu.Unlock()
}

func (d *Dashboard) config() config.DashboardConfig {
	d.cfgMu.RLock()
	defer d.cfgMu.RUnlock()
	return d.cfg
}

// setConfig updates the dashboard config (tests only).
func (d *Dashboard) setConfig(fn func(*config.DashboardConfig)) {
	d.cfgMu.Lock()
	defer d.cfgMu.Unlock()
	fn(&d.cfg)
}

// setGitHubEndpoints overrides both GitHub bases (tests only): the OAuth web
// base used for the token exchange and the REST API base used for /user*.
func (d *Dashboard) setGitHubEndpoints(oauthBase, apiBase string) {
	d.github.oauthBase = strings.TrimSuffix(oauthBase, "/")
	d.github.apiBase = strings.TrimSuffix(apiBase, "/")
}

// cspNoncePlaceholder is replaced with a per-response nonce when the UI shell
// is served; the same value is published in the Content-Security-Policy header.
const cspNoncePlaceholder = "__MARV_CSP_NONCE__"

// RegisterRoutes mounts the dashboard's dedicated sub-mux on the admin-plane
// mux under /dashboard and /dashboard/. Wrapping the sub-mux once in
// securityHeaders ensures every dashboard response — including mux-generated
// 404/405/redirect responses — carries the baseline security headers.
func (d *Dashboard) RegisterRoutes(mux *http.ServeMux) {
	h := d.handler()
	mux.Handle("/dashboard", h)
	mux.Handle("/dashboard/", h)
}

func (d *Dashboard) handler() http.Handler {
	sub := http.NewServeMux()
	cop := http.NewCrossOriginProtection()
	if base := strings.TrimSuffix(strings.TrimSpace(d.config().BaseURL), "/"); base != "" {
		_ = cop.AddTrustedOrigin(base)
	}

	sub.HandleFunc("GET /dashboard", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/dashboard/", http.StatusFound)
	})
	sub.HandleFunc("GET /dashboard/{$}", d.requireAuth(d.handleIndex))
	sub.HandleFunc("GET /dashboard/login", d.startLogin)
	sub.HandleFunc("GET /dashboard/auth/callback", d.completeLogin)
	sub.Handle("POST /dashboard/logout", cop.Handler(http.HandlerFunc(d.logout)))
	sub.HandleFunc("GET /dashboard/api/state", d.requireAuth(d.handleState))
	sub.HandleFunc("GET /dashboard/api/session", d.requireAuth(d.handleSession))
	sub.HandleFunc("GET /dashboard/api/", d.requireAuth(d.handleAPINotFound))
	return d.securityHeaders(sub)
}

// securityHeaders adds the baseline response headers for every dashboard
// response. The CSP is the important one: the UI shell is built by string
// concatenation over strings that partly originate from upstream /v1/models
// responses and class examples, so script execution is restricted to a
// per-response nonce and framing is refused outright. handleIndex replaces the
// script-free policy below with the nonce-bearing UI policy.
func (d *Dashboard) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", cspNoScript)
		next.ServeHTTP(w, r)
	})
}

// cspNoScript is the strict policy for the dashboard's non-HTML responses
// (JSON, text errors, redirects): nothing may be fetched, framed, or scripted.
const cspNoScript = "default-src 'none'; script-src 'none'; style-src 'none'; img-src 'none'; " +
	"connect-src 'none'; form-action 'none'; frame-ancestors 'none'; base-uri 'none'"

// cspUI builds the UI shell's Content-Security-Policy. Everything is denied by
// default; scripts require the per-response nonce, inline styles are used by
// the generated markup, GitHub serves the session avatar, and fetch() is
// same-origin only.
func cspUI(nonce string) string {
	return strings.Join([]string{
		"default-src 'none'",
		"script-src 'nonce-" + nonce + "'",
		"style-src 'unsafe-inline'",
		// GitHub serves session avatars from *.githubusercontent.com.
		"img-src 'self' https://*.githubusercontent.com https://*.github.com",
		"connect-src 'self'",
		"form-action 'self'",
		"frame-ancestors 'none'",
		"base-uri 'none'",
	}, "; ")
}

// newNonce returns a per-response CSP nonce for the UI shell's inline script.
func newNonce() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// handleState serves the full read-only state snapshot as JSON.
func (d *Dashboard) handleState(w http.ResponseWriter, r *http.Request) {
	state := d.buildState()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(state)
}

// handleIndex serves the embedded single-page UI (the authenticated identity
// is fetched client-side from /dashboard/api/session).
func (d *Dashboard) handleIndex(w http.ResponseWriter, r *http.Request) {
	nonce, err := newNonce()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", cspUI(nonce))
	page := strings.ReplaceAll(string(uiHTML), cspNoncePlaceholder, nonce)
	_, _ = w.Write([]byte(page))
}

// handleAPINotFound returns a JSON 404 for unknown /dashboard/api/* paths.
func (d *Dashboard) handleAPINotFound(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`{"error":"unknown dashboard API path"}`))
}

// handleSession returns the authenticated session's public identity
// (login/avatar/url — never secrets or internal session fields).
func (d *Dashboard) handleSession(w http.ResponseWriter, r *http.Request) {
	sess, ok := currentSession(r.Context())
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(SessionView{
		Login:   sess.Login,
		Avatar:  sanitizeHTTPSURL(sess.Avatar),
		HTMLURL: sanitizeHTTPSURL(sess.HTMLURL),
	})
}

// currentSession returns the authenticated session for the request context
// (populated by requireAuth).
func currentSession(ctx context.Context) (sessionPayload, bool) {
	sess, ok := ctx.Value(sessionCtxKey).(sessionPayload)
	return sess, ok
}
