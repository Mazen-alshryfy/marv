# marv vs Helicone AI Gateway

Helicone is best known as an LLM observability platform. Its "AI Gateway" exists in two forms: a hosted gateway on Helicone cloud (credits, a model registry, 100+ providers, automatic cross-provider failover) and a separate open-source Rust gateway you can self-host. The Rust gateway is a lightweight OpenAI-compatible proxy with latency and weighted load balancing, retries, rate limiting and caching, but it is chat-completions only, still tagged beta, and its repository has had no commits since 2025-11-20. Helicone itself was acquired by Mintlify in March 2026 and is described as in maintenance mode. marv is narrower and config-file driven; its differentiators are fail-closed local-only enforcement and capability-aware classifier routing.

> As of 2026-12-05; Helicone ai-gateway v0.2.0-beta.30 (latest tag, 2025-07-20; `main` at `9649b27`, 2025-11-20); Helicone platform `main` at `9254d10` (2026-11-17); marv v0.3.1.

Scope: gateway features only. Helicone's observability product (sessions, datasets, prompts, evals, alerts) is out of scope except where the gateway depends on it. Three things are called "Helicone" below and are tagged separately: the open-source Rust gateway *(OSS gateway)*, the self-hostable platform *(self-hosted platform)* and the hosted service *(Helicone cloud)*; plan limits are tagged *(paid)*.

## What Helicone does that marv doesn't

