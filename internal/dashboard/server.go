package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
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
	crypto    *authCrypto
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
	crypto, err := newAuthCrypto(cfg.SessionSecret)
	if err != nil {
		return nil, fmt.Errorf("init dashboard session crypto: %w", err)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Dashboard{
		cfg:       cfg,
		crypto:    crypto,
		github:    newGitHubClient(&http.Client{Timeout: 15 * time.Second}),
		catalog:   cat,
		router:    rt,
		telemetry: tel,
		control:   mgr,
		logger:    logger,
	}, nil
}

// RegisterRoutes mounts the dashboard handlers on the admin-plane mux.
// All paths live under /dashboard/ so the data plane and the control plane
// remain untouched. The subtree pattern /dashboard/ doubles as the SPA-style
// fallback: any other /dashboard/ subpath serves the UI shell.
func (d *Dashboard) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /dashboard/$", d.requireAuth(d.handleIndex))
	mux.HandleFunc("GET /dashboard/", d.requireAuth(d.handleIndex))
	mux.HandleFunc("GET /dashboard/login", d.startLogin)
	mux.HandleFunc("GET /dashboard/auth/callback", d.completeLogin)
	mux.HandleFunc("POST /dashboard/logout", d.logout)
	mux.HandleFunc("GET /dashboard/api/state", d.requireAuth(d.handleState))
	mux.HandleFunc("GET /dashboard/api/session", d.requireAuth(d.handleSession))
}

// handleState serves the full read-only state snapshot as JSON.
func (d *Dashboard) handleState(w http.ResponseWriter, r *http.Request) {
	state := d.buildState()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(state)
}

// handleIndex serves the embedded single-page UI (the authenticated identity
// is fetched client-side from /dashboard/api/session).
func (d *Dashboard) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(uiHTML)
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
	w.Header().Set("Cache-Control", "no-store")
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
