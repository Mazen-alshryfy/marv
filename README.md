# marv

**marv** is a privacy-aware, local-first LLM model router written in Go with composable virtual models, LLM-classifier routing with pre-classification capability pruning, and fail-closed `:local-only` enforcement.

## Key Features

- **Composable Virtual Models**: Define simple weighted-fallback virtual models and complex LLM-classifier virtual models (with signals, examples, `catch_all`, and complex→complex DAG nesting with static + runtime cycle detection).
- **Pre-Classification Candidate Pruning**: Filters classes by primary-target capabilities (fail-open when metadata is unknown; structured-output needs are detected in both dialects from a JSON-schema output format or a `strict: true` tool, see [spec](docs/spec.md)) and primary-or-capable-fallback health; skips classification on `0` surviving classes, runs 2-way classification (`sole_class` vs. `bail_out`) on `1`, and never capability-blocks `catch_all`.
- **Fail-Closed `:local-only` Privacy**: Appending `:local-only` (or setting `force_local_only: true` on a virtual key) prunes all non-local targets/fallbacks/classifiers, promotes explicit `local_fallback` entries, enforces a hard pre-egress transport guard, and redacts debug bodies.
- **Local-First Discovery & Zero-Cost Health Checks**: Polls `/v1/models` (plus `llama.cpp` `/props` & `/slots` and `vLLM` `max_model_len`), supports ordered glob aliasing and wildcard passthrough, handles `429` `Retry-After` backoff gracefully, never spends tokens on health probes, and keeps unhealthy models listed with status annotations.
- **Sticky Sessions, Circuit Breakers & Live Control Plane**: Sticky session pinning with graceful escalation (Anthropic clients sending `metadata.user_id`, including Claude Code, are pinned from the first turn; `X-Marv-Session-ID` recommended for other clients with volatile system prompts), token-normalized TTFT & per-provider slot circuit breakers, and an opt-in REST/MCP control plane (`control_plane.rest_enabled` / `control_plane.mcp_enabled` default `false` and require `server.admin_key` even on loopback).
- **Native Multi-Dialect Providers**: Many servers speak both wire formats. Declare `dialects: [openai, anthropic]` on a provider (primary first) and marv passes requests in either dialect straight through with no translation.
  - **Only list dialects your server version really serves.** marv does not probe for them. If the server does not serve one, requests in that dialect fail with the upstream's `404` and do not fall back; marv logs a one-time `declared_dialect_unsupported` warning per provider and dialect and counts each occurrence in `marv_declared_dialect_unsupported_total`.
  - **Where the version claims come from** (all serve both dialects on one base URL): llama.cpp `llama-server` from January 2026 (project docs); vLLM from v0.11.1 (release notes; confirmed against a live v0.34.0); Strata 0.2.x (project docs); OpenRouter at `/api/v1/messages` (its docs; not tested with non-Anthropic models, so it is left commented out in `configs/real-world.yaml`).
  - **Different URL for the second dialect**: add `dialect_base_urls: {anthropic: <url>}`. It is normalised like `base_url` (a trailing `/` or `/v1` is dropped) and may not override the primary dialect, because discovery, health checks and classifier calls always use `base_url`. On a `local: true` provider it must share `base_url`'s scheme and host (another port is fine), since `:local-only` requests are sent there; `dialect_base_urls_allow_remote: true` lifts that check.
  - **Auth headers**: OpenAI wire uses a bearer token. Anthropic wire uses `x-api-key`, and for an OpenAI-primary provider the bearer token as well (vLLM accepts only bearer); an Anthropic-primary provider gets `x-api-key` only. Override per dialect with `dialect_auth: {anthropic: bearer}` (`bearer`, `x-api-key` or `both`).
  - **Shared health state**: circuit breakers and drains are keyed by model and provider, not by dialect. Errors on one dialect open the breaker for the other, and draining one drains both. That suits a single-process local server; on a gateway such as OpenRouter it means an outage of one endpoint takes the model out for both.
  - **Audit**: every routing decision records `client_dialect` and `upstream_host`, so the log shows where a request was really sent.
  - **Token counting**: `POST /v1/messages/count_tokens` follows the same key, `allowed_models` and `:local-only` rules as `/v1/messages`, but never calls a classifier and never touches sticky sessions. For a complex virtual model the count therefore comes from its `catch_all` target's tokenizer, which may differ from the class that later serves the real request; `X-Marv-Model` on the response names the model that answered. It is passed to the first Anthropic-speaking candidate; when there is none, or that server lacks the route, fails or does not answer within `server.timeouts.ttft` capped at 5s, marv answers `200` with its own estimate. The `X-Marv-Token-Count` header says `upstream` or `estimated`. An upstream `401`/`402`/`403` (a broken provider key) also logs one `count_tokens_upstream_auth_failed` warning per provider. Count requests leave circuit breakers, health state and inference metrics alone and are counted in `marv_count_tokens_total`.
  - **OpenAI Responses API (`POST /v1/responses`)**: First-class lossless passthrough to OpenAI-speaking providers with full request inspection (`input` string or item arrays including `input_text`/`input_image`/`output_text`/tool outputs, `instructions`, `max_output_tokens`, `text.format` `json_schema` and strict tools), virtual-model routing and capability pruning, `:local-only` enforcement, pre-commit TTFT fallback, Responses SSE delta TTFT measurement, and `response_model_mode: requested` rewriting across both JSON responses and nested `response.*` SSE lifecycle events.
