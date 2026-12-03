package control

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const maxAdminBodyBytes = 1 * 1024 * 1024 // 1 MiB cap for control-plane JSON payloads

// RegisterRoutes mounts the REST control-plane endpoints and Streamable HTTP MCP server(s)
// onto an isolated admin ServeMux (wrapped with admin auth + CSRF/content-type hardening).
func (m *Manager) RegisterRoutes(mux *http.ServeMux, wrapAuth func(http.HandlerFunc) http.HandlerFunc) {
	cfg := m.baseCfg.ControlPlane
	restEnabled := cfg.IsRestEnabled()
	mcpEnabled := cfg.IsMCPEnabled()

	if !restEnabled && !mcpEnabled {
		return
	}

	// Hardened wrapper for all control-plane endpoints:
	// - Fails closed if admin_key is unconfigured (defense-in-depth beyond config.Validate)
	// - Blocks cross-origin browser requests (Origin != Host)
	// - Enforces Content-Type: application/json on body-bearing mutations (blocks CORS simple requests)
	guard := func(requireJSONBody bool, h http.HandlerFunc) http.HandlerFunc {
		return wrapAuth(func(w http.ResponseWriter, r *http.Request) {
			if strings.TrimSpace(m.baseCfg.Server.AdminKey) == "" {
				writeErr(w, http.StatusUnauthorized, "admin_key must be configured to use control plane")
				return
			}
			if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
				u, err := url.Parse(origin)
				if err != nil || !strings.EqualFold(u.Host, r.Host) {
					writeErr(w, http.StatusForbidden, "cross-origin control-plane request rejected")
					return
				}
			}
			if requireJSONBody {
				ct := strings.TrimSpace(r.Header.Get("Content-Type"))
				mediaType, _, err := mime.ParseMediaType(ct)
				if err != nil || !strings.EqualFold(mediaType, "application/json") {
					writeErr(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
					return
				}
			}
			h(w, r)
		})
	}

	if restEnabled {
		mux.HandleFunc("GET /admin/v1/state", guard(false, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, m.State())
		}))

		mux.HandleFunc("GET /admin/v1/audit", guard(false, func(w http.ResponseWriter, r *http.Request) {
			limit := 50
			if q := r.URL.Query().Get("limit"); q != "" {
				if n, err := strconv.Atoi(q); err == nil && n > 0 {
					limit = n
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"entries": m.AuditLog(limit)})
		}))

		mux.HandleFunc("POST /admin/v1/drains", guard(true, func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Target          string `json:"target"`
				TTL             string `json:"ttl"`
				Reason          string `json:"reason"`
				ExpectedVersion uint64 `json:"expected_version"`
				DryRun          bool   `json:"dry_run"`
			}
			if err := decodeStrictJSON(w, r, &body); err != nil {
				writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
				return
			}
			var ttl time.Duration
			if body.TTL != "" {
				d, err := time.ParseDuration(body.TTL)
				if err != nil {
					writeErr(w, http.StatusBadRequest, "invalid ttl: "+err.Error())
					return
				}
				ttl = d
			}
			ent, _, err := m.Drain(r.Context(), DrainRequest{
				Target:          body.Target,
				TTL:             ttl,
				Reason:          body.Reason,
				ExpectedVersion: body.ExpectedVersion,
				DryRun:          body.DryRun,
			}, "rest", extractClaimedActor(r))
			if err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, ErrVersionConflict) {
					status = http.StatusConflict
				}
				writeErr(w, status, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, ent)
		}))

		mux.HandleFunc("DELETE /admin/v1/drains", guard(false, func(w http.ResponseWriter, r *http.Request) {
			target := r.URL.Query().Get("target")
			if target == "" {
				writeErr(w, http.StatusBadRequest, "missing ?target= query param")
				return
			}
			var expVer uint64
			if rawVer := r.URL.Query().Get("expected_version"); rawVer != "" {
				v, err := strconv.ParseUint(rawVer, 10, 64)
				if err != nil {
					writeErr(w, http.StatusBadRequest, "invalid expected_version")
					return
				}
				expVer = v
			}
			dryRun := r.URL.Query().Get("dry_run") == "true"
			removed, _, err := m.Undrain(r.Context(), DrainRequest{
				Target:          target,
				ExpectedVersion: expVer,
				DryRun:          dryRun,
			}, "rest", extractClaimedActor(r))
			if err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, ErrVersionConflict) {
					status = http.StatusConflict
				}
				writeErr(w, status, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"target": target, "removed": removed})
		}))

		mux.HandleFunc("POST /admin/v1/routes", guard(true, func(w http.ResponseWriter, r *http.Request) {
			var req UpdateRouteRequest
			if err := decodeStrictJSON(w, r, &req); err != nil {
				writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
				return
			}
			st, err := m.UpdateRoute(r.Context(), req, "rest", extractClaimedActor(r))
			if err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, ErrVersionConflict) {
					status = http.StatusConflict
				} else if errors.Is(err, ErrNotFound) {
					status = http.StatusNotFound
				}
				writeErr(w, status, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, st)
		}))

		mux.HandleFunc("POST /admin/v1/rollback", guard(true, func(w http.ResponseWriter, r *http.Request) {
			var req RollbackRequest
			if err := decodeStrictJSON(w, r, &req); err != nil {
				writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
				return
			}
			st, err := m.Rollback(r.Context(), req, "rest", extractClaimedActor(r))
			if err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, ErrVersionConflict) {
					status = http.StatusConflict
				}
				writeErr(w, status, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, st)
		}))
	}

	if mcpEnabled {
		mcpHandler := m.NewMCPHandler()
		mux.Handle("/mcp", guard(false, func(w http.ResponseWriter, r *http.Request) {
			r = withClaimedActorContext(r, extractClaimedActor(r))
			mcpHandler.ServeHTTP(w, r)
		}))

		// Read-only MCP endpoint exposes only inspection tools (no drain/route/rollback mutations)
		// so monitoring agents can inspect marv without holding mutation privileges.
		roMCPHandler := m.NewReadOnlyMCPHandler()
		mux.Handle("/mcp/readonly", guard(false, func(w http.ResponseWriter, r *http.Request) {
			r = withClaimedActorContext(r, extractClaimedActor(r))
			roMCPHandler.ServeHTTP(w, r)
		}))
	}
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxAdminBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	// Reject trailing garbage after the first JSON value.
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing data after JSON object")
	}
	return nil
}

// extractClaimedActor returns a sanitized caller-asserted X-Marv-Actor claim
// (not a verified identity; recorded separately from Actor in AuditEntry).
func extractClaimedActor(r *http.Request) string {
	raw := strings.TrimSpace(r.Header.Get("X-Marv-Actor"))
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, ch := range raw {
		if b.Len() >= 64 {
			break
		}
		if ch >= 0x20 && ch <= 0x7e && ch != '\n' && ch != '\r' {
			b.WriteRune(ch)
		}
	}
	return strings.TrimSpace(b.String())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}
