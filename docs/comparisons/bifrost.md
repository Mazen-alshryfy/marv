# marv vs Bifrost

Bifrost (Maxim AI) is a general-purpose, high-throughput AI gateway: 40-odd providers, a broad API surface, virtual keys with budgets and rate limits, semantic caching, an MCP gateway and a read-write web UI. The core is Apache-2.0; an Enterprise edition adds clustering, guardrails, RBAC/SSO, audit logs, vault integration and adaptive load balancing. For most general gateway needs Bifrost is the broader and more mature product; marv is a narrower, config-file-driven router whose differentiators are fail-closed local-only enforcement and capability-aware classifier routing.

> As of 2026-12-05; Bifrost gateway 2.8.0 (`transports/v2.8.0`, tagged 2026-12-02); marv v0.3.1.

Scope: gateway features only. Maxim's evals, prompt tooling and SDKs are out of scope. Bifrost's own docs describe an "Enterprise" product, so what Bifrost "has" depends on the tier; each item below is tagged.

## What Bifrost does that marv doesn't

- **Many more providers and endpoints.** About 40 provider adapters, and a unified surface covering embeddings, images (generate/edit/variation), video, TTS/STT, rerank, OCR, batches, files, containers, async jobs and realtime, plus legacy completions. *(OSS)* marv serves only `/v1/chat/completions`, `/v1/responses`, `/v1/messages`, the TypeSafe path, `/v1/messages/count_tokens` and `/v1/models`; there is no embeddings, image or audio handler in `internal/proxy/proxy.go`.
- **Budgets and spend tracking.** Hierarchical dollar budgets (virtual key, team, customer) with reset windows, plus per-model limits. *(OSS)* Business units, access profiles, projects and budget-increase requests are *(Enterprise)*. marv has no spend or budget tracking at all.
- **Per-key rate limits.** Token and request limits per virtual key. *(OSS)* marv has none; its only rate-limit handling is reacting to upstream `429`s.
- **Response caching.** Exact-match and embedding-based semantic caching, including streamed replay. *(OSS)*, but it needs a vector store (Redis/Valkey, Weaviate, Qdrant or Pinecone) and a request must carry a cache key (`x-bf-cache-key`) or a configured default. marv has no response cache.
- **Content guardrails and PII handling.** Secrets detection, custom regex, Presidio, Azure/AWS/Google guardrails and others, with redaction of logs and traces. *(Enterprise)* marv has none; its only redaction is stripping bodies from debug logs and telemetry on `:local-only` requests.
- **Organisation-grade identity.** RBAC, data-access control, OIDC login and directory sync (Okta, Entra, Keycloak, Zitadel, Google Workspace), IdP tokens accepted on inference calls. *(Enterprise)* marv's identity model is static virtual keys in YAML plus GitHub SSO for its read-only dashboard.
- **High availability.** Multi-node clustering with gossip/gRPC state sync, six discovery methods, rolling updates and cross-region topologies. *(Enterprise)* Bifrost's own budgeting docs say running several OSS nodes against Postgres is not supported. marv is also single-replica, so neither is HA in the free tier.
- **Durable state and request logs.** SQLite or PostgreSQL config store, a log store with search, optional object storage for payloads, log exports to S3/GCS/BigQuery. *(OSS for SQLite/Postgres logging; exports and audit logs are Enterprise)*. marv keeps everything in a bounded in-memory ring buffer and loses overrides, drains and sticky sessions on restart.
- **A read-write web UI and management API.** Providers, keys, virtual keys, routing rules, plugins, MCP servers and logs are editable at runtime, and it ships a built-in Warp assistant for asking questions about your usage. *(OSS)* marv's dashboard is read-only and config lives in YAML; its REST/MCP control plane can only adjust the in-memory routing table (drains, route overrides), never providers, URLs or keys.
- **MCP gateway.** MCP client and server, STDIO/HTTP/SSE connections, per-key tool filtering, agent mode, code mode, OAuth and per-user auth, virtual MCP bundles. *(Core is OSS; Virtual MCP access-profile scoping, per-user identity and some auth modes are Enterprise; the overview page is inconsistent on tiering)*. marv exposes an MCP server for its own control plane only; it is not a tool gateway.
- **Richer load balancing and key management.** Weighted key selection, per-key model filtering and per-request key rotation on `429`/`401` are *(OSS)*; measured, health-driven provider and key ranking (Adaptive Routing) and header-signal circuit breaking are *(Enterprise)*.
- **Retries with backoff.** Same-provider retries with exponential backoff, then a fallback chain with a retry budget per fallback. *(OSS)* marv falls back before first byte but does not retry the same target.
- **Richer response headers and session affinity.** `x-bifrost-routing-info-*` headers report the serving provider, model, key name, the requested provider/model, fallback index and summed upstream latency on every response. *(OSS)* Session affinity adopts `x-bf-session-id` or coding-harness headers and reorders any routing engine's chain by provider and key. *(OSS; session store required, tier unverified)* marv's headers are narrower (`X-Marv-Model/Route/Request-ID`).
- **Plugins.** Go and WASM plugin hooks for custom middleware. *(OSS)* marv has no extension API.
- **Deployment tooling.** Helm chart, Terraform, npx launcher, Docker, Kubernetes examples, and cloud-specific enterprise guides. *(OSS tooling; AWS/GCP/Azure/in-VPC guides are Enterprise)*.
- **Maturity and scale of project.** About 10k GitHub stars, patch releases every few days, a vendor performance benchmark programme, and a commercial company behind it. marv has no published benchmarks and no commercial vendor behind it (project governance beyond the repo is unverified).

