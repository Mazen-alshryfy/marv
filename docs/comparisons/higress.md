# marv vs Higress

Higress is an Apache-2.0, CNCF-sandbox cloud-native API gateway built on Envoy and Istio, extended with Wasm plugins; its AI gateway features (`ai-proxy`, token rate limiting, semantic cache, content-security, MCP server hosting, a web console) are those plugins plus the gateway's general auth, TLS and traffic management. The code, the plugins and the console I checked are all open source with no tier split in the repository, but Alibaba Cloud sells a managed commercial gateway built on the same project, and I could not confirm what differs there. Honest verdict: for a shared, multi-tenant, multi-replica LLM gateway with token limits, caching, guardrails and MCP, Higress is far broader and more mature; marv is a small single-replica router whose only real edge is LLM-classifier routing and fail-closed local-only handling.

> As of 2026-12-05; Higress v2.2.8 (tag commit 93d8919, 2026-11-30; repo HEAD fb29bf5, 2026-12-03); marv v0.3.1.

Scope: gateway features only. Higress's ingress controller, microservice gateway (Nacos, Dubbo, Sentinel, ZooKeeper, Consul, Eureka), WAF and general Wasm plugin library get this one line and nothing more. The docs sites (`higress.cn`, `higress.ai`) were not fetched; claims come from the Higress source repo (shallow clone) and the plugin READMEs in it, so they are "documented as available", not hands-on verified. Plugin docs ship in English (`README_EN.md`) for the plugins I read, but source comments and much of the architecture doc (`docs/architecture.md`) are Chinese; I read Chinese only where needed and relied on the English READMEs and code.

## What Higress does that marv doesn't

- **Token rate limits and per-consumer quotas** *(OSS)*. `ai-token-ratelimit` limits tokens by rule, header, URL parameter, client IP, cookie or consumer name, with Redis-backed counters. `ai-quota` gives fixed per-consumer quotas with admin endpoints to query, refresh, add and subtract quota, also on Redis. Both need Redis (`plugins/wasm-go/extensions/ai-token-ratelimit`, `ai-quota`). marv has no rate limits, spend or budget tracking (no limiter code in `internal/`).
- **Semantic and exact response caching** *(OSS)*. `ai-cache` caches streaming and non-streaming responses in Redis, with optional semantic matching through an embedding service and a vector store (the `vector/` directory has Chroma, DashVector, Elasticsearch, Milvus, Pinecone, Qdrant, Weaviate). Cache keys are scoped by authenticated consumer. marv has no response cache.
- **Guardrails and PII handling** *(OSS plugin, external paid service)*. `ai-security-guard` and `qwen3guard` check prompts and responses. The `ai-security-guard` README documents integration with Alibaba Cloud's content-security service, with thresholds for content moderation, prompt attack and sensitive data, `block` or `mask` actions, and per-consumer rules. That service needs an Alibaba Cloud account and credentials (the README names `accessKey`/`secretKey`). Whether it works with other guard vendors is unverified; I did not read `qwen3guard` in depth. marv does no content filtering or redaction.
- **Far wider provider and endpoint coverage** *(OSS)*. `ai-proxy` has about 40 provider files (OpenAI, Azure, Anthropic, Gemini, Vertex, Bedrock, Mistral, Groq, Ollama, vLLM, OpenRouter, Together, Triton, and many Chinese providers such as Qwen, Moonshot, Zhipu, Baichuan, DeepSeek, Doubao, Hunyuan, ERNIE, MiniMax, Spark). It translates OpenAI-style requests, including embeddings and image generation, and auto-detects OpenAI and Claude protocols. A `generic` provider covers other OpenAI-compatible backends. marv serves only chat completions, responses, messages, count_tokens, models and systemone (`internal/proxy/proxy.go`).
- **Real auth stack and TLS** *(OSS)*. key-auth, JWT, basic-auth, HMAC, OAuth and oidc plugins, `ext-auth`, `ip-restriction`, WAF, bot detection, and consumer identity that other AI plugins (rate limit, quota, cache, guard) key on. TLS and HTTPS on the gateway (port 8443) with Let's Encrypt integration per the README. marv terminates no TLS and has static `virtual_keys` with `allowed_models`.
- **MCP server hosting** *(OSS)*. `mcp-server` (and a Go filter) turns REST APIs into MCP tools, with the gateway's auth, rate limiting and audit around them; `mcp-router` exists too (README only in Chinese, unverified). marv's MCP surface is its own admin control plane, not a host for third-party tools.
- **Dynamic, no-restart config and a control plane** *(OSS)*. The Istio-derived controller pushes config to Envoy over xDS; the README claims millisecond effect with no reload jitter. Higress Console (separate repo, `higress-group/higress-console`) edits routes, providers and plugins. marv loads one YAML at startup; its control plane is opt-in, in-memory REST/MCP overrides and its dashboard is read-only ([admin.md](../admin.md)).
- **HA and horizontal scale** *(OSS)*. The Helm chart exposes HPA settings for gateway and controller. marv is single-replica with in-memory state ([spec.md](../spec.md); `charts/marv/values.yaml` has `replicaCount: 1`).
- **LLM-aware load balancing across replicas** *(OSS)*. `ai-load-balancer` offers global least-request (Redis), prefix-cache, endpoint-metrics and consistent-hash cluster policies (needs Higress >= 2.1.5 per its README). `ai-endpoint-picker` scores self-hosted endpoints on queue depth, KV-cache use and prefix locality. The README also lists Higress as a Gateway API Inference Extension implementation. marv's local awareness (llama.cpp slots, queue depth) is per configured provider, not a replica pool.
- **Other AI plugins** *(OSS)*. `ai-statistics` (token, first-token latency and cost-style metrics, logs, traces, session-ID logging), `model-router` and `model-mapper` (route or rewrite by `model` field; `model-router` can emit model and provider headers for route matching), `ai-prompt-decorator`/`ai-prompt-template`, `ai-intent`, `ai-rag`, `ai-history`, `ai-json-resp`, `ai-context-limit`.
- **Extensibility** *(OSS)*. Wasm plugins in Go, Rust, C++, AssemblyScript and JS with independent hot-upgrade. marv has none; you fork it.

