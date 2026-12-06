# marv vs Portkey

Portkey is an AI gateway: an MIT-licensed open-source gateway (`Portkey-AI/gateway`) plus a commercial hosted control plane (logs, config management, virtual keys, guardrails UI, budgets, RBAC) and enterprise private deployments. marv is a small, config-file-driven router whose strengths are local-first routing and fail-closed privacy. Honest verdict: Portkey is broader and more mature on almost every gateway axis (provider and endpoint coverage, budgets, rate limits, caching, guardrails, multi-tenant admin, HA). marv wins only when the gateway must run with no outside dependency, or when "this request never leaves my network" must be a hard guarantee.

> As of 2026-12-05; Portkey gateway v1.15.2 (latest release listed on GitHub when checked; the releases page showed "12 Jan" without a year, so the release date is unverified); marv v0.3.1.

Scope: gateway features only. Prompt management, evals, SDKs and similar products are ignored. Portkey's own site (`portkey.ai`, `docs.portkey.ai`) was not reachable from the research environment, so Portkey docs were read from the public `Portkey-AI/docs-core` repository on GitHub and from search summaries. The live pricing page was not read; see [Licensing and limits](#licensing-and-limits).

## What Portkey does that marv doesn't

- **Far broader provider and endpoint coverage** *(OSS gateway)*. The README advertises 250+ LLMs, with multimodal (vision, audio, image generation) and realtime API support. marv serves chat completions, Responses, Anthropic Messages, TypeSafe `systemone`, `count_tokens` and `models`. It has no embeddings, images, audio, realtime, batch or files endpoints (checked in `internal/proxy/proxy.go`).
- **Spend and token budgets** *(Enterprise, or select Pro on request)*. Cost (USD) and token limits per provider/integration, with alert thresholds and weekly or monthly resets. marv has no budget or cost tracking; it only exports `marv_tokens_total` counters.
- **Rate limits** *(Enterprise, or select Pro on request)*. Request- or token-based limits per minute, hour or day. marv has no per-key rate limiting; it reacts to upstream `429`s by rotating keys and falling back.
- **Caching** *(simple: all hosted plans; semantic: select Enterprise)*. Simple and semantic response caches configured per request. Semantic caching on a self-hosted gateway needs your own Milvus or Pinecone plus an embedding provider. marv has no response cache of any kind.
- **Guardrails at the gateway** *(hosted plans; PII/PHI redaction Pro and up; custom and partner guardrails higher tiers)*. 20+ deterministic checks, LLM-based checks, partner integrations (Aporia, Pillar and others) and bring-your-own webhooks, applied as input or output hooks. marv does no content inspection, PII filtering or output validation.
- **Multi-tenant access control** *(hosted control plane; RBAC Pro and up; SSO/SCIM/audit logs Enterprise)*. Orgs, workspaces, teams, API keys and virtual keys with per-key limits. marv has static virtual keys with only `allowed_models`, `force_local_only` and `debug_logging`.
- **Persistent logs and analytics** *(hosted plans; retention 3 days Dev, 30 days Pro, custom Enterprise)*. Searchable request logs, traces, feedback, filters, alerts. marv keeps a 64 MiB in-memory ring buffer and exports logs, Prometheus metrics and OTLP traces for you to store.
- **Conditional routing on request content and metadata** *(all plans)*. Conditions on `metadata.*`, `params.*` and `url.pathname` with `$eq`, `$in`, `$regex`, `$gt` and nested `$and`/`$or`. marv has CEL rules on the requested model name and an LLM classifier; it has no caller-supplied metadata routing. (Portkey's operator list is from its docs; marv's rule inputs are in [routing.md](../routing.md).)
- **Configurable retries and timeouts** *(OSS gateway)*. Up to 5 retries with exponential backoff, and request timeouts, configured in the gateway config. marv falls back to the next candidate and has a first-token deadline, but I found no configurable same-target retry count.
- **Managed config and key store** *(hosted plans)*. Configs, provider keys and virtual keys edited in a UI or API and versioned centrally. marv is edited as YAML and restarted (no file reload found in the code), apart from in-memory control-plane overrides.
- **Failure-rate circuit breakers with percentage thresholds** *(all plans)*. `failure_threshold` or `failure_threshold_percentage` with `minimum_requests`, configurable `failure_status_codes` and a `cooldown_interval`, inherited from parent strategies; if every target is open the breaker is bypassed ([circuit-breaker.mdx](https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/ai-gateway/circuit-breaker.mdx)). marv's breakers are tuned to local engines (see the table) and have no percentage-rate threshold that I found.
- **`Retry-After`-aware retries and a request-attempt header** *(OSS gateway)*. `use_retry_after_headers` honours the provider's wait, capped at 60 s cumulative, and `x-portkey-retry-attempt-count` reports the attempt ([automatic-retries.mdx](https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/ai-gateway/automatic-retries.mdx)). marv handles `429` `Retry-After` for backoff but has no retry count.
- **Sticky load balancing keyed on request metadata** *(all plans)*. `hash_fields` such as `metadata.user_id`, TTL default 1 h, backed by an in-memory plus Redis cache so it survives across gateway instances ([load-balancing.mdx](https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/ai-gateway/load-balancing.mdx)). marv's sticky sessions are in memory and single-replica.
- **A wider cross-provider surface for Responses and Messages** *(all plans)*. `/v1/responses` (with `GET`/`DELETE` by ID and `input_items`) and `/v1/messages` work against any provider in the catalog, and `/v1/messages/count_tokens` is routed to the provider ([responses-api.mdx](https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/ai-gateway/responses-api.mdx), [messages-api.mdx](https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/ai-gateway/messages-api.mdx), `src/index.ts`, `src/handlers/messagesCountTokensHandler.ts` in the gateway repo). `output_config.effort` is mapped to each provider's native reasoning format for Anthropic, OpenAI o-series and Gemini 2.5.
- **Fine-grained HA and enterprise deployment** *(Enterprise)*. Private deployments on AWS, Azure, GCP, OpenShift and Kubernetes, compliance reports and paid support. marv is single-replica by design.
- **Unified batch, files and fine-tuning APIs, and an MCP gateway** *(batch/files/fine-tuning: Enterprise; MCP gateway: README, tier unverified)*. marv's MCP server only exposes marv's own admin tools, not a tool gateway.