## At a glance

| Feature | marv | Bifrost | Bifrost tier |
|---|---|---|---|
| Provider/model breadth | Partial: OpenAI-, Anthropic-compatible clouds and llama.cpp/vLLM/Ollaya, plus TypeSafe | Yes: ~40 providers | OSS |
| Endpoints beyond chat | No: chat, responses, messages, count_tokens, models | Yes: embeddings, images, audio, video, rerank, OCR, batches, files, realtime | OSS |
| Routing strategies | Yes: CEL rules, virtual models, weighted fallbacks, classifier, sticky sessions | Yes: virtual-key weights, CEL routing rules, complexity routers | OSS (user-scope routers and adaptive ranking Enterprise) |
| Fallbacks / retries | Partial: pre-first-byte fallbacks, key rotation, circuit breakers; no same-target retry | Yes: retries with backoff plus fallback chains | OSS (header-signal circuit breaker Enterprise) |
| Load balancing | Partial: weighted fallbacks, key rotation, queue/slot-aware spillover for local servers | Yes: weighted keys and providers; adaptive health-based balancing | Weighted OSS; adaptive Enterprise |
| Semantic / LLM-classifier routing | Yes: LLM classifier with named classes, nesting | Yes: Routers with decision-model, semantic-phrase or LLM classifier (Simple/Medium/Complex tiers); documented as Beta | OSS |
| Capability-aware pruning | Yes: prunes known-incompatible targets (vision, context window), fail-open | Partial: model catalog validates provider/model; no equivalent pre-route pruning verified | OSS (unverified depth) |
| Budgets / spend tracking | No | Yes: hierarchical, in USD | OSS (BU/profile/project Enterprise) |
| Rate limits | No | Yes: per virtual key, token and request | OSS |
| Virtual keys / teams / RBAC / SSO | Partial: static virtual keys with `allowed_models`, `force_local_only`; GitHub SSO for dashboard only | Yes: virtual keys, teams, customers OSS; RBAC, OIDC SSO Enterprise | Split |
| Caching (incl. semantic) | No | Yes: direct and semantic | OSS (needs vector store) |
| Guardrails / PII | No | Yes: many providers and native checks | Enterprise |
| MCP gateway | No (MCP only for admin control plane) | Yes | Core OSS; some parts Enterprise |
| Local-only / data-locality enforcement | Yes: `:local-only`, `force_local_only`, fail-closed pruning plus pre-egress guard | Partial: can route to local providers and run in-VPC; no per-request fail-closed locality modifier found | In-VPC is Enterprise |
| API translation (OpenAI/Anthropic/...) | Yes: OpenAI Chat, Responses, Anthropic Messages, TypeSafe, with streaming/tools/thinking | Yes: OpenAI, Anthropic, GenAI, Bedrock, LiteLLM, LangChain drop-in endpoints | OSS |
| Observability / metrics / tracing | Yes: Prometheus, JSON logs, optional OTLP, routing-decision logs | Yes: Prometheus, OTLP, built-in log store; Datadog, Kafka, Pub/Sub, BigQuery, Splunk connectors | Mostly OSS (Datadog/log exports Enterprise) |
| Admin UI | Read-only dashboard | Full read-write UI | OSS |
| Dynamic control plane / API | Partial: REST/MCP for drains and route overrides, CAS and rollback, audit stream | Yes: full management API, config in DB | OSS (audit logs Enterprise) |
| HA / clustering | No: single replica | Yes | Enterprise |
| State / storage | None; all in memory | SQLite or PostgreSQL (16+); optional vector store, object storage | OSS |
| Model aliasing / glob exposure | Yes: ordered first-match glob aliases per provider, glob passthrough, `model:free` tier variants | Yes: per-key static `aliases` map (exact names; glob matching not verified) plus CEL-rule dynamic aliases scoped to VK/team/customer/global | OSS (static aliases need v1.5.0+) |
| Capability knowledge | Yes: upstream discovery, embedded offline table, per-model/provider overrides, per-value provenance in errors, logs and dashboard; fail-open | Partial: model catalog from pricing data plus provider list-models; no per-capability provenance or overrides found | OSS (unverified depth) |
| Thinking/request-form translation | Yes: `thinking_levels` nearest-level mapping, `thinking_form`, `sampling_params`, `output_limit_field`, logged as `thinking_mapping` | Yes: normalizes to `reasoning` (effort/max_tokens) per provider matrix; nearest-level mapping and decision logging not found | OSS (unverified depth) |
| Responses API | Yes: passthrough, translation to Chat/Messages, and `previous_response_id`/`conversation` follow-ups pinned to the creating target and key | Yes: `/v1/responses` plus stored-response get/delete; follow-up pinning to the creating provider/key not found | OSS (unverified pinning) |
| `GET /v1/models` | Yes: one list for OpenAI, Anthropic and TypeSafe SDKs, health annotations, `marv_*` fields, `<id>:local-only` entries, key-filtered | Yes: lists models from all providers, limited to a virtual key's allowed providers; no health annotations found | OSS |
| Unknown-model catch-all / response headers | Yes: `routing.catch_all` (never hijacks known models), `response_model_mode`, `X-Marv-Model/Route/Request-ID` | Partial: no catch-all found; richer `x-bifrost-routing-info-*` headers (provider, model, key name, requested vs served, fallback index, upstream latency) | OSS (catch-all unverified) |
| Disconnect cancel / TTFT deadline | Yes: client disconnect cancels upstream; pre-first-byte fallback boundary; first-token deadline | Partial: per-rule `ttft_timeout_ms` cutoff then next fallback, nothing streamed until first token; disconnect propagation not verified | OSS (disconnect unverified) |
| Config validation / reload | Yes: `marv -validate`, cycle and weight checks, `${env.VAR}` fail-on-unset; no hot reload | Partial: `env.` refs; runtime edits via UI/API and DB; offline validator not found | OSS (unverified) |
| Health checks / token metrics | Yes: no synthetic completions, zero-cost native probes plus passive signals; upstream-reported `marv_tokens_total`, never estimated | Partial: Adaptive Routing sends no probes and learns from live traffic; Prometheus input/output token counters | Probing stance Enterprise; counters OSS |
| Circuit breaker detail | Yes: `gpu_pool` shared scope, hysteresis, single-canary half-open, queue depth as preference, token-normalized TTFT | Partial: header-signal breaker with cooldown, next request is the probe; no shared-GPU scope or hysteresis found | Enterprise |
| Native multi-dialect providers | Yes: `endpoint.dialects`, `dialect_base_urls`, `dialect_auth`, virtual-model dialect narrowing, CEL `dialect` variable | Partial: drop-in endpoints per provider format; per-provider multi-dialect upstream declaration and `dialect` routing variable not found | OSS (unverified) |
| Session identification / escalation | Yes: `X-Marv-Session-ID`, `prompt_cache_key`, `metadata.session_id`, Claude Code `metadata.user_id`; `high_water_mark` vs `reclassify_on_trigger` escalation | Yes: `x-bf-session-id` plus coding-harness headers, provider- and key-level affinity across all routing engines; no escalation policy found | OSS (session store required; tier unverified) |
| `count_tokens` | Yes: upstream passthrough with local-estimate fallback | Yes: count-tokens endpoint; local fallback not found | OSS |
| Performance claims | None published | Vendor claims: 11 µs overhead at 5k RPS (t3.xlarge); about 59 µs on t3.medium; single OSS node "3,000-5,000 RPS" | n/a |
| Config format | YAML with `${env.VAR}`, CEL, anchors | `config.json` and/or UI/API with DB; env, `vault.` refs | OSS (vault Enterprise) |