Retries and failover in `ai-proxy`: per-request retry on configurable status codes and an API-token failover with health checks and cooldown (`provider/retry.go`, `failover` fields in the README). I did not find, in the plugin README, cross-provider fallback inside one plugin config; weighted routing across providers would be done at route level. Treat that as unverified.

## At a glance

| Feature | marv | Higress | Higress tier |
|---|---|---|---|
| Provider breadth | Partial: Anthropic, OpenAI-compatible clouds, OpenRouter, llama.cpp, vLLM, Ollaya, TypeSafe | Yes: about 40 provider implementations incl. Bedrock, Vertex, Azure, many Chinese vendors | OSS |
| Endpoints beyond chat | No: responses, messages, count_tokens, systemone, models | Yes: embeddings, images, plus others per provider; responses path present in code | OSS |
| Routing / load balancing | Yes: CEL rules, virtual models, weighted fallbacks | Yes: model-router, weighted routes, `ai-load-balancer` policies | OSS |
| Fallbacks/retries | Yes: pre-first-byte fallback on 429/5xx/timeouts | Partial: retry on status, API-token failover; cross-provider fallback unverified | OSS |
| LLM-classifier routing | Yes: small model picks a class | Partial: `ai-intent` classifies intent with an LLM; routing from it is user-built (unverified end to end) | OSS |
| Capability-aware pruning | Yes: vision, context window, structured output | No (documented) | n/a |
| Token/cost budgets | No | Yes: `ai-quota` per-consumer quotas; Redis | OSS |
| Rate limits (request/token) | No | Yes: request limits and `ai-token-ratelimit`; Redis | OSS |
| Keys/consumers/RBAC/SSO/mTLS | Partial: static keys, GitHub SSO for dashboard, no TLS | Yes: key/JWT/basic/HMAC/oidc consumers, TLS; console RBAC/SSO unverified | OSS |
| Caching | No | Yes: `ai-cache` exact and semantic | OSS (needs Redis, vector DB) |
| Guardrails/PII | No | Yes: `ai-security-guard`, `qwen3guard` | OSS plugin; Alibaba Cloud service for the former |
| Local-only enforcement | Yes: fail-closed `:local-only`, `force_local_only` ([privacy.md](../privacy.md)) | No built-in notion; approximate with routes | n/a |
| API translation | Yes: OpenAI, Anthropic, TypeSafe incl. streaming | Yes: OpenAI to many providers; Claude protocol conversion | OSS |
| Observability | Partial: Prometheus, decision logs, OTLP | Yes: `ai-statistics` metrics, logs, traces; Envoy stats | OSS |
| Admin UI | Partial: read-only | Yes: Higress Console (read/write) | OSS (Apache-2.0) |
| Control plane/API | Partial: in-memory REST/MCP overrides | Yes: Kubernetes CRDs, Ingress/Gateway API, console, Admin SDK (Java) | OSS |
| HA/clustering | No: single replica | Yes: HPA, multiple gateway and controller replicas | OSS |
| State/storage | None, lost on restart | Kubernetes or files; Redis for limits, quota, cache | OSS |
| MCP | Control plane only | Yes: MCP server hosting, REST-to-MCP | OSS |
| Extensibility | None (fork) | Yes: Wasm plugins in several languages | OSS |
| Config format | One YAML, restart to apply | Kubernetes resources, console, plugin YAML; live reload | OSS |
| Model aliasing / passthrough | Yes: ordered first-match glob aliases per provider, glob passthrough, `model:free`-style tier variants listed separately ([cloud-providers.md](../cloud-providers.md)) | Partial: `ai-proxy` `modelMapping` with prefix match and `*` fallback; `model-router` copies the model or provider part into a header for route matching. Tier variants: none found (unverified) | OSS |
| Capability knowledge | Yes: discovery, embedded offline table, per-model overrides, per-value provenance in errors, logs and dashboard; fail-open ([capabilities.md](../capabilities.md)) | None found (unverified) | n/a |
| Thinking/request-form translation | Yes: nearest-level `thinking_levels` mapping, `thinking_form`, `sampling_params`, `output_limit_field`, logged as `thinking_mapping` | Partial: provider-specific knobs such as `geminiThinkingBudget`; no level mapping found (unverified) | OSS |
| OpenAI Responses API | Yes: passthrough, translation to Chat Completions/Messages, follow-ups pinned to the target and key that created the state ([responses-api.md](../responses-api.md)) | Partial: `/v1/responses` is a known API for the OpenAI provider; stateful APIs (Responses, Files, Batches) get consumer-affine token choice (`provider.go` `isStatefulAPI`). Responses-to-Chat translation: none found (unverified) | OSS |
| `GET /v1/models` | Yes: one superset list for OpenAI, Anthropic and TypeSafe SDKs, health annotations, `marv_*` fields, `:local-only` entries, key-filtered ([model-list.md](../model-list.md)) | Partial: models path is mapped through to some providers (Claude, Ollama, DeepSeek, Moonshot); no merged gateway-wide list found (unverified) | OSS |
| Unknown-model catch-all, response headers | Yes: `routing.catch_all` never hijacks known models; `response_model_mode`; `X-Marv-Model`/`-Route`/`-Request-ID` | Partial: route-level matching on a model header from `model-router`; Envoy/route-level default. Equivalent response headers: none found (unverified) | OSS |
| Disconnect cancel, TTFT deadline | Yes: client disconnect cancels upstream so GPU slots free; `server.timeouts.ttft` bounds first token and marks the fallback boundary ([resilience.md](../resilience.md)) | Partial: Envoy stream and timeout handling; first-token latency is measured (`ai-statistics`) and scored (`ai-load-balancer` `AdaptiveScore`, `LeastFirstTokenLatency`), not a documented fallback deadline (unverified) | OSS |
| Config safety | Partial: `${env.VAR}` fail-on-unset, YAML anchors, cycle and weight validation, `marv -validate`; no hot reload | Different model: Kubernetes Secrets/CRDs and plugin config validated by Wasm plugin parse code (e.g. `failover.go` rejects missing health or cooldown settings); env interpolation and anchors not applicable or unverified | OSS |
| Health checks and token accounting | Yes: probes never spend tokens (reachability, `/v1/models`, engine endpoints) plus passive signals; `marv_tokens_total` is upstream-reported, never estimated | Partial: API-token failover health check calls a configured `healthCheckModel` (`failover.go`), i.e. a real request; `ai-statistics` reports input/output tokens. Whether it estimates when usage is absent: unverified | OSS |
| Circuit-breaker detail | Yes: shared `gpu_pool` scope, hysteresis, single-canary half-open, queue depth as preference, token-normalized TTFT | Partial: `ai-load-balancer` scores by EWMA first-token latency, in-flight count and error rate (Redis for global modes); Envoy outlier detection not checked (unverified) | OSS |
| Multi-dialect providers | Yes: `endpoint.dialects`, `dialect_base_urls`, `dialect_auth`, `declared_dialect_unsupported` warning, virtual-model dialect narrowing, `dialect` variable in CEL rules | Partial: auto-detects OpenAI vs Claude client protocol and forwards natively when the provider supports it (`ai-proxy` README_EN); per-endpoint dialect declarations not found (unverified) | OSS |
| Sticky sessions and escalation | Yes: session ID hierarchy (`X-Marv-Session-ID`, `prompt_cache_key`, `metadata.session_id`, Claude Code `metadata.user_id`), `high_water_mark` vs `reclassify_on_trigger` | Partial: `ai-load-balancer` `cluster_hash` and `prefix_cache` give affinity by header or prompt prefix; `ai-statistics` reads a session header for tracing only. Escalation: none found (unverified) | OSS |
| `count_tokens` | Yes: upstream passthrough, local estimate fallback (`X-Marv-Token-Count` says which) | Partial: Anthropic `count_tokens` path recognised and mapped for vLLM in `ai-proxy` (`vllm_test.go`); local-estimate fallback none found (unverified) | OSS |

