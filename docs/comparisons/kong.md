# marv vs Kong AI Gateway

Kong AI Gateway is the set of AI plugins (and, since 2.x, a Konnect-hosted AI control plane) that runs on Kong Gateway, an Nginx/OpenResty-based API gateway with a large plugin ecosystem, auth, rate limiting, clustering and a management API. The licensing is split: the open-source gateway (Apache 2.0) contains only the basic AI plugins (AI Proxy, Prompt Decorator/Guard/Template, Request/Response Transformer), while AI Proxy Advanced (load balancing, retries, semantic routing), AI Semantic Cache, token and cost rate limiting, PII sanitizing, MCP and A2A proxying need a paid AI or Enterprise license, and the OSS release line appears to have stopped at 3.9.x. Honest verdict: Kong is a far broader and more mature gateway, and for shared, multi-tenant or multi-replica LLM traffic it is the better choice if you can pay for it; marv is a narrow, free, single-replica router whose edge is LLM-classifier routing and fail-closed local-only handling.

> As of 2026-12-05; Kong Gateway OSS 3.9.5 (latest GitHub release; `master` at 3.10.0-alpha, commit e329db8), Kong Gateway Enterprise 3.16.0.4, Kong AI Gateway 2.3.3 (Konnect); marv v0.3.1.

Scope: gateway features only. Kong's service mesh, developer portal, event gateway and non-AI API management get this one line and nothing more. Kong's docs sites (`developer.konghq.com`, `docs.konghq.com`) could not be reached from this session; claims come from the Kong source repo and from the docs repo's markdown (`Kong/developer.konghq.com`), so they are "documented as available", not hands-on verified.

## What Kong does that marv doesn't

