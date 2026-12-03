package control

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"
)

// RegisterRoutes mounts the REST control-plane endpoints and Streamable HTTP MCP server
// onto an isolated admin ServeMux (wrapped with admin auth middleware).
func (m *Manager) RegisterRoutes(mux *http.ServeMux, wrapAuth func(http.HandlerFunc) http.HandlerFunc) {
	cfg := m.baseCfg.ControlPlane
	// Default both REST and MCP enabled unless explicitly disabled when control_plane block is customized.
	restEnabled := cfg.RestEnabled || (!cfg.RestEnabled && !cfg.MCPEnabled)
	mcpEnabled := cfg.MCPEnabled || (!cfg.RestEnabled && !cfg.MCPEnabled)

	if restEnabled {
		mux.HandleFunc("GET /admin/v1/state", wrapAuth(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, m.State())
		}))

		mux.HandleFunc("GET /admin/v1/audit", wrapAuth(func(w http.ResponseWriter, r *http.Request) {
			limit := 50
			if q := r.URL.Query().Get("limit"); q != "" {
				if n, err := strconv.Atoi(q); err == nil && n > 0 {
					limit = n
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"entries": m.AuditLog(limit)})
		}))

		mux.HandleFunc("POST /admin/v1/drains", wrapAuth(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Target string `json:"target"`
				TTL    string `json:"ttl"`
				Reason string `json:"reason"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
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
			ent, err := m.DrainTarget(body.Target, ttl, body.Reason, "rest")
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, ent)
		}))

		mux.HandleFunc("DELETE /admin/v1/drains", wrapAuth(func(w http.ResponseWriter, r *http.Request) {
			target := r.URL.Query().Get("target")
			if target == "" {
				writeErr(w, http.StatusBadRequest, "missing ?target= query param")
				return
			}
			removed := m.UndrainTarget(target, "rest")
			writeJSON(w, http.StatusOK, map[string]any{"target": target, "removed": removed})
		}))

		mux.HandleFunc("POST /admin/v1/routes", wrapAuth(func(w http.ResponseWriter, r *http.Request) {
			var req UpdateRouteRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
				return
			}
			st, err := m.UpdateRoute(req, "rest")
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

		mux.HandleFunc("POST /admin/v1/rollback", wrapAuth(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				ToVersion   uint64 `json:"to_version"`
				ClearDrains bool   `json:"clear_drains"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			st, err := m.Rollback(body.ToVersion, body.ClearDrains, "rest")
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, st)
		}))
	}

	if mcpEnabled {
		mcpHandler := m.NewMCPHandler()
		mux.Handle("/mcp", wrapAuth(func(w http.ResponseWriter, r *http.Request) {
			mcpHandler.ServeHTTP(w, r)
		}))
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}