## Where marv differs

- **Privacy enforcement is the design center.** `:local-only` and `force_local_only` prune non-local targets, promote local fallbacks and add a transport guard that fails closed ([privacy.md](../privacy.md)). I found nothing like it in Higress; its guard plugin sends content to a cloud moderation service, which is the opposite trade.
- **LLM-classifier routing with pre-classification pruning.** Virtual models ask a small classifier to choose a class after dropping classes lacking a needed capability ([virtual-models.md](../virtual-models.md), [capabilities.md](../capabilities.md)). Higress's `ai-intent` only publishes a category for later plugins to use.
- **Sticky sessions with escalation** and **local-server awareness** in circuit breakers ([resilience.md](../resilience.md)).
- **Lossless same-dialect passthrough** when client and upstream share a dialect ([dialects.md](../dialects.md)).
- **Capability and request-form knowledge in the router.** marv keeps per-model capabilities with provenance (discovery, embedded table, overrides), maps thinking levels and sampling or output-limit fields across dialects, and exposes a merged `/v1/models`. I found no counterpart in Higress's plugins, which lean on per-provider settings (unverified for anything outside the plugins I read).
- **Hands-off health and usage accounting.** marv's health probes never spend tokens and `marv_tokens_total` is upstream-reported only. Higress's token failover check calls a configured model, though its token and latency metrics are broader than marv's.
- **Operations are small.** One Go binary, one YAML file, no Redis, no controller.