- **Much wider provider and endpoint coverage.** The OSS `ai-proxy` schema accepts nine providers (OpenAI, Azure, Anthropic, Cohere, Mistral, Llama2, Gemini, Bedrock, Hugging Face) and three route types: `llm/v1/chat`, `llm/v1/completions` and `preserve` (passthrough) *(OSS; `kong/llm/schemas/init.lua`)*. The current docs list more providers (Databricks, SageMaker, vLLM, Ollama, xAI, DeepSeek, Cerebras and others, plus a TypeSafe page) and route types such as audio and assistants; whether those are in the OSS 3.9 plugin is not verified *(current docs; tier unverified, likely newer than OSS 3.9)*. marv serves only chat completions, responses, messages, count_tokens, models and systemone (checked in `internal/proxy/proxy.go`).
- **Load balancing across models.** AI Proxy Advanced offers weighted round-robin, consistent-hashing, least-connections, lowest-usage (tokens or cost), lowest-latency, semantic and priority algorithms, with `retries`, `failover_criteria` (for example `http_429`, `http_500`, timeouts) and per-target timeouts *(Enterprise, AI license)*. Plain AI Proxy has a single model target and none of this *(OSS)*. marv has weighted fallbacks and local-server-aware spillover but no latency-, usage- or cost-based balancing.
- **Semantic routing.** The `semantic` algorithm routes by embedding similarity between the prompt and target descriptions, using a vector database such as Redis *(Enterprise)*. marv's counterpart is an LLM classifier rather than embeddings (see below).
- **Token and cost rate limits.** AI Rate Limiting Advanced limits by total, prompt or completion tokens, or by cost computed from configured `input_cost`/`output_cost`, with local, cluster or Redis-backed strategies *(Enterprise, AI license)*. The docs note that cost is only reflected on the next request and that concurrent requests can exceed the limit. The generic `rate-limiting` plugin is request-count based *(OSS)*. marv has neither (no limiter code found in `internal/`).
- **Cost tracking and analytics.** The OSS repo's Prometheus plugin exports `ai_llm_requests_total`, `ai_llm_cost_total` and `ai_llm_tokens_total` per provider and model *(OSS; `kong/plugins/prometheus/exporter.lua`)*. Kong AI Gateway 2.x adds model price catalogs and cost management in Konnect *(Konnect; per docs)*. marv has no spend or budget concept; I did not find per-key budget enforcement in Kong's docs either beyond cost-based rate limits, which is unverified.
- **Semantic caching.** AI Semantic Cache stores LLM responses keyed by embedding similarity in a vector database *(Enterprise, AI license)*. marv has no response cache.
- **Guardrails and PII handling.** AI Prompt Guard (allow/deny regex on prompts) is *(OSS)*. AI Semantic Prompt Guard, AI Semantic Response Guard, AI Sanitizer (PII in request and response bodies), and integrations for Lakera Guard, Azure Content Safety, AWS Guardrails and GCP Model Armor are *(Enterprise, AI license)*. marv does no content filtering, PII redaction or moderation.
- **Request and response rewriting by an LLM.** AI Request/Response Transformer call a second LLM to rewrite bodies *(OSS)*; Prompt Decorator and Prompt Template inject or template messages *(OSS)*. marv has no equivalent.
- **MCP and A2A gateway.** AI MCP Proxy turns REST APIs into MCP tools or fronts upstream MCP servers, with AI MCP OAuth2 for authorization; AI A2A Proxy covers agent-to-agent traffic *(Enterprise, AI license)*. marv's MCP surface is only its own admin control plane.
- **Auth, mTLS and tenant identity.** Key-auth, JWT, basic-auth, HMAC, OAuth2, LDAP and ACL plugins are *(OSS)*; OpenID Connect and mTLS-auth plugins are *(Enterprise)*; RBAC, workspaces and SSO for the admin tooling are Enterprise features *(per docs; exact tier of each not checked)*. Consumers and consumer groups can carry per-consumer plugin configuration. marv has static `virtual_keys` with `allowed_models` and terminates no TLS.
- **Real HA and horizontal scale.** Hybrid mode (control plane plus many data planes) and DB-less mode are documented topologies; the `cluster_mtls` setting appears in the OSS `kong.conf.default`. marv is single-replica with all state in memory ([spec.md](../spec.md)).
- **Control plane and tooling.** Admin API, declarative config with decK, Kong Manager UI (the OSS README advertises it on :8002), `kongctl`, Kubernetes Ingress Controller and Operator *(OSS for Admin API, decK and KIC; Konnect adds a hosted control plane)*. marv's dashboard is read-only and its control plane only drains targets and patches routes in memory ([admin.md](../admin.md)).
- **Observability breadth.** Prometheus, OpenTelemetry, Zipkin, Datadog, StatsD and log plugins *(OSS)*, with AI-specific log statistics and payload logging via the `logging` block of `ai-proxy` *(OSS)*; analytics dashboards in Konnect *(Konnect)*. marv offers Prometheus, structured decision logs and OTLP traces ([observability.md](../observability.md)).
- **Secrets and config tooling beyond env vars.** Kong resolves secrets through vault references (an `env` vault ships in the OSS tree) and, in AI Gateway 2.x, an AI Vault backed by AWS, GCP, Azure or HashiCorp Vault *(OSS for core vaults; AI Vault Konnect, per docs)*. marv has only `${env.VAR}` interpolation, and no hot reload (restart to apply).
- **Ecosystem and maturity.** Plugins in Lua, Go, JavaScript and Wasm, a plugin hub, vendor support and SLAs *(Enterprise/Konnect for support)*.

## At a glance