## Where marv differs

- **Locality is a per-request invariant.** Appending `:local-only` to a model name, or `force_local_only` on a key, prunes every non-local target (including nested virtual models and classifiers), promotes `local_fallback`, and fails with `403`/`503` if nothing local remains. A transport check right before dialing aborts any non-local egress. Redirects are disabled and remote `image_url`s are not fetched. See [privacy.md](../privacy.md). I did not find an equivalent in Bifrost's docs; that is absence of evidence, not proof.
- **Routing is the product.** Virtual models nest, carry weighted fallbacks, `local_fallback` and an LLM classifier with named classes, and classes are pruned by known capability and health before the classifier runs. See [virtual-models.md](../virtual-models.md), [routing.md](../routing.md), [capabilities.md](../capabilities.md). Bifrost's Routers are tier-based (Simple/Medium/Complex) and labeled Beta.
- **Local inference awareness.** Slot and queue depth from llama.cpp, vLLM and Ollaya feed spillover decisions, and sticky sessions preserve KV-cache locality. See [resilience.md](../resilience.md), [local-providers.md](../local-providers.md).
- **Session-aware escalation.** Sessions pin to a target and escalate on context overflow or new modality. Bifrost has session affinity docs; the escalation behaviour is marv's design.
- **Capability and dialect handling is explicit.** Capabilities carry provenance (embedded table, provider default, discovery, model config) and fail open; thinking levels, request form and sampling params are mapped per target and logged as `thinking_mapping`; providers can declare several native dialects. Bifrost normalizes reasoning to one shape but I found no equivalent provenance or mapping log. See [capabilities.md](../capabilities.md), [dialects.md](../dialects.md).
- **Local-server health without spending tokens.** Zero-cost native probes plus passive signals, a shared `gpu_pool` breaker scope with hysteresis and a single canary, and client-disconnect cancellation so GPU slots free at once. Bifrost's no-probe design is Enterprise adaptive routing only; its TTFT cutoff is a per-rule setting. See [resilience.md](../resilience.md).
- **Responses API state pinning and a models superset.** Follow-ups with `previous_response_id`/`conversation` go back to the target and key that created the state, and `/v1/models` serves OpenAI, Anthropic and TypeSafe clients with health annotations. See [responses-api.md](../responses-api.md), [model-list.md](../model-list.md). Bifrost's Responses and models support is broad but I did not find these specifics.
- **No database and no license tiers.** One static Go binary, pure in-memory, Apache-2.0 with no paid edition. The cost is everything in the first section.
- **Safer control plane by construction.** Provider URLs, upstream keys and `local` flags are immutable over the API. See [admin.md](../admin.md).