## Licensing and limits

- **License.** The `alibaba/higress` repo `LICENSE` is Apache-2.0, and the Helm chart `LICENSE` files are in the tree. The console repo `higress-group/higress-console` carries an Apache-2.0 header in its `LICENSE` (raw file read, "Copyright (c) 2022-2023 Alibaba Group Holding Ltd."). The README badge points at `higress-group/higress`, and the repo is `alibaba/higress` in this clone; I did not confirm which is canonical. Per README, the project is a CNCF Sandbox project.
- **Commercial counterpart (not Higress OSS).** Alibaba Cloud sells managed gateway and AI gateway products (marketed as MSE / API Gateway / AI Gateway offerings). The README does not describe them and the cloud product sites were not fetched, so I cannot say which features exist only there. Do not assume a commercial feature list from this page.
- **Hosted dependencies.** Default images come from `higress-registry.cn-hangzhou.cr.aliyuncs.com` with documented US and Southeast-Asia mirrors; `global.hub` can point at your own registry. The built-in Wasm plugin images are pulled from the same hub. `ai-security-guard` requires Alibaba Cloud credentials; `ai-rag` is written around DashScope and DashVector.
- **Maturity and cadence.** Version v2.2.8 on 2026-11-30 (tag commit date); v2.2.0 was 2026-02-11 and v2.1.9 was 2025-11-13 (commit dates from tags; GitHub releases page not reachable). 57 `vX.Y.Z` tags exist. Plugins carry their own `VERSION` files and tags. READMEs include in-place breaking-change notices (for example `ai-token-ratelimit` changed rule-matching semantics "with no version bump" and invalidated old Redis keys; `mcp-server` is removing header-based config), so read plugin READMEs before upgrading.
- **Docs language.** Chinese-first: the `docs/architecture.md` and many source comments are Chinese. English READMEs exist for the plugins I read; some (for example `mcp-router`) are Chinese only.
- **marv:** Apache 2.0, no tiers, no hosted offering.

## Operating footprint