## At a glance

| Feature | marv | Portkey | Portkey tier |
|---|---|---|---|
| Provider and model breadth | Partial: Anthropic, OpenAI, OpenRouter, any OpenAI-compatible, TypeSafe, local llama.cpp/vLLM/Ollaya | Yes: 250+ LLMs advertised | OSS gateway |
| Endpoints beyond chat | No: chat, Responses, Messages, `count_tokens`, models, `systemone` | Yes: vision, audio, image generation, realtime; batch/files/fine-tune unified | OSS (multimodal); Enterprise (batch/files/fine-tune) |
| Fallback | Yes: weighted fallbacks, local fallback, breakers | Yes | OSS gateway |
| Retries | Partial: candidate fallback only, no configured retry count found | Yes: up to 5, exponential backoff | OSS gateway |
| Load balancing | Partial: weighted random order of fallbacks, key rotation; no primary-pool split | Yes: weighted across keys/providers | OSS gateway |
| Conditional routing | Partial: CEL on model name and request fields in rules; LLM classifier | Yes: metadata, params, URL path | All plans |
| Capability-aware pruning | Yes: fail-open pruning on vision, context, etc. | No documented equivalent (unverified) | n/a |
| Semantic / LLM-classifier routing | Yes: LLM classifier over classes | No documented equivalent (semantic caching only; unverified) | n/a |
| Budgets / spend tracking | No | Yes | Enterprise (select Pro) |
| Rate limits | No | Yes | Enterprise (select Pro) |
| Virtual keys / teams / RBAC / SSO | Partial: static virtual keys; GitHub SSO for dashboard only | Yes: orgs, workspaces, RBAC, SSO/SCIM | Dev/Pro; RBAC Pro+; SSO/SCIM Enterprise |
| Caching | No | Yes: simple and semantic | Simple all plans; semantic select Enterprise |
| Guardrails / PII | No | Yes | Basic Dev; PII Pro+; custom Enterprise |
| Model aliases and passthrough exposure | Yes: ordered first-match glob aliases and wildcard passthrough per provider, serving-tier variants (`model:free`) | Partial: `@provider/model` slugs from a catalog; aliases only via conditional routing on the `model` param; no glob aliasing found (unverified) | OSS / all plans |
| Capability knowledge | Yes: upstream discovery, offline embedded table, per-model overrides, per-value provenance in errors, logs and dashboard; fail-open | Partial: model catalog with pricing and overrides (cost-oriented); no capability-based request pruning documented (unverified) | Hosted catalog |
| Thinking / request-form translation | Yes: `thinking_levels` nearest-level mapping, `thinking_form`, `sampling_params`, `output_limit_field`; recorded as `thinking_mapping` | Partial: `output_config.effort` mapped across Anthropic, OpenAI o-series, Gemini 2.5; Anthropic `thinking` dropped on adapter providers | All plans |
| Responses API | Yes: passthrough, translation to Chat/Messages, server-held-state pinning for `previous_response_id`/`conversation` (translated responses are not stored) | Yes: Open Responses compliant over all providers; state pinning not documented (unverified) | All plans |
| `GET /v1/models` | Yes: one superset for OpenAI, Anthropic and TypeSafe SDKs; health `marv_*` annotations, `<id>:local-only` entries, Anthropic paging, key-filtered | Partial: the gateway forwards `/v1/models` to the control plane or the provider; no health annotations found (unverified) | Hosted / OSS |
| Catch-all and response headers | Yes: top-level `routing.catch_all` for unknown names only, `response_model_mode`, `X-Marv-Model`/`Route`/`Request-ID` | Partial: `default` target in conditional routing; `x-portkey-trace-id`, `x-portkey-cache-status`, retry-attempt headers | All plans |
| Client-disconnect cancel, first-token deadline | Yes: upstream cancel on disconnect frees GPU slots; pre-first-byte fallback boundary, TTFT deadline scaled by input size | Partial: request timeout (ms) on the whole request; disconnect cancel and a first-token deadline not found (unverified) | All plans |
| Config interpolation and validation | Yes: `${env.VAR}` fail-on-unset, YAML anchors, cycle and weight checks (`marv -validate`); no hot reload | Partial: JSON configs validated by the gateway or control plane; env interpolation not found (unverified) | OSS / hosted |
| Health checking | Yes: zero-token provider-native probes plus passive signals; upstream-reported `marv_tokens_total`, never estimated | Partial: passive circuit breaker only (no active probes found, unverified); token and cost analytics in hosted logs | All plans / hosted |
| Circuit breaker | Yes: per model or shared `gpu_pool` scope, hysteresis, single-canary half-open, queue depth as preference, token-normalized TTFT | Yes: failure count or percentage, status codes, cooldown, inherited; breaker bypassed if all open; no canary documented | All plans |
| Multi-dialect providers | Yes: `endpoint.dialects`, `dialect_base_urls`, `dialect_auth`; virtual-model dialect narrowing; `dialect` available in CEL rules | None found (unverified); adapters translate from the unified API | n/a |
| Sticky sessions and escalation | Yes: session ID hierarchy (`X-Marv-Session-ID`, `prompt_cache_key`, `metadata.session_id`, Claude Code `metadata.user_id`); `high_water_mark` or `reclassify_on_trigger` | Partial: sticky load balancing on configured `hash_fields`, TTL, Redis-backed; no escalation | All plans |
| `count_tokens` | Yes: upstream passthrough with local-estimate fallback (`X-Marv-Token-Count`) | Partial: routed to provider (Anthropic, Bedrock); no local estimate found | All plans |
| Local-only / data-locality enforcement | Yes: `:local-only`, `force_local_only`, transport guard | Partial: hybrid keeps prompts in your VPC; no per-request fail-closed local-only routing documented (unverified) | Enterprise |
| API translation (OpenAI/Anthropic) | Yes: chat, Responses, Messages, streaming, tools, thinking | Yes: unified OpenAI-style API over providers | OSS gateway |
| Observability | Partial: JSON logs, Prometheus, OTLP; no storage | Yes: logs, traces, analytics UI | Hosted plans (OSS has none) |
| Admin UI | Partial: read-only dashboard | Yes: full management UI | Hosted plans |
| Dynamic control plane / API | Partial: opt-in REST and MCP, in-memory overrides | Yes: hosted control plane, admin APIs | Hosted; admin APIs Enterprise |
| HA / multi-replica | No: single replica, in-memory state | Yes (hybrid/enterprise data plane; OSS statelessness unverified) | Enterprise |
| State / storage | None; all in memory | OSS: stateless-ish; hybrid needs cache store (+ optional blob store) | Enterprise |
| Works fully offline / air-gapped | Yes (with local providers) | OSS gateway: yes for core routing (unverified); hybrid: no; air-gapped legacy | OSS / Enterprise legacy |
| Config format | YAML file, validated at startup | JSON configs, managed in UI/API or passed per request | OSS / hosted |

