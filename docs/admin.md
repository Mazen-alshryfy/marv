# Dashboard and control plane (MCP)

Everything operational lives on a separate, **isolated admin listener**, never on the data plane that clients use:

## Configuration schema

The keys this page covers, with defaults. `<angle brackets>` are placeholders; this is a map of the schema, not a loadable config.

```yaml
server:
  listen: ":8080"                  # default :8080; the data plane
  admin_listen: "127.0.0.1:9090"   # default loopback; a non-loopback address requires admin_key
  admin_key: <secret>              # default none; required for the control plane, even on loopback

control_plane:
  rest_enabled: false              # default false
  mcp_enabled: false               # default false
  default_override_ttl: <duration> # default none: overrides without a ttl never expire

dashboard:
  enabled: false                   # default false; every "required" below applies when enabled
  base_url: https://<host>         # required; origin only; http only for loopback
  session_secret: <secret>         # required; base64, decodes to >= 32 bytes
  session_ttl: 12h                 # default 12h; 1s..7d
  github:
    client_id: <id>                # required
    client_secret: <secret>        # required
  allowed_users: [<github login>, ...]   # at least one of users/orgs is required
  allowed_orgs: [<github org>, ...]
```

```yaml
server:
  listen: ":8080"                  # inference traffic
  admin_listen: "127.0.0.1:9090"   # default: loopback, serves nobody else
  admin_key: ${env.MARV_ADMIN_KEY}
```

The admin listener serves unauthenticated `/metrics`, `/healthz` and `/readyz`, the admin-key-gated control plane, and (if enabled) the dashboard. To publish any of it, set `server.admin_listen: ":9090"` (which requires `server.admin_key`) and put TLS in front.

## Control plane (REST and MCP)

Opt-in and off by default. It lets an operator, or an agent watching telemetry, inspect live state and change the in-memory routing table atomically, without editing config files or restarting.

```yaml
server:
  admin_key: ${env.MARV_ADMIN_KEY}   # required, even on loopback
control_plane:
  rest_enabled: true
  mcp_enabled: true
  default_override_ttl: 30m
```

Authenticate with the admin key (separate from inference virtual keys). Mutations require `Content-Type: application/json`, and cross-origin browser requests are rejected.

| REST (`/admin/v1/...`) | MCP tool | What it does |
|---|---|---|
| `GET /state` | `marv_get_routing_state` | Routing table version, drains, breaker states, overrides, session count |
| `GET /audit` | `marv_get_audit_log` | Recent control-plane mutations |
| | `marv_get_model_health` | Exposed models with live health, locality and capabilities |
| | `marv_get_recent_decisions` | Recent routing decisions from the ring buffer (bodies stripped) |
| `POST /drains`, `DELETE /drains` | `marv_drain_target`, `marv_undrain_target` | Drain a provider or model (for example for `15m`) so traffic spills to fallbacks |
| `POST /routes` | `marv_update_route` | Patch a virtual model route's `target`, `fallbacks` or `local_fallback`, or clear the override |
| `POST /rollback` | `marv_rollback` | Return to an earlier version, or reset to the startup config |

MCP is served at `/mcp` (all tools) and `/mcp/readonly` (inspection only, for monitoring agents that should hold no mutation privileges).

Safety rails:

- **Immutable boundaries.** Provider URLs, upstream keys, `local` flags and `:local-only` enforcement cannot be changed through the control plane.
- **Validated changes.** Every mutation runs the full cycle, weight and catalog validation, honours optimistic concurrency (`expected_version`), supports `dry_run`, and can carry a `ttl` after which the override expires.
- **Audit.** Every mutation lands in a structured audit stream.
- **State is in memory.** Overrides, drains and sticky sessions reset on restart.

## Dashboard

An opt-in, read-only web dashboard on the isolated admin listener (`/dashboard/`) gated by GitHub OAuth SSO (authorization code + PKCE) and an explicit `allowed_users`/`allowed_orgs` allow-list. It shows global routing rules, providers & discovered models (local/aliased/passthrough/health-checked models first, others hidden by default), failing provider/model health checks, missing discoverable capability attributes, live per-model metrics, and `LOCAL`/`LOCAL-CAPABLE`/`VIRTUAL` badges — `LOCAL` means served by a local provider, `LOCAL-CAPABLE` means a `:local-only` request for that virtual model still has a local candidate while ordinary requests may leave the LAN. Clicking a virtual model expands a rendered summary of its routing rules (targets, weighted fallbacks, `local_fallback`, classes, live control-plane overrides). The dashboard is strictly read-only and never exposes API keys, virtual key secrets, or request/response bodies.