| Feature | marv | Kong | Kong tier |
|---|---|---|---|
| Provider breadth | Partial: OpenAI/Anthropic/TypeSafe-dialect upstreams, local llama.cpp/vLLM/Ollaya | Yes: 9 in OSS source, more in current docs | OSS (basic); newer ones unverified |
| Endpoints beyond chat | No: responses, messages, count_tokens, systemone, models only | Partial: completions, passthrough in OSS; more route types in current docs | OSS / unverified |
| Routing / load balancing | Partial: CEL rules, virtual models, weighted fallbacks | Yes: 7 balancer algorithms | Enterprise (AI Proxy Advanced) |
| Semantic routing | No (LLM classifier instead) | Yes: embedding similarity, needs vector DB | Enterprise |
| Fallbacks/retries | Yes: pre-first-byte fallbacks, breakers, key rotation | Yes: retries, failover criteria, priority groups | Enterprise (AI Proxy Advanced) |
| LLM-classifier routing | Yes: small model picks a class | No (documented) | n/a |
| Capability-aware pruning | Yes: vision, context window, fail-open ([capabilities.md](../capabilities.md)) | No (documented) | n/a |
| Token/cost budgets | No | Partial: cost-based rate limits and price catalog; no per-key budget found | Enterprise; catalog Konnect |
| Rate limits (request/token) | No | Yes: request limits; token and cost limits | Request: OSS; token: Enterprise |
| Keys/consumers/RBAC/SSO/mTLS | Partial: static keys, GitHub SSO for dashboard, no TLS | Yes | Keys/JWT/OAuth2 OSS; OIDC, mTLS, RBAC Enterprise |
| Caching | No | Yes: semantic cache; generic proxy-cache | Semantic: Enterprise; `proxy-cache` OSS |
| Guardrails/PII/prompt guard | No | Yes | Regex Prompt Guard OSS; semantic, sanitizer, vendor guards Enterprise |
| Local-only/data-locality | Yes: fail-closed `:local-only`, `force_local_only` ([privacy.md](../privacy.md)) | No built-in notion; approximate with routes and plugins (unverified) | n/a |
| API translation | Yes: chat, responses, messages, streaming, tools | Yes: OpenAI-format to providers; native formats via `preserve` | OSS |
| Observability | Yes: Prometheus, OTLP, decision logs | Yes: Prometheus AI metrics, OTel, many loggers | OSS; dashboards Konnect |
| Admin UI | Partial: read-only | Yes: Kong Manager (read/write) | OSS Manager; RBAC Enterprise |
| Control plane/API | Partial: in-memory REST/MCP overrides | Yes: Admin API, decK, Konnect API | OSS / Konnect |
| HA/clustering | No: single replica | Yes: hybrid CP/DP, DB-less | OSS (per source and README) |
| State/storage | None, lost on restart | DB-less (none) or Postgres; Redis for shared limits/cache | OSS |
| MCP | Control plane only | Yes: MCP proxy, OAuth2, A2A | Enterprise (AI license) |
| Config format | One YAML file, restart to apply | Declarative YAML/JSON, Admin API, Konnect | OSS |
| Config safety | `${env.VAR}` fails on unset; YAML anchors; load-time cycle and weight checks (`marv -validate`) ([virtual-models.md](../virtual-models.md)) | Secrets by Vault references (`kong/vaults/env`, `kong/pdk/vault.lua`); `kong config` CLI; no equivalent routing-graph cycle check found (unverified) | OSS |
| Model aliasing / exposure | Yes: ordered first-match glob aliases, glob passthrough, `model:free` tier variants ([cloud-providers.md](../cloud-providers.md)) | One configured `model.name` per plugin or target; no alias or glob-exposure layer found (unverified) | n/a |
| `GET /v1/models` | Yes: one superset for OpenAI, Anthropic and TypeSafe SDKs, health annotations, `:local-only` variants, key-filtered ([model-list.md](../model-list.md)) | None found (unverified); the `ai-proxy` route types are chat, completions, preserve (and `llm/v1/responses` etc. in newer docs) | n/a |
| Capability knowledge | Yes: discovery, offline embedded table, overrides, per-value provenance, fail-open ([capabilities.md](../capabilities.md)) | None found (unverified); no capability catalog or pruning in `kong/llm` | n/a |
| Thinking/request-form translation | Yes: `thinking_levels` nearest-level mapping, `thinking_form`, `sampling_params`, `output_limit_field`, recorded as `thinking_mapping` | None found (unverified) | n/a |
| Responses API | Yes: passthrough, translation to Chat/Messages, server-held state pinned to creating target and key ([responses-api.md](../responses-api.md)) | `llm/v1/responses` route type, incl. GET/DELETE on stored responses, per current docs; not in the OSS 3.9 schema; no state pinning found | Unverified, newer than OSS 3.9 (docs say 3.11) |
| `count_tokens` | Yes: upstream passthrough, local-estimate fallback | None found (unverified) | n/a |
| Routing ergonomics | Yes: `routing.catch_all` for unknown models only, `response_model_mode`, `X-Marv-Model`/`-Route`/`-Request-ID` ([routing.md](../routing.md)) | Route-based; `X-Kong-Request-Id` exists in core, no AI routing headers or unknown-model catch-all found (unverified) | n/a |
| Streaming resilience | Yes: client-disconnect cancels upstream, pre-first-byte fallback boundary, TTFT deadline | Timeouts and `failover_criteria` per target; TTFT recorded in AI logs; abort propagation and TTFT-based fallback not found (unverified) | Enterprise (AI Proxy Advanced) |
| Circuit breakers | Yes: `gpu_pool` shared scope, hysteresis, single canary, queue depth as preference, token-normalized TTFT ([resilience.md](../resilience.md)) | Yes: `max_fails`/`fail_timeout` breaker (docs: new in 3.13) | Enterprise (AI Proxy Advanced) |
| Health checks | Yes: zero-token probes (reachability, `/v1/models`, engine endpoints) plus passive signals ([local-providers.md](../local-providers.md)) | Passive failure counting; active LLM probes not found (unverified) | Enterprise |
| Token usage metrics | Yes: `marv_tokens_total` from upstream usage only, never estimated | Yes: `ai_llm_tokens_total`, token fields in AI logs; whether estimated when upstream omits usage is unverified | OSS (Prometheus plugin) |
| Multi-dialect upstreams / `dialect` in rules | Yes: `endpoint.dialects`, `dialect_base_urls`, `dialect_auth`, virtual-model dialect narrowing, CEL `dialect` variable ([dialects.md](../dialects.md)) | Provider-specific formats; `preserve` for native passthrough; no per-dialect routing variable found (unverified) | OSS |
| Session stickiness | Yes: `X-Marv-Session-ID`, `prompt_cache_key`, `metadata.session_id`, Claude Code `metadata.user_id`; `high_water_mark` or `reclassify_on_trigger` escalation | Consistent-hashing on a configured header (default `X-Kong-LLM-Request-ID`); no escalation policy found | Enterprise (AI Proxy Advanced) |

