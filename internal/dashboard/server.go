package dashboard

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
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
	cfg       config.DashboardConfig
	cookies   *cookieSealer
	revoked   *revokedSessions
	github    *githubClient
	catalog   *catalog.Catalog
	router    *router.Router
	telemetry *telemetry.Collector
	control   *control.Manager
	logger    *slog.Logger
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
	return &Dashboard{
		cfg:       cfg,
		cookies:   cookies,
		revoked:   newRevokedSessions(),
		github:    newGitHubClient(&http.Client{Timeout: 15 * time.Second}),
		catalog:   cat,
		router:    rt,
		telemetry: tel,
		control:   mgr,
		logger:    logger,
	}, nil
}

// cspNoncePlaceholder is replaced with a per-response nonce when the UI shell
// is served; the same value is published in the Content-Security-Policy header.
const cspNoncePlaceholder = "__MARV_CSP_NONCE__"

// RegisterRoutes mounts the dashboard handlers on the admin-plane mux.
// All paths live under /dashboard/ so the data plane and the control plane
// remain untouched. The subtree pattern /dashboard/ doubles as the UI shell
// fallback for client-side paths; unknown /dashboard/api/* paths 404 instead
// (otherwise a typo'd API path would return HTML with a 200).
func (d *Dashboard) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /dashboard/", d.securityHeaders(d.requireAuth(d.handleIndex)))
	mux.HandleFunc("GET /dashboard/login", d.securityHeaders(d.startLogin))
	mux.HandleFunc("GET /dashboard/auth/callback", d.securityHeaders(d.completeLogin))
	mux.HandleFunc("POST /dashboard/logout", d.securityHeaders(d.logout))
	// Without this exact pattern, a GET to /dashboard/logout would be served
	// the UI shell by the /dashboard/ subtree pattern instead of 405.
	mux.HandleFunc("GET /dashboard/logout", d.securityHeaders(d.methodNotAllowed))
	mux.HandleFunc("GET /dashboard/api/state", d.securityHeaders(d.requireAuth(d.handleState)))
	mux.HandleFunc("GET /dashboard/api/session", d.securityHeaders(d.requireAuth(d.handleSession)))
}

// securityHeaders adds the baseline response headers for every dashboard
// response. The CSP is the important one: the UI shell is built by string
// concatenation over strings that partly originate from upstream /v1/models
// responses and class examples, so script execution is restricted to a
// per-response nonce and framing is refused outright. handleIndex replaces the
// script-free policy below with the nonce-bearing UI policy.
func (d *Dashboard) securityHeaders(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", cspNoScript)
		next(w, r)
	}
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
func newNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand cannot realistically fail here; a fixed nonce only means
		// the CSP is no stronger than 'unsafe-inline' for that response.
		b = []byte("marv-csp-nonce-fau1t")
	}
	return base64.StdEncoding.EncodeToString(b)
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
	if strings.HasPrefix(r.URL.Path, "/dashboard/api/") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"unknown dashboard API path"}`))
		return
	}
	nonce := newNonce()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", cspUI(nonce))
	page := strings.ReplaceAll(string(uiHTML), cspNoncePlaceholder, nonce)
	_, _ = w.Write([]byte(page))
}

// methodNotAllowed rejects GET on POST-only dashboard routes.
func (d *Dashboard) methodNotAllowed(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Allow", http.MethodPost)
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}

// handleSession returns the authenticated session's public identity
// (login/avatar/url — never secrets).
func (d *Dashboard) handleSession(w http.ResponseWriter, r *http.Request) {
	sess, ok := currentSession(r.Context())
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(sessionPayload{
		Login: sess.Login, Avatar: sess.Avatar, HTMLURL: sess.HTMLURL,
	})
}

// currentSession returns the authenticated session for the request context
// (populated by requireAuth).
func currentSession(ctx context.Context) (sessionPayload, bool) {
	sess, ok := ctx.Value(sessionCtxKey).(sessionPayload)
	return sess, ok
}