Configuration:

```yaml
dashboard:
  enabled: true
  base_url: https://marv.example.com        # required; origin only (no path/query), https except for loopback hosts
  session_secret: ${env.MARV_DASHBOARD_SESSION_SECRET}   # required; `openssl rand -base64 32` — must decode to >= 32 bytes
  session_ttl: 12h
  github:
    client_id: ${env.MARV_GITHUB_CLIENT_ID}
    client_secret: ${env.MARV_GITHUB_CLIENT_SECRET}
  allowed_users: [mwp]          # GitHub logins (case-insensitive); at least one of users/orgs is required
  allowed_orgs: [mwpastore]     # active org membership, checked via the GitHub API
```

Create a GitHub OAuth app with callback URL `<base_url>/dashboard/auth/callback` — no account-level scopes unless you use `allowed_orgs`, in which case it needs `read:org` **and** org-level access (a GitHub App must be installed on the org and granted read access to members; if the token comes back without the scope the dashboard reports it instead of guessing). `base_url` is not cosmetic: the callback `redirect_uri` and the cookie's `Secure` flag are derived from it, so a reverse proxy cannot be tricked into minting an origin-check redirect or a clear-text session cookie.

### Sessions and revocation

Sessions are sealed (AES-256-GCM, HKDF-derived keys per cookie purpose from the decoded `session_secret` bytes) and expire on `session_ttl` (`1s`–`7d`, default `12h`); the cookie carries only the GitHub login, validated `https://` avatar/profile URLs, the authorizing allow-list source/org, and a random `jti` — never a GitHub token. Revocation: removing a login from `allowed_users` cuts that session off at the next request, and logout (`POST /dashboard/logout`, CSRF-protected via `http.CrossOriginProtection`) revokes the cookie server-side (by `jti`) instead of only clearing it client-side. Access granted through `allowed_orgs` is re-checked on each login and stays valid for at most 1 hour (enforced on both issue and verify), so a revoked org membership expires on its own; removing the authorizing org from `allowed_orgs` cuts its sessions off at the next request. The only way to revoke everything at once is to rotate `session_secret` and restart.

### Publishing it

The dashboard lives on the **admin listener**, which by default binds to loopback (`server.admin_listen: "127.0.0.1:9090"`) and therefore serves nobody. To publish it, set `server.admin_listen: ":9090"` (which also requires `server.admin_key`), put TLS in front, and **restrict the public route to `/dashboard/`** — that listener also serves unauthenticated `/metrics`, `/healthz` and `/readyz` plus the admin-key-gated control plane, so a route forwarding the whole port publishes those as well. In the Helm chart, `dashboard.enabled: true` only adds the Service port; the feature itself is switched on by `dashboard.enabled` in the mounted config, so set both — and note that the `admin_listen` shipped in that config is still loopback. Add the GitHub env vars to a Secret listed under `envFromSecrets`.

### The UI

The UI is a single embedded page (no build step; no external assets except the session avatar, which GitHub's CDN serves and the CSP allows by host) served under a per-response CSP nonce, with: overview cards, global routing rules (CEL `when`/scope/target, catch-all, virtual-key policy), providers & models (native `dialects`, badges for `LOCAL`, `LOCAL-CAPABLE`, `VIRTUAL`, health; hidden-by-default discovered-but-unsurfaced models behind a toggle), failing health checks + breakers/drains, capability gaps (unknown attributes, auto-discoverable vs manual-config, and attributes filled only by the embedded capability table, with the matched rule and a link to its source; in the model list, table-filled values are marked `†` and every value's tooltip names its source), and per-model live metrics (requests, HTTP 4xx/5xx & transport/timeout errors, duration p50/p95, TTFT p50/p99, fallbacks — a quantile beyond the highest histogram bucket is shown as `> value` instead of disappearing). `LOCAL` means the model is served by a `local: true` provider; `LOCAL-CAPABLE` is weaker — a `:local-only` request for that virtual model still has a local candidate, but ordinary requests go wherever the rules point. Virtual models expand to a rendered routing-rule summary (targets, weighted fallbacks, `local_fallback`, class signals/examples, live overrides), and the view keeps its expanded rows, filter focus, selection and scroll position across the 10 s refresh. Everything is read-only: there are no mutation routes, and the only non-GET route is `POST /dashboard/logout` (protected against cross-origin POSTs).

### Capability gaps

The capability-gaps view and its `†` markers are explained in [capabilities.md](capabilities.md#gaps).