## Where marv differs

- **Privacy enforcement is the design center.** `:local-only` and `force_local_only` prune non-local targets, promote local fallbacks and add a transport guard that fails closed ([privacy.md](../privacy.md)). Kong can send traffic to Ollama or vLLM, but I found no equivalent per-request hard guard.
- **LLM-classifier routing with pre-classification pruning.** Virtual models ask a small classifier to choose a class after dropping classes lacking a needed capability ([virtual-models.md](../virtual-models.md)). Kong's semantic routing is embedding-based and needs a vector database.
- **Sticky sessions with escalation** and **local-server awareness** (llama.cpp slots, vLLM/Ollaya queue depth) in circuit breakers ([resilience.md](../resilience.md)).
- **Lossless same-dialect passthrough** when client and upstream share a dialect ([dialects.md](../dialects.md)).
- **Request and model awareness a plain proxy lacks.** marv knows per-model capabilities with provenance, maps thinking levels and request forms across dialects, serves a single `GET /v1/models` for all three SDKs and pins Responses API follow-ups to the target and key holding the state. I found none of these in the Kong sources I read (unverified for current docs); Kong's `llm/v1/responses` route type exists in newer docs, and OSS 3.9 predates it.
- **Failure behavior on streams.** marv cancels the upstream request on client disconnect, withholds headers until the first upstream event so a slow model can still fall back, and its health probes never spend tokens. Kong's equivalents are timeouts, `failover_criteria` and a breaker, all in AI Proxy Advanced *(Enterprise)*; I did not find abort propagation or token-free probes in them (unverified).
- **No license tiers.** One Go binary, Apache 2.0, nothing gated; the features above that need a paid Kong license are simply absent in marv, not paywalled.

