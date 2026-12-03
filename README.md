# marv

**marv** is a privacy-aware, local-first LLM model router written in Go with composable virtual models, LLM-classifier routing with pre-classification capability pruning, and fail-closed `:local-only` enforcement.

## Key Features

- **Composable Virtual Models**: Define simple weighted-fallback virtual models and complex LLM-classifier virtual models (with signals, examples, `catch_all`, and complex→complex DAG nesting with static + runtime cycle detection).
- **Pre-Classification Candidate Pruning**: Filters classes by primary-target capabilities (fail-open when metadata is unknown) and primary-or-capable-fallback health; skips classification on `0` surviving classes, runs 2-way classification (`sole_class` vs. `bail_out`) on `1`, and never capability-blocks `catch_all`.
- **Fail-Closed `:local-only` Privacy**: Appending `:local-only` (or setting `force_local_only: true` on a virtual key) prunes all non-local targets/fallbacks/classifiers, promotes explicit `local_fallback` entries, enforces a hard pre-egress transport guard, and redacts debug bodies.
- **Local-First Discovery & Zero-Cost Health Checks**: Polls `/v1/models` (plus `llama.cpp` `/props` & `/slots` and `vLLM` `max_model_len`), supports ordered glob aliasing and wildcard passthrough, handles `429` `Retry-After` backoff gracefully, never spends tokens on health probes, and keeps unhealthy models listed with status annotations.
- **Sticky Sessions, Circuit Breakers & Live Control Plane**: Sticky session pinning with graceful escalation (`X-Marv-Session-ID` recommended for clients with volatile system prompts), token-normalized TTFT & per-provider slot circuit breakers, and an opt-in REST/MCP control plane (`control_plane.rest_enabled` / `control_plane.mcp_enabled` default `false` and require `server.admin_key` even on loopback).
- **Native Multi-Dialect Providers**: Many servers speak both wire formats. Declare `dialects: [openai, anthropic]` on a provider (primary first; add `dialect_base_urls: {anthropic: <url>}` if the second dialect is served under a different URL) and marv passes requests in either dialect straight through with no translation. Dialects are opt-in per provider: marv does not probe for them, so only list ones your server version really serves. Known to serve both on one base URL: llama.cpp `llama-server` (January 2026 onwards), vLLM (v0.11.1+), Strata (0.2.x) and OpenRouter (`/api/v1/messages`). When speaking Anthropic to an OpenAI-primary provider, marv sends the key as both `x-api-key` and a bearer token.
- **Streaming First-Token Deadline**: For streaming requests, `server.timeouts.ttft` (default `30s`, plus `server.timeouts.ttft_per_1k_tokens`, default `500ms`, per 1k estimated input tokens) bounds the wait for the first upstream SSE `data:` event. marv holds its own response until that event arrives, so a slow target can still fall back; if every candidate times out the client gets `504`. Upstream SSE comment keepalives do not extend the deadline, repeated timeouts open that model's circuit breaker for the cooldown, and clients see no response headers until the first event. Raise `ttft` for reasoning models that stay silent for longer than the default.
- **Observability & Packaging**: Structured `slog` JSON routing decisions, byte-capped in-memory ring buffer, Prometheus `/metrics` (Alloy-ready), multi-stage static `Dockerfile` (`distroless/nonroot`), and stateless Helm chart (`charts/marv/`).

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

## Documentation

- [docs/spec.md](docs/spec.md) — Architecture & functional specification (v0.3)
- [configs/real-world.yaml](configs/real-world.yaml) — Reference real-world configuration
- [configs/testdata/](configs/testdata/) — Valid and invalid DSL fixtures driving the test suite
- [docs/research/](docs/research/) — Adversarial review, market survey, and implementation options analysis