| | marv | Higress |
|---|---|---|
| Runtime | Go static binary, distroless image | Envoy (C++) data plane, Istio-derived Go controller, Wasm plugins, console (Java), optional plugin server |
| Required services | None | Kubernetes for the full setup; Redis for token limits, quota, cache, global LB; vector DB for semantic cache |
| Standalone | Yes | `all-in-one` Docker image with console on 8001, HTTP 8080, HTTPS 8443; limits not evaluated |
| HA | None: `replicaCount: 1`, in-memory state | Multiple replicas, HPA values in chart |
| Config model | `version: 2` YAML validated at startup | CRDs, Ingress and Gateway API, console, file-backed standalone; live push |
| Admin surface | Loopback listener with read-only dashboard | Higress Console (a separate chart dependency) |
| Optional registries | None | Nacos, ZooKeeper, Consul, Eureka for service discovery; not needed for LLM routing |

The Helm chart ships an optional `redis-stack-server` (`enableRedis: false` by default, with persistence settings). Whether the all-in-one image bundles one was not checked.

## Choose Higress if… / Choose marv if…

Choose Higress if:

- You need a shared gateway with per-consumer token limits, quotas, caching, and content-security checks in front of many applications.
- You run Kubernetes and want multiple replicas, live config, TLS, auth plugins and a console.
- You need a wide provider list (especially Chinese providers), embeddings or image generation, or Bedrock and Vertex.
- You want to host MCP servers or write Wasm plugins.
- You already run Envoy, Istio or Nacos/Dubbo and want one gateway for services and LLMs.
- You can accept Alibaba Cloud services for guardrails or Chinese-first documentation.

Choose marv if:

- Keeping prompts on your own network is a hard requirement that must fail closed per request or key.
- Your traffic is chat/agent calls across local llama.cpp/vLLM/Ollaya servers and a few cloud APIs, and you want an LLM classifier to pick model tiers with capability and health pruning.
- You want one binary and one file, no Redis or cluster, and accept one replica, static keys and no spend accounting or caching.
- You will put TLS, auth and rate limiting in front, possibly Higress itself (marv can sit behind Higress).

## Sources

Accessed 2026-12-05. `higress.cn`, `higress.ai` and GitHub's API and releases pages were unreachable (proxy or "access not enabled"); all Higress claims come from the Git repository and a raw LICENSE fetch.

- https://github.com/alibaba/higress (shallow clone at fb29bf5, 2026-12-03; tags v2.1.0, v2.1.9, v2.2.0, v2.2.8 fetched for dates): `README.md`, `LICENSE`, `VERSION`, `release-notes/`, `ROADMAP.md`, `docs/architecture.md`, `helm/higress/Chart.yaml`, `helm/core/values.yaml`.
- `plugins/wasm-go/extensions/ai-proxy` (`README_EN.md`, `provider/`), `ai-token-ratelimit`, `ai-quota`, `ai-cache`, `ai-security-guard`, `ai-load-balancer`, `ai-endpoint-picker`, `ai-statistics`, `ai-intent`, `ai-rag`, `model-router`, `model-mapper`, `mcp-server`: README_EN.md and source; `plugins/wasm-cpp/extensions/` listing for auth plugins.
- https://raw.githubusercontent.com/higress-group/higress-console/main/LICENSE: console license text.
- Added in this pass (same clone): `ai-proxy/README_EN.md` (`modelMapping`, `failover`), `ai-proxy/provider/provider.go` (`ApiName*`, `isStatefulAPI`), `provider/failover.go`, `provider/vllm_test.go` (count_tokens), `ai-statistics/README_EN.md` (first-token duration, session ID), `ai-load-balancer/README_EN.md` (`prefix_cache`, `cluster_hash`, `AdaptiveScore`), `model-router/README_EN.md`.
- marv: `docs/*.md`, `internal/proxy/proxy.go`, `charts/marv/values.yaml`, sibling pages `envoy.md` and `kong.md`, at v0.3.1.

Unverified: contents of the commercial Alibaba Cloud products and which Higress features differ there; hands-on behavior of any plugin; whether cross-provider fallback exists outside route-level weights; whether `ai-intent` supports routing without custom code; `qwen3guard` and `mcp-router` details; console RBAC, SSO and feature scope; whether the all-in-one image includes Redis; canonical GitHub org (`alibaba` vs `higress-group`); exact release cadence between tags; GenAI-convention compliance of metrics and traces; marv's GenAI-convention compliance; for the new At-a-glance rows, only the plugins named in Sources were searched, so "none found" means not seen in those plugins (tier variants, capability tables, request-form mapping, Responses-to-Chat translation, merged model list, response headers, escalation, count_tokens fallback), and Envoy outlier detection, disconnect-cancel behavior, what `failover.go`'s health-check request body costs, and whether `ai-statistics` ever estimates tokens were not verified.