## Licensing and limits

- **License.** Bifrost's repository is Apache-2.0 (`LICENSE`). Enterprise code lives in a separate private module (`github.com/maximhq/bifrost-enterprise` is imported in the docs' examples) and is not in the public repo. Enterprise is described as a "strict superset" of OSS with the same `config.json` schema.
- **Enterprise-only (documented):** clustering/HA, Adaptive Routing, header-signal circuit breaker, guardrails (all providers), RBAC and data-access control, OIDC user provisioning and IdP-token auth, teams-to-business-unit/customer hierarchy extensions, access profiles, projects, audit logs, log exports, alerting, vault integration (AWS, GCP, HashiCorp, Azure), Datadog connector, in-VPC and cloud-specific deployment guides, and API-key auth for `/metrics`.
- **OSS (documented):** gateway and UI, all providers, virtual keys, teams/customers, budgets and rate limits, routing rules and routers, retries/fallbacks, semantic cache, Prometheus/OTLP, MCP gateway core, plugins.
- **Hard limit in OSS.** Bifrost states running multiple OSS nodes with Postgres is unsupported, and that this is deliberately where the Enterprise line is drawn.
- **Trial and price.** A 14-day free trial is advertised; pricing is not published in the sources I could reach and is **unverified**. Seat or usage limits are **unverified**. A hosted/managed offering is **unverified** (only Enterprise self-managed and in-VPC were documented).
- **Docs vs verified.** Everything above is "documented as available" from Bifrost's own docs in its repository. I did not run Bifrost, so none of it is verified behaviourally.
- marv has a single tier: Apache-2.0, no gated features.