## Licensing and limits

- **OSS edition: Apache 2.0.** `LICENSE` in `Kong/kong` is Apache 2.0. The README still advertises "AI Gateway", MCP and "60+ AI features", but the plugin directory in the OSS tree contains only `ai-proxy`, `ai-prompt-decorator`, `ai-prompt-guard`, `ai-prompt-template`, `ai-request-transformer` and `ai-response-transformer` among AI plugins. Everything else lives in Kong's proprietary Enterprise build.
- **OSS release cadence.** GitHub releases show 3.9.5 (19 Nov, 2026 per CVE entries in the changelog) as latest, with 3.9.4 in October and 3.9.3 in June. The docs repo lists Enterprise releases up to 3.16 (3.16.0.4, 2026-11-30) and records community-edition versions only up to 3.9.3. `master` is 3.10.0-alpha with no stable 3.10 release. My reading is that OSS gets security and fix releases on the 3.9 line while new features land in Enterprise; Kong has not stated this in anything I read, so treat it as inference.
- **Tier labels.** Kong's docs mark pages `tier: enterprise` (Enterprise license) or `tier: ai_gateway_enterprise` (tooltip: "Only available with an AI license"). AI Proxy, Prompt Decorator, Prompt Guard, Prompt Template and the AI Request/Response Transformers carry no tier flag. AI Proxy Advanced, AI Semantic Cache, AI Semantic Prompt Guard, AI Semantic Response Guard, AI Rate Limiting Advanced, AI Sanitizer, AI RAG Injector, AI Prompt Compressor, AI LLM as Judge, AI MCP Proxy, AI MCP OAuth2, AI A2A Proxy and the vendor guardrail plugins carry `ai_gateway_enterprise` (source: `app/_kong_plugins/*/index.md` in the docs repo, commit 3b10727, 2026-12-04). Whether "AI license" is a separate SKU from a general Enterprise license is not stated in what I read.
- **Konnect and AI Gateway 2.x.** Kong AI Gateway 2.x adds a dedicated Konnect AI control plane with Providers, Models, MCP Servers, Agents, Policies and Consumers, plus AI Cost Management; the docs show 2.3.3 as latest (2026-11-30) and describe an on-prem path via decK conversion and a Tech Preview Operator install. The Konnect SaaS needs an account; plan limits and pricing were not found in the repository content and are unverified.
- **Redis and vector DBs.** Semantic cache, semantic routing, semantic guards and Redis-based rate limits require Redis (with JSON/search modules for vector use) or another supported vector database, which you operate.
- **marv:** Apache 2.0, no tiers; no hosted offering that I know of.

## Operating footprint

| | marv | Kong |
|---|---|---|
| Runtime | Go, static binary, distroless image | Nginx/OpenResty with LuaJIT and Lua plugins; Wasm optional (`ngx_wasm_module`); packages and Docker images |
| Required services | None | DB-less (none), or Postgres; Redis/vector DB for semantic and shared-limit features |
| HA | None: `replicaCount: 1`, in-memory state | Hybrid mode (CP plus N DPs), DB-less replicas, Konnect-managed CP |
| Kubernetes | Optional stateless Helm chart | Kubernetes Ingress Controller and Operator; Gateway API |
| Config model | `version: 2` YAML validated at startup; restart to apply | Declarative config, Admin API, decK, Konnect; dynamic without restart |
| Admin surface | Loopback listener: metrics, control plane, read-only dashboard | Admin API (secure it), Kong Manager |
| Resource needs | Not documented | Docs include AI-specific sizing guidance (`resource-sizing-guidelines-ai.md`); figures not reviewed |

## Choose Kong if… / Choose marv if…

Choose Kong if:

- You already run Kong, or need a general API gateway with auth, TLS/mTLS, rate limiting and plugins in front of both APIs and LLMs.
- You need token or cost rate limits, load balancing across providers, semantic caching or PII sanitizing, and can pay for an AI/Enterprise license (or Konnect).
- You need multiple replicas, hybrid CP/DP, DB-less deployment or Kubernetes-native management.
- You want an MCP or A2A gateway, or vendor guardrail integrations.
- You need support and SLAs.
- The free OSS tier is enough for you: one model per route with AI Proxy, regex prompt guards, templates and Prometheus AI metrics, accepting that the OSS line is on 3.9.x.

Choose marv if:

- Keeping prompts on your own network is a hard requirement that must fail closed per request or per key.
- Your traffic is chat/agent calls across local llama.cpp/vLLM/Ollaya servers and a few cloud APIs, and you want an LLM classifier to pick model tiers with capability and health pruning.
- You want one small binary, one YAML file, no database, no license, and accept one replica, static keys and no spend accounting or caching.
- You will put TLS, auth and rate limiting in front (marv can sit behind Kong) or do without.

## Sources

Accessed 2026-12-05. `developer.konghq.com`, `docs.konghq.com` and `konghq.com` were unreachable (DNS blocked); all Kong claims come from GitHub content.

- https://github.com/Kong/kong (shallow clone at e329db8, 2026-11-23): `LICENSE`, `README.md`, `COMMUNITY_PLEDGE.md`, `CHANGELOG.md` (3.9.5), `kong/meta.lua` (3.10.0 alpha), `kong/plugins/` listing, `kong/llm/schemas/init.lua` (providers, route types), `kong/plugins/prometheus/exporter.lua` (AI metrics), `kong.conf.default` (`cluster_mtls`).
- Also read for the added rows: `Kong/kong` `kong/pdk/vault.lua`, `kong/vaults/`, `kong/cmd/` and `kong/llm` (searched for `count_tokens`, abort/disconnect handling; none found); `Kong/developer.konghq.com` `app/_kong_plugins/ai-proxy/index.md` and `examples/responses-route-type.yaml`, `app/_includes/plugins/ai-proxy/overview.md` (Responses route, "new in 3.11"), `app/_kong_plugins/ai-proxy-advanced/index.md` (circuit breaker, "new in 3.13", consistent-hashing), `app/ai-gateway/load-balancing.md`, `ai-audit-log-reference.md` (token usage, TTFT), `ai-gateway-v2-concepts.md` (AI Vault).
- https://github.com/Kong/kong/releases: 3.9.5 latest (day and month only; year inferred from CVE-2026 changelog entries).
- https://github.com/Kong/docs.konghq.com: README says repo is no longer maintained and docs moved to developer.konghq.com.
- https://github.com/Kong/developer.konghq.com (shallow clone at 3b10727, 2026-12-04): `app/_kong_plugins/ai-*/index.md` (tier flags, min versions), `app/_data/products/gateway.yml` (tier definitions, release and `ce-version` data), `app/_data/products/ai-gateway.yml` (AI Gateway 2.3.3), `app/ai-gateway/load-balancing.md`, `model-cost-management.md`, `ai-gateway-v2-concepts.md`, `architecture.md`, `app/_kong_plugins/ai-rate-limiting-advanced/index.md`, `app/ai-gateway/ai-providers/`.
- marv: `docs/*.md`, `internal/proxy/proxy.go`, sibling pages in this directory, at v0.3.1.

Unverified: whether newer providers and route types in current docs exist in OSS 3.9; the exact tier of RBAC, workspaces and SSO; any Konnect plan, pricing or limits; whether OSS is formally in maintenance-only mode; whether Kong has per-consumer spend budgets; whether "AI license" is a separate SKU; Kong Manager feature scope in OSS; the year of OSS 3.9.x release dates (inferred); whether Kong has model aliasing, capability catalogs, a models-list endpoint, `count_tokens`, a catch-all for unknown models, upstream cancellation on client disconnect, active health probes, routing-graph cycle checks or Responses state pinning (none found in the sources read, not searched exhaustively); whether Kong estimates tokens when the upstream omits usage.