- **Many more providers and a model registry.** The cloud gateway claims 100+ models behind one OpenAI-style endpoint, resolves a bare model name to every provider that serves it, and picks the cheapest first, failing over on rate limits, timeouts and server errors. *(Helicone cloud)* Helicone can hold the provider keys itself ("credits", stated 0% markup) so you need no provider accounts. The Rust gateway's embedded `providers.yaml` lists 10 providers (OpenAI, Anthropic, Gemini, Mistral, Groq, DeepSeek, xAI, Hyperbolic, Ollama, Bedrock) despite the README's "20+" claim. *(OSS gateway)* marv has no catalogue and no managed keys; you configure every provider and key yourself.
- **Cost-based and latency-measured balancing.** The Rust gateway ships `provider-weighted`, `balanced-latency` (power-of-two-choices with PeakEWMA), `model-weighted` and `model-latency` strategies selectable per router in YAML. *(OSS gateway)* The README also advertises a cost-optimised strategy; I did not find one in `config/balance.rs`, so treat it as unverified. marv has weighted fallbacks and slot/queue-aware spillover for local servers, but no latency-measured ranking of cloud providers.
- **Request-level provider routing syntax.** Fallback chains and exclusions in the model string (`gpt-4o-mini/azure,gpt-4o-mini`, `!openai,gpt-4o-mini`), BYOK-first then managed-key fallback, and provider pinning. *(Helicone cloud; documented in the platform repo's `docs/gateway/provider-routing.mdx`)*
- **Rate limiting.** Per-API-key GCRA limits in the Rust gateway, in-memory or Redis-backed. *(OSS gateway, requires authentication to be enabled)* The platform documents custom rate limits by request count, cost or custom property via a `Helicone-RateLimit-Policy` header. *(Helicone cloud)* marv has none; it only reacts to upstream `429`s.
- **Response caching.** Cache-Control-style directive with buckets and a seed; the code supports `in-memory` (256 MB default) and Redis stores. *(OSS gateway)* The README also mentions S3, which I did not find in `config/cache.rs`. The hosted proxy caches on Cloudflare's edge. *(Helicone cloud)* marv has no response cache and no semantic cache.
- **Retries with backoff.** Exponential or constant retry policy with `max-retries`. *(OSS gateway)* marv falls back before first byte but never retries the same target.
- **Request logging, cost tracking and a full analytics UI.** Per-request logs, sessions, users, custom properties, cost computed from a public pricing database, alerts, webhooks, datasets, prompts. *(Helicone cloud, or self-hosted platform)* marv logs routing decisions and exposes Prometheus/OTLP, but keeps no request history and its dashboard is read-only and small.
- **Authentication tied to a control plane.** Gateway clients authenticate with Helicone API keys, validated against the control plane over HTTP/WebSocket (`helicone.features: auth|observability|all`). *(OSS gateway, but needs a Helicone cloud account or a self-hosted platform)* marv uses static virtual keys in YAML.
- **LLM security checks.** Prompt-injection and anomaly detection using Meta security models. *(Helicone cloud; documented in `docs/features/advanced-usage/llm-security.mdx`)* marv has no guardrails or PII filtering.
- **Prompt management through the gateway, OpenTelemetry export, and a cloud deployment target.** *(OSS gateway for OTLP; prompts need the control plane)*
- **Unified reasoning controls on the hosted gateway.** One `reasoning_effort` / `reasoning_options.budget_tokens` pair (and `reasoning.effort` on Responses) is translated for each provider, and the hosted gateway serves the Responses API for Anthropic models too. *(Helicone cloud; `docs/gateway/concepts/{reasoning,responses-api}.mdx`)* marv's mapping is finer (per-model level sets) but has no budget parameter of its own and, for Responses, no retrieve/cancel endpoints.
- **Hosted option with a free tier.** No infrastructure to run at all. *(Helicone cloud, free plan; see limits below)* marv is self-host only.

What Helicone does *not* appear to have, verified in the Rust gateway source: embeddings, images, audio, or other non-chat endpoints (only `chat/completions` routes exist in `router_details.rs` and `endpoints/openai/`), an MCP gateway, budgets as a first-class object, or RBAC/SSO (not found in the gateway code; platform-side org roles exist).

## At a glance

| Feature | marv | Helicone | Helicone tier |
|---|---|---|---|
| Provider breadth | Partial: OpenAI/Anthropic-compatible clouds, llama.cpp, vLLM, Ollaya, TypeSafe | Yes: 100+ models claimed (cloud); 10 providers in Rust gateway | Cloud for 100+; OSS gateway for 10 |
| Endpoints beyond chat | No: chat, responses, messages, count_tokens, models | Rust gateway: chat only. Cloud docs also cover Responses API and image generation | Cloud |
| Routing / load balancing | Yes: CEL rules, virtual models, weighted fallbacks, sticky sessions | Yes: weighted and latency (P2C + PeakEWMA) per router; cheapest-first on cloud | OSS gateway; cloud |
| Fallbacks / retries | Partial: pre-first-byte fallback, key rotation, circuit breakers; no same-target retry | Yes: retries with backoff; cloud failover across providers, user-ordered chains | OSS gateway; cloud |
| LLM-classifier routing | Yes: named classes, nesting | No (not found) | n/a |
| Capability-aware pruning | Yes: known-incompatible targets pruned, fail-open | Partial: cloud registry maps model to providers; no vision/context-window pruning found | Cloud |
| Budgets | No | Not as a gateway object; cost tracking and cost-based rate limits (cloud docs) | Cloud |
| Rate limits | No | Yes: per-API-key GCRA in gateway; policy header on cloud | OSS gateway (needs auth); cloud |
| Keys / auth / RBAC / SSO | Static virtual keys, `allowed_models`, `force_local_only`; GitHub SSO for dashboard | Helicone API keys checked against a control plane; org roles in platform. SSO unverified | OSS gateway + platform; paid tiers for seats |
| Caching | No | Yes: in-memory or Redis in gateway; edge cache on cloud. No semantic cache found | OSS gateway; cloud |
| Guardrails / PII | No | LLM security checks documented; no PII redaction found in gateway | Cloud |
| Local-only / data-locality | Yes: `:local-only`, `force_local_only`, fail-closed pruning plus egress guard | No equivalent found. Provider pinning and `!provider` exclusions exist; Ollama provider supported; EU region choice on cloud | n/a |
| API translation | Yes: OpenAI Chat, Responses, Anthropic Messages, TypeSafe | Yes: OpenAI-format in, mapped to Anthropic, Gemini, Bedrock, Ollama | OSS gateway |
| Observability | Prometheus, JSON logs, optional OTLP, routing-decision logs | OTLP logs/metrics/traces from gateway; full request log store and analytics via Helicone | OSS gateway (OTLP); platform or cloud |
| Admin UI | Read-only dashboard | Full analytics UI; cloud has a router config wizard | Platform; cloud |
| Control plane / API | REST/MCP for drains and route overrides | Gateway pulls router config from the control plane over WebSocket; REST API | Platform; cloud |
| HA / horizontal scale | No: single replica | Gateway is stateless-capable with Redis for cache and limits; platform has a Helm chart | OSS gateway; Helm chart is enterprise-contact |
| State / storage | None; in memory | Gateway: none required (optional Redis). Platform: Postgres, ClickHouse, MinIO/S3, Redis, Kafka (compose file) | See Operating footprint |
| MCP | MCP for own control plane only | Platform ships an MCP server for data access; no MCP gateway found | Platform |
| Config format | YAML, `${env.VAR}` (unset is a load error), YAML anchors, CEL; `marv -validate`; no hot reload | YAML (`routers:` with `load-balance`), `AI_GATEWAY__`-prefixed env overrides; load-time checks that router providers and model mappings resolve (`validation.rs`). Interpolation, anchors, cycle checks and reload behaviour of the OSS gateway: unverified | OSS gateway |
| Model aliasing / passthrough globs / tier variants (`model:free`) | Ordered first-match glob aliases per provider, glob passthrough exposure, serving-tier variants linked by `marv_variant_of` | Static embedded `model-mapping.yaml` (model to per-provider equivalents), overridable via `model-mappings` in config. No glob aliases or tier variants found | OSS gateway |
| Capability knowledge (discovery, embedded table, overrides, provenance) | Yes: upstream metadata, offline table, per-model/provider overrides, per-value provenance in errors, logs and dashboard; fail-open | None found in gateway source; model support is the static provider/model mapping. Cloud registry internals: unverified | n/a |
| Thinking-level and request-form translation | `thinking_levels` nearest-level mapping, `thinking_form`, `sampling_params`, `output_limit_field`; recorded as `thinking_mapping` | Yes: unified `reasoning_effort` (`low`/`medium`/`high`) and `reasoning_options.budget_tokens` translated per provider (documented; Gemini needs the effort set). No per-model level sets or request-form overrides found | Cloud |
| Responses API | Passthrough, translation to Chat/Messages, state pinning for `previous_response_id`/`conversation` to the creating target and key | Cloud documents Responses API for OpenAI and Anthropic models. Server-held-state pinning: none found (unverified). Rust gateway: chat only | Cloud |
| `GET /v1/models` | One superset for OpenAI, Anthropic and TypeSafe SDKs; health status; `marv_*` fields; `<id>:local-only` entries; key-filtered; Anthropic-style paging | Cloud: OpenAI-compatible list of supported models (plus a multimodal variant). Health annotations, key filtering: none found (unverified). Rust gateway: not found | Cloud |
| Unknown-model catch-all, response attribution | `routing.catch_all`, `response_model_mode`, `X-Marv-Model`/`-Route`/`-Request-ID` | Response headers for provider and provider request ID, on by default (`response_headers.rs`). No catch-all found | OSS gateway |
| Client-disconnect cancellation, TTFT deadline, pre-first-byte boundary | Upstream cancelled on disconnect; first-token deadline triggers fallback | Records a time-to-first-token histogram; no first-token deadline or disconnect-cancel logic found in `src` (grep only; unverified) | OSS gateway |
| Health checking and token metrics | Zero-token active probes plus passive signals; `marv_tokens_total` from upstream usage, never estimated | Passive only: 5xx error-ratio window with grace period removes a provider from balancing (`monitor.rs`); `provider_health` gauge. No active probes or token counter found in gateway metrics; cloud derives cost from usage | OSS gateway; cloud |
| Circuit-breaker detail (`gpu_pool` scope, hysteresis, single canary, queue depth as preference) | Yes | Error-ratio threshold (default 0.15) with grace period; no half-open canary, shared GPU scope or queue signal found | OSS gateway |
| Native multi-dialect providers, dialect-aware routing | `endpoint.dialects`, `dialect_base_urls`, `dialect_auth`; virtual-model dialect narrowing; `dialect` in CEL rules | None found: one fixed client format, mapped per provider (unverified beyond the mappers) | n/a |
| Sticky sessions and escalation | Session ID hierarchy (header, `prompt_cache_key`, `metadata`, Claude Code `user_id`); `high_water_mark` / `reclassify_on_trigger` | None found in the gateway; cloud "sessions" are an observability feature (`docs/gateway/overview.mdx`) | n/a |
| `count_tokens` | Upstream passthrough, local-estimate fallback | None found (unverified) | n/a |

## Where marv differs

- **Locality is a per-request invariant.** `:local-only` or `force_local_only` prunes every non-local target, promotes `local_fallback`, fails with `403`/`503` if nothing local remains, and a transport guard aborts non-local egress. See [privacy.md](../privacy.md). Helicone's own materials describe data residency as choosing a region or pinning a provider; I found no fail-closed equivalent. Note that the Rust gateway's useful modes (auth, observability) call out to the Helicone control plane, so a fully air-gapped setup needs `features: none`, which the source warns means no authentication.
- **Routing is the product.** Nested virtual models, weighted fallbacks and an LLM classifier with named classes, pruned by capability and health first. See [virtual-models.md](../virtual-models.md), [routing.md](../routing.md), [capabilities.md](../capabilities.md). Helicone's strategies pick among providers or models by weight and latency; they do not classify the request.
- **Local inference awareness.** Slot and queue depth from llama.cpp, vLLM and Ollaya drive spillover; sessions stick for KV-cache locality. See [resilience.md](../resilience.md), [local-providers.md](../local-providers.md). Helicone supports Ollama as a provider but I found no equivalent signals.
- **Capability knowledge with provenance, fail-open.** marv resolves what each model can do from discovery, an offline table and overrides, shows where every value came from, and prunes only on known gaps. See [capabilities.md](../capabilities.md). I found no equivalent in the Rust gateway, whose model support is a static mapping.
- **Failure handling around streams and local GPUs.** Client disconnects cancel the upstream request, the first-token deadline allows fallback before the first byte, health probes spend no tokens, and Responses follow-ups are pinned to the target and key holding the state. See [resilience.md](../resilience.md), [responses-api.md](../responses-api.md). Helicone's passive error-ratio monitor does not cover these cases as far as I found.
- **No account, no control plane dependency.** marv never contacts a vendor service. One Go binary, one YAML file.
- **A maintained, single-licence codebase.** marv is under active development with one licence (see below).

## Licensing and limits

- **Licences, as found in the repositories.**
  - Open-source gateway (`Helicone/ai-gateway`): the `LICENSE` file is GNU GPL v3. The commit at `main` HEAD (`9649b27`, 2025-11-20) is titled "Update license from Apache 2.0 to GPL v3.0". However `README.md` and `Cargo.toml` still say Apache-2.0, so the repository is internally inconsistent. The `LICENSE` file is the governing text; I could not find an announcement explaining the change. GPL v3 is copyleft: embedding or modifying and distributing the gateway carries obligations that Apache-2.0 does not.
  - Platform (`Helicone/helicone`): Apache-2.0 (`LICENSE`, README and docs agree).
  - Helicone cloud: proprietary hosted service.
- **Maintenance status.** The gateway's last commit is 2025-11-20 and its latest tag is `v0.2.0-beta.30` (2025-07-20); it is still labelled "Public Beta". No release has been cut in over a year, and the CHANGELOG ends at beta.29. The platform repository is still receiving commits (`9254d10`, 2026-11-17). Secondary sources (PostHog and OpenObserve posts, DEV Community, search results only; I could not open them) report that Mintlify acquired Helicone on 2026-03-03 and that the product is in maintenance mode with security fixes, bug fixes and new model support only. I could not open Helicone's or Mintlify's own announcements (hosts blocked), so this is **reported by search snippets, not verified first-hand**. One snippet claimed a later separation from Mintlify; other results contradicted it and it is unverified. Treat roadmap and long-term support as uncertain.
- **Free / paid / hosted-only.**
  - Needs the control plane (Helicone cloud or self-hosted platform): gateway authentication by Helicone API key, request logging to Helicone, prompts, router configs managed in the UI.
  - Needs Helicone cloud: the 100+ provider registry, credits and managed keys, cheapest-first cross-provider failover, edge caching, LLM security.
  - Standalone in the OSS gateway: YAML routers, balancing, retries, caching, rate limiting (only with auth on), OTLP.
- **Plan limits (aggregator sites, unverified against helicone.ai/pricing, which I could not reach).** Free "Hobby": 10,000 requests/month, 1 GB storage, 1 seat, about 7-day retention. Pro: reported at $79/month with unlimited seats, 1,000 logs/minute and about one month retention. Team: reported $799/month, about 3 months retention. Enterprise: custom. Sources conflict on history (an earlier $20/user Pro) and the platform README itself states only the 10k requests/month free tier.
- **Documented vs verified.** Source-code facts above were read from shallow clones of both repos; nothing was run. Cloud features are "documented as available" from the platform repo's `docs/` directory.
- marv has a single tier: Apache-2.0, no gated features (see the repository `LICENSE`).

## Operating footprint

- **Rust gateway:** a single binary (npx wrapper, Docker, Fly/Render/Terraform examples in `infrastructure/`). README claims ~64 MB memory and ~30 MB binary; these are vendor numbers, not checked. State is optional: in-memory or Redis for cache and rate limits. If auth or observability is on, it keeps a WebSocket to the control plane (cloud or self-hosted Jawn).
- **Self-hosted platform:** per the repo README and `docker/docker-compose.yml`: Next.js web, Jawn API server, Cloudflare-Worker-style proxy workers, Postgres (Supabase for auth/app DB), ClickHouse, MinIO (S3), Redis, plus Kafka and Zookeeper in the compose file. The Helm chart is available only by contacting enterprise@helicone.ai. Jawn no longer proxies LLM traffic; the docs say to deploy the AI Gateway alongside it. This is a heavy stack compared with a single binary.
- **marv:** one static Go binary on a distroless image, stateless single-replica Helm `Deployment`, YAML config, no database. Overrides, drains and sticky sessions are lost on restart. See [admin.md](../admin.md).

## Choose Helicone if… / Choose marv if…

Choose Helicone if:

- You want request logs, cost tracking, sessions and analytics, not just routing, and are happy to use the hosted service or run its multi-store platform.
- You want one key, 100+ models and managed provider keys without signing up for each provider.
- You need response caching or per-key rate limits at the gateway.
- You are comfortable with a project in reported maintenance mode, and (for the Rust gateway) with a beta, GPL v3 codebase that has not had a release in over a year.

Choose marv if:

- Data locality must fail closed per request, with no vendor control-plane dependency.
- Your traffic is chat/responses/messages to local servers plus a few clouds, and you want classifier routing with capability pruning, sticky sessions and slot-aware spillover.
- You want a small stateless binary and a reviewable YAML file, and can accept single-replica operation and loss of runtime state on restart.
- You do not need caching, rate limits, budgets, guardrails or request-log storage in the gateway, or you will provide them elsewhere.

## Sources

All accessed 2026-12-05. Unreachable from this environment (DNS blocked): `docs.helicone.ai`, `www.helicone.ai`, `helicone.ai`, `mintlify.com`, `posthog.com`, `agentsindex.ai`. The GitHub API (`gh`) was also refused for both repositories. Web search worked; its results are summaries and are marked as secondary above.

- https://github.com/Helicone/ai-gateway, shallow clone at `9649b27` (2025-11-20): `LICENSE` (GPL v3), `README.md`, `Cargo.toml` (version 0.2.0-beta.30, `license = "Apache-2.0"`), `CHANGELOG.md`, `ai-gateway/config/embedded/providers.yaml`, `ai-gateway/src/config/{balance,rate_limit,cache,retry,helicone,deployment_target}.rs`, `ai-gateway/src/middleware/auth.rs`, `ai-gateway/src/router/router_details.rs`, `SIDECAR.md`, `ai-gateway/config/local.yaml`. Tags via `git ls-remote`; tag date via `git fetch` of `v0.2.0-beta.30`.
- https://github.com/Helicone/helicone, shallow clone at `9254d10` (2026-11-17): `LICENSE` (Apache-2.0), `README.md` (architecture, free tier, Helm contact), `docker/docker-compose.yml`, `docs/gateway/{overview,provider-routing}.mdx`, `docs/features/advanced-usage/{caching,custom-rate-limits,llm-security}.mdx`, `docs/getting-started/self-host/docker.mdx`, `docs/references/open-source.mdx`. Added later: `docs/gateway/concepts/{reasoning,responses-api,error-handling}.mdx`, `docs/gateway/overview.mdx`, `docs/rest/ai-gateway/get-v1models.mdx`.
- Additional gateway source read: `ai-gateway/config/embedded/model-mapping.yaml`, `ai-gateway/src/config/{model_mapping,monitor,response_headers,validation,providers,mod}.rs`, `ai-gateway/src/metrics/mod.rs` (metrics: `error_count`, `provider_health`, `request_count`, `response_count`, `tfft_duration`, cache counters; no token counter), grep of `ai-gateway/src` for cancel/disconnect/sticky/half-open (no hits).
- Unverified (absence claims rest on grep, or on cloud docs I could not see): OSS-gateway env interpolation, anchors, cycle checks and hot reload; Responses state pinning; `/v1/models` health annotations and key filtering; disconnect cancellation and first-token deadlines; `count_tokens`; native multi-dialect declaration; cloud registry capability metadata.
- Web search summaries (secondary, not opened): Mintlify acquisition and maintenance mode (https://www.helicone.ai/blog/joining-mintlify, https://mintlify.com/blog/mintlify-acquires-helicone, https://posthog.com/blog/best-helicone-alternatives, https://openobserve.ai/blog/migrate-from-helicone-to-openobserve/); licence change commentary (https://agentsindex.ai/blog/litellm-vs-portkey-vs-helicone-ai-gateway); pricing aggregators (https://www.truefoundry.com/blog/helicone-pricing, https://costbench.com/software/ai-observability/helicone/).

marv claims were checked against `/home/user/marv` (`README.md`, `docs/*.md`; no embeddings, caching or rate-limit code under `internal/`).