## Where marv differs

- **Fail-closed locality.** `:local-only` on a model name or `force_local_only` on a key prunes non-local targets and adds a transport-level guard; bodies of local-only requests are redacted from debug logs. See [privacy.md](../privacy.md). Portkey's hybrid mode keeps prompts in your VPC but still calls out to its control plane (below).
- **LLM-classifier routing with capability pruning.** A small local model picks a class per request, and targets known not to fit (no vision, window too small) are dropped first, fail-open. See [routing.md](../routing.md) and [capabilities.md](../capabilities.md).
- **Local-engine awareness.** Slot and queue depth for llama.cpp, vLLM and Ollaya feed routing and spillover ([local-providers.md](../local-providers.md), [resilience.md](../resilience.md)).
- **Sticky sessions and escalation** across a conversation, plus first-token deadlines and circuit breakers ([resilience.md](../resilience.md)).
- **No outside dependency.** Single static Go binary, no database, no account, no phone-home. Cost: everything is lost on restart ([admin.md](../admin.md)).
- **Lossless dialect handling** between OpenAI Chat, Responses, Anthropic Messages and TypeSafe ([dialects.md](../dialects.md)). Portkey also translates, but I did not compare fidelity.
- **Capability and request-form fidelity.** marv records where each capability value came from, prunes only on known values, and maps thinking levels and request forms to what each upstream accepts ([capabilities.md](../capabilities.md)). Portkey's catalog is pricing-oriented and its reasoning mapping is narrower as far as I read; I did not test either.
- **Zero-token health and cancellation.** Probes never run completions, and a client disconnect cancels the upstream request so slots free at once ([local-providers.md](../local-providers.md), [resilience.md](../resilience.md)). Aimed at local GPUs; hosted APIs bill either way.
- **Router-mutating control plane** with validated, TTL-bound, audited overrides over REST and MCP, and immutable privacy boundaries ([admin.md](../admin.md)).