## Operating footprint

- **Bifrost:** Go service (also a Go SDK, npx and Docker). Zero-config start creates SQLite files; production OSS can use PostgreSQL 16+ for config and logs, an optional vector store for caching, and object storage for large payloads. The web UI is a bundled app. Enterprise HA wants at least 3 pods (4 vCPU / 16 GB suggested) plus Postgres and a service-discovery layer. Config is `config.json` seeded into the database, or edited through the UI and API.
- **marv:** one static Go binary on a distroless image, stateless single-replica Helm `Deployment`, YAML config with `${env.VAR}` interpolation, and no database. State (overrides, drains, sticky sessions, Responses-API target memory) is lost on restart. The control plane can only adjust live routing, not providers or keys.

## Choose Bifrost if… / Choose marv if…

Choose Bifrost if:

- You need budgets, per-key rate limits, caching, guardrails, or an MCP gateway. marv has none of these.
- You need embeddings, image, audio, batch or realtime endpoints through the same gateway.
- Multiple teams need self-service key management and a read-write UI, or you need RBAC/SSO (Enterprise).
- You need HA or multi-region deployment and can buy Enterprise.
- You want a vendor-supported, widely used project with a large provider list.

Choose marv if:

- Data locality is a hard requirement and you want the gateway to fail closed per request, not rely on configuration discipline.
- Your traffic is mostly chat/responses/messages to a mix of local servers (llama.cpp, vLLM, Ollaya) and a few clouds, and you want classifier-based routing with capability pruning, sticky sessions and slot-aware spillover.
- You want a small stateless binary with a reviewable YAML config and no database, and can accept single-replica and restart-loss of runtime state.
- You do not need spend control or caching at the gateway. If you do, use Bifrost, or put marv behind something that provides them.

## Sources

All accessed 2026-12-05. Bifrost's hosted docs (`docs.getbifrost.ai`) and `getmaxim.ai` were not reachable from this environment, so claims come from the docs source in the public repository, shallow-cloned at commit `7cb678c` (2026-12-04), which is the same text that site is built from.