- **One Model List for Both SDKs**: `GET /v1/models` returns a single superset that the OpenAI and Anthropic SDKs both read. Each model carries the OpenAI fields (`id`, `object`, `created`, `owned_by`), the Anthropic fields (`type`, `display_name`, `created_at`, `lifecycle`, `max_input_tokens` and `max_tokens` from the model's known limits, and `capabilities`, `deprecated_at`, `retires_at` and `line`, which are always `null`) and marv's `marv_status`, `marv_status_reason`, `marv_local`, `marv_virtual` and `marv_capabilities`; the envelope carries `object: "list"` plus `has_more`, `first_id` and `last_id`. marv has no creation dates, so `created` is `0` and `created_at` is `1970-01-01T00:00:00Z`; `display_name` is the model ID. Without `limit` the whole list comes back as one page. Models come back in ID order, not newest first as Anthropic returns them. Anthropic paging (`limit` 1–1000, `after_id` or `before_id`) walks that order, after the key's `allowed_models` and `healthy_only=true` have been applied; a `limit` outside 1–1000, or both cursors together, is a `400`. `GET /v1/models/{id}` returns one model (the ID may be sent raw or percent-encoded) and gives `404` for any model the list would not show that key.
- **Streaming First-Token Deadline**: For streaming requests, `server.timeouts.ttft` (default `30s`, plus `server.timeouts.ttft_per_1k_tokens`, default `500ms`, per 1k estimated input tokens) bounds the wait for the first upstream SSE `data:` event. marv holds its own response until that event arrives, so a slow target can still fall back; if every candidate times out the client gets `504`. Upstream SSE comment keepalives do not extend the deadline, repeated timeouts open that model's circuit breaker for the cooldown, and clients see no response headers until the first event. Raise `ttft` for reasoning models that stay silent for longer than the default.
- **Observability & Packaging**: Structured `slog` JSON routing decisions, byte-capped in-memory ring buffer, Prometheus `/metrics` (Alloy-ready), multi-stage static `Dockerfile` (`distroless/nonroot`), and stateless Helm chart (`charts/marv/`).
- **Read-Only Admin Dashboard (GitHub SSO)**: An opt-in, read-only web dashboard on the isolated admin listener (`/dashboard/`) gated by GitHub OAuth SSO (authorization code + PKCE) and an explicit `allowed_users`/`allowed_orgs` allow-list. It shows global routing rules, providers & discovered models (local/aliased/passthrough/health-checked models first, others hidden by default), failing provider/model health checks, missing discoverable capability attributes, live per-model metrics, and `LOCAL`/`LOCAL-CAPABLE`/`VIRTUAL` badges — `LOCAL` means served by a local provider, `LOCAL-CAPABLE` means a `:local-only` request for that virtual model still has a local candidate while ordinary requests may leave the LAN. Clicking a virtual model expands a rendered summary of its routing rules (targets, weighted fallbacks, `local_fallback`, classes, live control-plane overrides). The dashboard is strictly read-only and never exposes API keys, virtual key secrets, or request/response bodies.

## Quick Start

Requires Go (managed via `mise.toml`):

```bash
mise install
go test -race ./...

# Validate a config file (with placeholder env vars for CI/linting)
go run ./cmd/marv -validate -allow-missing-env -config configs/real-world.yaml

# Run marv
go run ./cmd/marv -config configs/real-world.yaml
```

## Read-Only Admin Dashboard

Opt-in (default off). Served on the isolated admin listener under `/dashboard/`, gated by GitHub SSO + allow-list:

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

Sessions are sealed (AES-256-GCM, HKDF-derived keys per cookie purpose from the decoded `session_secret` bytes) and expire on `session_ttl` (`1s`–`7d`, default `12h`); the cookie carries only the GitHub login, validated `https://` avatar/profile URLs, the authorizing allow-list source/org, and a random `jti` — never a GitHub token. Revocation: removing a login from `allowed_users` cuts that session off at the next request, and logout (`POST /dashboard/logout`, CSRF-protected via `http.CrossOriginProtection`) revokes the cookie server-side (by `jti`) instead of only clearing it client-side. Access granted through `allowed_orgs` is re-checked on each login and stays valid for at most 1 hour (enforced on both issue and verify), so a revoked org membership expires on its own; removing the authorizing org from `allowed_orgs` cuts its sessions off at the next request. The only way to revoke everything at once is to rotate `session_secret` and restart.

The dashboard lives on the **admin listener**, which by default binds to loopback (`server.admin_listen: "127.0.0.1:9090"`) and therefore serves nobody. To publish it, set `server.admin_listen: ":9090"` (which also requires `server.admin_key`), put TLS in front, and **restrict the public route to `/dashboard/`** — that listener also serves unauthenticated `/metrics`, `/healthz` and `/readyz` plus the admin-key-gated control plane, so a route forwarding the whole port publishes those as well. In the Helm chart, `dashboard.enabled: true` only adds the Service port; the feature itself is switched on by `dashboard.enabled` in the mounted config, so set both — and note that the `admin_listen` shipped in that config is still loopback. Add the GitHub env vars to a Secret listed under `envFromSecrets`.

The UI is a single embedded page (no build step; no external assets except the session avatar, which GitHub's CDN serves and the CSP allows by host) served under a per-response CSP nonce, with: overview cards, global routing rules (CEL `when`/scope/target, catch-all, virtual-key policy), providers & models (native `dialects`, badges for `LOCAL`, `LOCAL-CAPABLE`, `VIRTUAL`, health; hidden-by-default discovered-but-unsurfaced models behind a toggle), failing health checks + breakers/drains, missing capability attributes (auto-discoverable vs manual-config), and per-model live metrics (requests, HTTP 4xx/5xx & transport/timeout errors, duration p50/p95, TTFT p50/p99, fallbacks — a quantile beyond the highest histogram bucket is shown as `> value` instead of disappearing). `LOCAL` means the model is served by a `local: true` provider; `LOCAL-CAPABLE` is weaker — a `:local-only` request for that virtual model still has a local candidate, but ordinary requests go wherever the rules point. Virtual models expand to a rendered routing-rule summary (targets, weighted fallbacks, `local_fallback`, class signals/examples, live overrides), and the view keeps its expanded rows, filter focus, selection and scroll position across the 10 s refresh. Everything is read-only: there are no mutation routes, and the only non-GET route is `POST /dashboard/logout` (protected against cross-origin POSTs).

## Documentation

- [docs/spec.md](docs/spec.md) — Architecture & functional specification (v0.3)
- [configs/real-world.yaml](configs/real-world.yaml) — Reference real-world configuration
- [configs/testdata/](configs/testdata/) — Valid and invalid DSL fixtures driving the test suite
- [docs/research/](docs/research/) — Adversarial review, market survey, and implementation options analysis