## Licensing and limits

- **OSS gateway.** MIT, copyright Portkey, Inc. ([LICENSE](https://raw.githubusercontent.com/Portkey-AI/gateway/main/LICENSE)). `npx @portkey-ai/gateway` serves the gateway on `localhost:8787/v1` and a local console, and works with your own provider keys. The README marks logging/tracing, observability and prompt management as hosted-app features, and semantic caching as hosted/enterprise. Whether the OSS gateway runs fully without any Portkey account or network call is not stated in the README; unverified.
- **Plans** (from Portkey's [feature comparison](https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/product-feature-comparison.mdx); the live pricing page was not reachable):
  - Open Source: no request limit, self-hosted, no logs or retention.
  - Dev: free, 10K requests/month, no overage, 3-day log retention, simple cache with 1-day TTL, up to 3 prompt templates.
  - Pro: $49/month, 100K requests/month, overage $9 per additional 100K up to 3M, 30-day retention, semantic cache, PII/PHI redaction, RBAC.
  - Enterprise: custom. Adds budgets and rate limits for keys, FinOps dashboard, audit logs, admin APIs, SCIM, JWT auth, Okta SSO, BYO encryption key, org-level guardrail enforcement, VPC hosting, private tenancy, data-lake exports, BAA and compliance reports.
  - Search summaries of the pricing page describe the free and Pro limits as recorded logs (10k and 100k) rather than requests; the two sources disagree on wording, so treat the exact meter as unverified. Seat limits were not found.
- **Gated features.** Budgets and rate limits need Enterprise, or Pro only when Portkey enables them ([budgets](https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/ai-gateway/virtual-keys/budget-limits.mdx), [rate limits](https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/ai-gateway/virtual-keys/rate-limits.mdx)). Semantic cache is limited to select Enterprise plans ([caching](https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/ai-gateway/cache-simple-and-semantic.mdx)). Guardrails in the product need a Portkey account and API key; access is BASIC on Developer, plus PARTNER and PRO on Production, plus custom on Enterprise ([guardrails](https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/guardrails.mdx)). The OSS repo has a `plugins` directory with guardrail integrations enabled through `plugins_enabled`, but which checks run without an account was not confirmed.
- **What "self-hosted" means.** The documented enterprise model is hybrid: the data plane (gateway, local config cache, optional log store) runs in your VPC, and Portkey hosts the control plane. Prompts and responses stay in your VPC, but the gateway polls the control plane over outbound HTTPS every minute for configs, keys and prompts, and sends anonymized metrics (model, token counts, latency) out ([architecture](https://raw.githubusercontent.com/Portkey-AI/docs-core/main/self-hosting/hybrid-deployments/architecture.mdx)). A fully air-gapped deployment exists, but per search summaries of Portkey's docs Portkey no longer provisions new ones (existing ones stay supported); that is unverified against the page itself. Hybrid and air-gapped are Enterprise offerings.

## Operating footprint

- **marv:** Go, one static binary or distroless image, stateless Helm chart with `replicaCount: 1`, all state in memory (sticky sessions, drains, overrides, Responses API state maps reset on restart). Apache-2.0. No required outbound calls beyond the providers you configure; the dashboard needs GitHub for SSO. Config is one YAML file with `${env.VAR}` secrets, validated at startup (`-validate`). Multi-replica is documented as unsupported because replicas would miscount concurrency and break stickiness.
- **Portkey OSS gateway:** TypeScript, runs via `npx`, Docker, Node, Cloudflare Workers and others. Configs are JSON, passed per request or referenced by ID from the control plane.
- **Portkey hybrid:** containerized data plane in your cluster (gateway, cache store, optional blob store) that must reach the Portkey control plane and a container registry. Survives temporary control-plane outages from its local cache (7-day TTL on cached items). Scaling and HA details beyond that were not verified.

## Choose Portkey if... / Choose marv if...

Choose Portkey if you:

- need budgets, per-key rate limits, caching, or guardrails and PII redaction in the gateway.
- need embeddings, images, audio, realtime, batch or files through the same gateway, or a long tail of providers.
- need teams, RBAC, SSO, audit logs and a managed UI, and accept a hosted control plane or an Enterprise contract.
- need multi-replica HA and vendor support.
- are fine with the free open-source gateway alone and want simple fallback, load balancing and retries across many cloud providers with the least work.

Choose marv if you:

- route between local servers (llama.cpp, vLLM, Ollaya) and cloud models and want slot and queue awareness.
- need `:local-only` as a hard, per-request or per-key guarantee, with no control plane or account involved.
- want LLM-classifier routing with capability pruning, and a router state that agents can drain and re-route over MCP.
- want a single small binary with no database, and can accept a single replica, restart-resets-state, no budgets or rate limits, and only chat-style endpoints.

## Sources

All accessed 2026-12-05. `portkey.ai`, `docs.portkey.ai` and the GitHub REST API were not reachable from the research environment (host not allowed), so primary pages there were not read directly.

- https://github.com/Portkey-AI/gateway: README (MIT, features, `npx` quickstart, 250+ LLMs claim, hosted-only labels, MCP gateway, Gateway 2.0 pre-release note), releases page (v1.15.2 latest, year not shown).
- https://raw.githubusercontent.com/Portkey-AI/gateway/main/LICENSE: MIT, Portkey, Inc.
- https://raw.githubusercontent.com/Portkey-AI/gateway/main/package.json: version 1.15.2.
- https://github.com/Portkey-AI/gateway/tree/main/plugins: guardrail plugin directories.
- https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/product-feature-comparison.mdx: plans, prices, limits, feature tiers.
- https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/ai-gateway/virtual-keys/budget-limits.mdx: budget tier gating.
- https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/ai-gateway/virtual-keys/rate-limits.mdx: rate-limit tier gating.
- https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/ai-gateway/cache-simple-and-semantic.mdx: caching modes, tiers, self-hosted semantic cache setup.
- https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/ai-gateway/conditional-routing.mdx: conditional routing operators and plans.
- https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/guardrails.mdx: guardrail types and plan access.
- https://raw.githubusercontent.com/Portkey-AI/docs-core/main/self-hosting/hybrid-deployments/architecture.mdx: hybrid data plane/control plane split, outbound connectivity, cache.
- https://raw.githubusercontent.com/Portkey-AI/docs-core/main/product/ai-gateway/circuit-breaker.mdx, `automatic-retries.mdx`, `request-timeouts.mdx`, `load-balancing.mdx`, `responses-api.mdx`, `messages-api.mdx`: breaker fields and bypass, retry codes and `Retry-After`, timeouts, sticky `hash_fields`, Responses/Messages coverage, `output_config.effort`.
- Shallow clone of `Portkey-AI/gateway` (`src/index.ts` routes, `src/handlers/modelsHandler.ts`, `messagesCountTokensHandler.ts`) and `Portkey-AI/docs-core` (`product/model-catalog/`, `grpc.mdx` response headers): `/v1/models` forwarding, `count_tokens`, catalog pricing overrides. Read only, nothing run.
- Web search summaries (not primary pages) of https://portkey.ai/pricing, https://portkey.ai/docs/self-hosting/hybrid-deployments and https://portkey.ai/docs/enterprise/poc: log-cap wording and the claim that new air-gapped deployments are no longer provisioned. Unverified.
- Unverified on the Portkey side (searched docs-core and gateway source, nothing found, absence not proven): glob model aliasing, capability-based pruning, Responses state pinning, `/v1/models` health annotations, client-disconnect cancellation, first-token deadline, env-var interpolation in configs, active health probes, native multi-dialect providers, local `count_tokens` estimate, `x-portkey-*` header parity.