- https://github.com/maximhq/bifrost — repo page, Apache-2.0 license, 23+ provider claim, 10.2k stars, feature list, vendor performance claim.
- https://github.com/maximhq/bifrost/blob/main/LICENSE — Apache-2.0 text.
- https://github.com/maximhq/bifrost/blob/main/transports/version — gateway version 2.8.0; tag date from `git log` on `transports/v2.8.0`.
- https://github.com/maximhq/bifrost/blob/main/docs/enterprise/overview.mdx — Enterprise feature list, "strict superset", 14-day trial.
- https://github.com/maximhq/bifrost/blob/main/docs/features/governance/budget-and-limits.mdx — OSS multi-node Postgres unsupported; OSS/Enterprise line; 3,000-5,000 RPS statement.
- https://github.com/maximhq/bifrost/blob/main/docs/enterprise/clustering.mdx, https://github.com/maximhq/bifrost/blob/main/docs/enterprise/moving-from-oss/sizing.mdx, https://github.com/maximhq/bifrost/blob/main/docs/enterprise/moving-from-oss/cross-region.mdx — clustering, sizing, DB-off-hot-path.
- https://github.com/maximhq/bifrost/blob/main/docs/enterprise/guardrails.mdx — guardrail providers (Enterprise).
- https://github.com/maximhq/bifrost/blob/main/docs/enterprise/secret-management.mdx, rbac.mdx, adaptive-routing/overview.mdx, circuit-breaker.mdx — Enterprise vault, RBAC, adaptive routing, circuit breaker.
- https://github.com/maximhq/bifrost/blob/main/docs/features/semantic-caching.mdx — cache modes, cache-key requirement, vector stores.
- https://github.com/maximhq/bifrost/blob/main/docs/features/routers.mdx and complexity-router.mdx — Routers (Beta), classifiers, scopes, Enterprise user scope.
- https://github.com/maximhq/bifrost/blob/main/docs/features/retries-and-fallbacks.mdx, keys-management.mdx, governance/virtual-keys.mdx, governance/routing.mdx, providers/routing-rules.mdx — retries, key balancing, virtual keys, CEL rules.
- https://github.com/maximhq/bifrost/blob/main/docs/providers/supported-providers/overview.mdx and docs/openapi/openapi-oss.json — provider matrix and OSS endpoint list.
- https://github.com/maximhq/bifrost/blob/main/docs/mcp/overview.mdx and docs/enterprise/virtual-mcps.mdx — MCP gateway and its Enterprise scoping.
- https://github.com/maximhq/bifrost/blob/main/docs/features/observability/prometheus.mdx and docs/features/telemetry.mdx — metrics, Enterprise API-key scraping.
- https://github.com/maximhq/bifrost/blob/main/docs/quickstart/gateway/setting-up.mdx — SQLite/PostgreSQL 16 config store, vector store optional.
- https://github.com/maximhq/bifrost/blob/main/docs/providers/aliasing-models.mdx, reasoning.mdx, response-headers.mdx, session-affinity.mdx, request-options.mdx, provider-routing.mdx — aliases, reasoning normalization, `x-bifrost-*` headers, session affinity and harness headers, model catalog and list-models.
- https://github.com/maximhq/bifrost/blob/main/docs/providers/routing-rules.mdx (`ttft_timeout_ms`), docs/providers/supported-providers/openai.mdx (Responses API lifecycle), docs/openapi/paths/inference/count-tokens.yaml, docs/openapi/openapi-oss.json (`listModels`), docs/features/observability/prometheus.mdx (token counters), docs/enterprise/adaptive-routing/overview.mdx (no probes), docs/enterprise/circuit-breaker.mdx.
- https://github.com/maximhq/bifrost/blob/main/docs/benchmarking/ — not read in full; the 11 µs / 59 µs figures come from the repo page above and are vendor claims.

Unverified (searched docs, nothing found, or not read in depth): glob matching in aliases; per-capability provenance and overrides; nearest-level thinking mapping; Responses follow-up pinning; health annotations on `/v1/models`; unknown-model catch-all; client-disconnect propagation upstream; offline config validation and cycle checks; shared-GPU breaker scope and hysteresis; multi-dialect provider declaration; escalation policies; count_tokens local fallback; tier of session affinity.

marv claims were checked against `/home/user/marv` (README, `docs/*.md`, `internal/proxy/proxy.go`, `internal/control/http.go`).
