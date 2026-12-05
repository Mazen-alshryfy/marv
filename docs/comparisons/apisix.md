# marv vs Apache APISIX

Apache APISIX is an Apache Software Foundation top-level API gateway built on OpenResty/Nginx and Lua, with etcd-backed dynamic configuration, a large plugin catalog, and, since the 3.12 line, a family of `ai-*` plugins that make it usable as an LLM gateway. Licensing is simple: the whole repository is Apache 2.0, and every AI plugin I checked ships in the main tree with no tier flag. The commercial relatives (API7 Enterprise and similar) are separate products. Honest verdict: APISIX is a far broader and more mature gateway than marv, and for shared, multi-tenant or multi-replica LLM traffic it is the stronger choice, free; marv is a narrow, single-replica router whose edge is LLM-classifier routing and fail-closed local-only handling.

> As of 2026-12-05; Apache APISIX 3.21.0 (`apisix/core/version.lua`, tag `3.21.0`; `master` at commit 47d8a6c, 2026-12-05); marv v0.3.1.

Scope: gateway features only. APISIX's non-AI API management (service discovery, gRPC and Dubbo proxying, stream/TCP/UDP proxy, serverless functions, 100+ plugins in all) gets this one line and nothing more. Everything below comes from a shallow clone of `apache/apisix` (docs under `docs/en/latest/`, plugin sources under `apisix/plugins/`) read, not run. The project website and docs hosts were not used, so claims are "documented as available", not hands-on verified.

## What APISIX does that marv doesn't

- **Real HA, horizontal scale and dynamic config.** Three deployment modes: traditional (data and control plane together, etcd), decoupled (separate data and control planes) and standalone (data plane reads a local YAML/JSON file) (`docs/en/latest/deployment-modes.md`). Route and plugin changes through the Admin API take effect without restart, via etcd watch (`docs/en/latest/FAQ.md`). marv is single-replica, all state in memory, and its YAML is read at startup ([spec.md](../spec.md)). *(OSS; etcd for traditional and decoupled modes)*
- **Load balancing across LLMs.** `ai-proxy-multi` offers weighted round-robin, consistent hashing (on vars, headers, cookie or consumer) and a `semantic` algorithm that picks an instance by embedding similarity between the prompt and per-instance `examples`; instances have `priority` and `weight` (`docs/en/latest/plugins/ai-proxy-multi.md`). marv has weighted fallbacks and local-server-aware spillover but no hash or latency-based balancing. *(OSS; `semantic` needs an OpenAI or Azure OpenAI embeddings endpoint)*
- **Fallbacks, retries and health checks.** `fallback_strategy` (`http_429`, `http_5xx`, rate-limit exhaustion), `fallback_http_statuses`, `max_retries` and `retry_on_failure_within_ms`, plus per-instance active HTTP/TCP health checks. The docs state that `semantic` does not take part in health checks or retries, and that OpenAI, DeepSeek and AIMLAPI expose no official health endpoint. marv has pre-first-byte fallbacks, circuit breakers and key rotation ([resilience.md](../resilience.md)) but no active probes against hosted APIs. *(OSS)*
- **Token rate limiting with shared counters.** `ai-rate-limiting` limits total, prompt or completion tokens, or a `cost_expr` arithmetic expression over usage fields, per route, per instance or via `rules` with variable limits; counters can be `local`, `redis`, `redis-cluster` or `redis-sentinel`. Quota is checked before the request and charged after, so a request can overshoot (docs say so). Generic `limit-count`, `limit-req` and `limit-conn` cover requests and concurrency. marv has no limiter code in `internal/`. *(OSS; Redis for shared counters)*
- **Response caching, exact and semantic.** `ai-cache` has an exact L1 layer (SHA-256 of the prompt) and an optional semantic L2 layer (vector search, default 0.95 cosine threshold), streaming-aware, with `X-AI-Cache-Status` headers; storage is single-node Redis only, and L2 needs Redis Stack with RediSearch plus an embeddings provider (`docs/en/latest/plugins/ai-cache.md`). Generic `proxy-cache` also exists. marv has no response cache. *(OSS; Redis, Redis Stack for semantic)*
- **Guardrails and moderation.** `ai-prompt-guard` (allow/deny regex on prompts, including embeddings input), `ai-aws-content-moderation` (AWS Comprehend, requests and responses including streams), `ai-aliyun-content-moderation`, `ai-lakera-guard` (scans prompts and responses), and a generic `data-mask`. The moderation plugins call external services. marv does no content filtering, PII redaction or moderation. *(OSS; external vendor accounts for the moderation plugins)*
- **Prompt shaping.** `ai-prompt-template`, `ai-prompt-decorator`, `ai-request-rewrite` (a second LLM rewrites the request) and `ai-rag` (retrieval via Azure OpenAI embeddings and Azure AI Search). marv does not rewrite prompts. *(OSS)*
- **Auth, consumers and mTLS.** `key-auth`, `jwt-auth`, `basic-auth`, `hmac-auth`, `ldap-auth`, `openid-connect`, `saml-auth`, `authz-keycloak`, `authz-casbin`, `opa`, `forward-auth`, `multi-auth`, consumer restriction and IP restriction plugins; client and upstream mTLS (`docs/en/latest/mtls.md`); Admin API keys with `admin` and `viewer` roles (3.21 changelog). Consumers can carry per-consumer plugin config, and `ai-proxy-multi` can hash on consumer. marv has static `virtual_keys` with `allowed_models`, GitHub SSO for its dashboard only, and no TLS termination (no `tls.Config` or `ListenAndServeTLS` in `internal/` or `cmd/`). *(OSS)*
- **Provider and protocol breadth.** `ai-proxy` provider files: OpenAI, Azure OpenAI, Anthropic, DeepSeek, Gemini, Vertex AI, Bedrock, OpenRouter, AIMLAPI and a generic `openai-compatible` (`apisix/plugins/ai-providers/`). Protocols: Chat Completions, Responses, Embeddings, Anthropic Messages, Bedrock Converse and unrecognized-passthrough (`apisix/plugins/ai-protocols/`), with Bedrock SigV4 and GCP service-account auth. marv's endpoint set is narrower on embeddings and Bedrock; it has its own dialect translation ([dialects.md](../dialects.md)). *(OSS)*
- **Observability breadth.** Prometheus, OpenTelemetry, Zipkin, SkyWalking, Datadog and many log shippers (Kafka, Loki, Elasticsearch, Splunk HEC, ClickHouse and others), plus LLM nginx variables (model, tokens, time to first response) and optional payload logging. marv offers Prometheus, structured decision logs and OTLP traces ([observability.md](../observability.md)). *(OSS)*
- **MCP.** `openapi-to-mcp` serves an HTTP API to MCP clients from its OpenAPI document (Streamable HTTP and SSE), added in 3.20 after `mcp-bridge` was deprecated in 3.18 and removed in 3.20. marv's MCP surface is only its own admin control plane. *(OSS)*
- **Extensibility.** Lua plugins in-process; external plugins through plugin runners (the docs name Go, Java, Python and others) and Wasm (`docs/en/latest/external-plugin.md`, `wasm.md`; Wasm API coverage is documented as partial). marv has no plugin mechanism. *(OSS)*
- **UI and control plane.** Admin API plus an embedded dashboard that is enabled by default (`enable_admin_ui`, `docs/en/latest/dashboard.md`), and a Kubernetes ingress controller (`apache/apisix-ingress-controller`, README link). marv's dashboard is read-only ([admin.md](../admin.md)). *(OSS; etcd for dynamic config)*
- **Ecosystem and governance.** ASF top-level project, many contributors, regular releases (3.18 to 3.21 are tagged), community plus commercial support options.

## At a glance

| Feature | marv | APISIX | APISIX tier |
|---|---|---|---|
| Provider breadth | Partial: OpenAI/Anthropic/TypeSafe-dialect upstreams, local llama.cpp/vLLM/Ollaya | Yes: 10 provider files incl. Bedrock, Vertex, Gemini, `openai-compatible` | OSS |
| Endpoints beyond chat | No: responses, messages, count_tokens, systemone, models only | Yes: embeddings, Bedrock Converse, passthrough | OSS |
| Routing / load balancing | Partial: CEL rules, virtual models, weighted fallbacks | Yes: roundrobin, chash, semantic, priority | OSS |
| Fallbacks/retries/health checks | Yes: pre-first-byte fallbacks, breakers, key rotation | Yes: status-based fallback, retries, active health checks | OSS |
| LLM-classifier routing | Yes: small model picks a class | No (embedding `semantic` balancer instead) | n/a |
| Capability-aware pruning | Yes: vision, context window, fail-open ([capabilities.md](../capabilities.md)) | No (not found in plugins) | n/a |
| Token/cost budgets | No | Partial: token and `cost_expr` rate windows; no cumulative spend budget found | OSS |
| Rate limits (request/token) | No | Yes: request, concurrency and token | OSS; Redis for shared |
| Keys/consumers/RBAC/SSO/mTLS | Partial: static keys, GitHub SSO for dashboard, no TLS | Yes: many auth plugins, mTLS; Admin API roles `admin`/`viewer` only | OSS |
| Caching (semantic) | No | Yes: exact and semantic | OSS; Redis (Stack for semantic) |
| Guardrails/PII/moderation | No | Yes: regex guard, AWS, Aliyun, Lakera, `data-mask` | OSS; vendor accounts |
| Local-only/data-locality | Yes: fail-closed `:local-only`, `force_local_only` ([privacy.md](../privacy.md)) | No built-in notion; approximate with routes and plugins (unverified) | n/a |
| API translation | Yes: chat, responses, messages, streaming, tools | Yes: OpenAI, Anthropic Messages, Bedrock Converse converters | OSS |
| Model aliasing / glob passthrough / tier variants | Yes: ordered first-match glob aliases, wildcard passthrough exposure, `model:free`-style variants ([cloud-providers.md](../cloud-providers.md)) | None found (unverified): `ai-proxy` sets one `options.model` per instance; no alias or glob-exposure feature seen | n/a |
| Capability knowledge | Yes: upstream discovery, embedded offline table, overrides, per-value provenance in errors/logs/dashboard, fail-open ([capabilities.md](../capabilities.md)) | None found (unverified) | n/a |
| Thinking/request-form translation | Yes: `thinking_levels` nearest-level mapping, `thinking_form`, `sampling_params`, `output_limit_field`, logged as `thinking_mapping` ([dialects.md](../dialects.md)) | Partial: Anthropic Messages to Chat converter maps `thinking` to `reasoning_effort` (`ai-protocols/converters/anthropic-messages-to-openai-chat.lua`); no per-model level tables found | OSS |
| OpenAI Responses API | Yes: passthrough, translation to Chat/Messages, server-held-state pinning for `previous_response_id`/`conversation` ([responses-api.md](../responses-api.md)) | Partial: `openai-responses` protocol is recognized and passed through; the only converters shipped are Messages to Chat and embeddings to Vertex, so no Responses translation or state pinning found | OSS |
| `GET /v1/models` | Yes: one superset list for OpenAI, Anthropic and TypeSafe SDKs, health annotations, `marv_*` fields, key-filtered ([model-list.md](../model-list.md)) | None found (unverified): routes proxy to upstreams; no model-list endpoint seen in the AI plugins | n/a |
| Unknown-model catch-all, response headers | Yes: `routing.catch_all` (never hijacks known models), `response_model_mode`, `X-Marv-Model`/`Route`/`Request-ID` ([routing.md](../routing.md)) | Partial: routes match on URI/host/vars; `request_llm_model` vs `llm_model` exposed as variables and metric labels, not response headers (`plugins/ai-proxy.md`) | OSS |
| Client-disconnect cancel, TTFT | Yes: disconnect cancels upstream; TTFT deadline, pre-first-byte fallback boundary ([resilience.md](../resilience.md)) | Partial: `llm_time_to_first_token` variable for logging; cancel-on-disconnect and TTFT deadline not checked (unverified) | OSS |
| Config safety | Yes: `${env.VAR}` fail-on-unset, YAML anchors, load-time validation with cycle and weight checks (`marv -validate`), no hot reload | Partial: `${{VAR}}` and `${{VAR:=default}}` in `config.yaml`/Admin API settings (`docs/en/latest/admin-api.md`); `apisix test` checks the config; routes hot-reload via etcd | OSS |
| Health checks and token metrics | Yes: zero-token provider-native probes (no synthetic completions) plus passive signals; `marv_tokens_total` from upstream-reported usage, never estimated ([observability.md](../observability.md)) | Partial: active HTTP/TCP probes that count 429/5xx as failures; `apisix_llm_prompt_tokens` and `completion_tokens` metrics plus histograms (`plugins/prometheus.md`); whether probes spend tokens not checked (unverified) | OSS |
| Breaker details | Yes: `gpu_pool` shared scope, hysteresis, single-canary half-open, queue depth as preference, token-normalized TTFT | Partial: threshold-based active/passive checks per instance; none of these refinements found (unverified) | OSS |
| Multi-dialect providers | Yes: `endpoint.dialects`, `dialect_base_urls`, `dialect_auth`, virtual-model dialect narrowing, `dialect` variable in CEL rules ([dialects.md](../dialects.md)) | Partial: protocol detected per request from URI and body (`ai-protocols/`); per-provider mapping of protocol to URL not reviewed (unverified) | OSS |
| Sticky sessions / escalation | Yes: session id hierarchy (`X-Marv-Session-ID`, `prompt_cache_key`, `metadata.session_id`, Claude Code `user_id`), `high_water_mark` vs `reclassify_on_trigger` | None found: `ai-proxy-multi` offers `chash` on vars/headers/consumer, which pins by key but has no escalation | OSS |
| `count_tokens` | Yes: upstream passthrough with local-estimate fallback | None found (unverified) | n/a |
| Observability | Yes: Prometheus, OTLP, decision logs | Yes: Prometheus, OTel, many loggers, LLM variables | OSS |
| Admin UI/dashboard | Partial: read-only | Yes: embedded admin UI, read/write | OSS |
| Control plane/Admin API | Partial: in-memory REST/MCP overrides | Yes: Admin API, Control API, standalone file | OSS |
| HA/clustering | No: single replica | Yes: stateless data planes on shared etcd | OSS |
| State/storage | None, lost on restart | etcd (traditional/decoupled) or none (standalone); Redis for shared limits/cache | OSS |
| MCP | Control plane only | Partial: `openapi-to-mcp`, no MCP proxy found | OSS |
| Extensibility | None | Lua, external plugin runners, Wasm | OSS |
| Config format | One YAML file, restart to apply | `config.yaml` for the node, routes/plugins in etcd via Admin API or `apisix.yaml` | OSS |

## Where marv differs

- **Privacy enforcement is the design center.** `:local-only` and `force_local_only` prune non-local targets, promote local fallbacks and add a transport guard that fails closed ([privacy.md](../privacy.md)). APISIX can route to a local `openai-compatible` endpoint, but I found no per-request hard guard against remote targets.
- **LLM-classifier routing with pre-classification pruning.** Virtual models ask a small classifier to choose a class after dropping classes lacking a needed capability ([virtual-models.md](../virtual-models.md)). APISIX's `semantic` balancer scores embeddings against example utterances and needs a hosted embeddings call on every request.
- **Sticky sessions with escalation** and **local-server awareness** (llama.cpp slots, vLLM/Ollaya queue depth) feeding circuit breakers ([resilience.md](../resilience.md)).
- **Lossless same-dialect passthrough** and capability-aware translation of thinking, vision and tools ([dialects.md](../dialects.md)).
- **Model-aware control surface.** Aliasing and glob passthrough, a capability table with provenance, `GET /v1/models` as one list for several SDKs, `X-Marv-*` response headers and a `routing.catch_all` for unknown names ([cloud-providers.md](../cloud-providers.md), [capabilities.md](../capabilities.md), [model-list.md](../model-list.md), [routing.md](../routing.md)). APISIX is route-centric, and I found no equivalent model catalogue in its AI plugins.
- **Responses API depth.** Besides passthrough, marv translates Responses to Chat/Messages and pins `previous_response_id` follow-ups to the target and key that hold the state ([responses-api.md](../responses-api.md)). APISIX recognizes the Responses protocol but ships no such converter that I found.
- **Zero-token health probes and unestimated usage.** marv probes with provider-native calls and reads usage only from upstream responses. APISIX's active probes are more configurable, and it also reports tokens from upstream usage fields (not verified in code).
- **No runtime dependencies.** One Go binary and one YAML file; no etcd, Redis or Lua runtime.

## Licensing and limits

- **Apache APISIX: Apache 2.0, ASF.** `LICENSE` is Apache 2.0, the sources I read carry ASF headers, and the README describes the AI gateway as plugins of the same project. I found no tier flags, licence checks or "enterprise only" markers in the `ai-*` plugin docs or sources. The only AI-adjacent restrictions are operational: external services such as Redis, embeddings providers, AWS Comprehend, Aliyun, Lakera and Azure AI Search are yours to run or pay for.
- **Release cadence and plugin history (from `CHANGELOG.md`).** Tags 3.18.0, 3.19.0, 3.20.0 and 3.21.0 exist; release dates are not in the changelog and I did not confirm them. `ai-prompt-guard`, `ai-proxy-multi`, `ai-rag` and content moderation appear in the 3.12.0 section; ai-proxy-multi health checks and fallback-by-status plus `ai-aliyun-content-moderation` in 3.14.0; the Redis policy for `ai-rate-limiting`, `ai-cache` (exact then semantic), `ai-lakera-guard` and the `semantic` balancer in the 3.18.0 section; `openapi-to-mcp` in 3.20.0. When `ai-proxy`, `ai-prompt-template`, `ai-prompt-decorator` and `ai-request-rewrite` first appeared is not in what I read (they pre-date 3.12 or are not itemized). The AI plugins change fast, and the changelog marks several breaking changes (for example ai-proxy passthrough removed in 3.12, `ai-aws-content-moderation` priority and deny code changes in 3.18, `ai-proxy-multi` unique instance names in 3.20), so pin and read upgrade notes.
- **API7 and other commercial relatives (not Apache APISIX).** API7.ai, the main APISIX vendor, sells API7 Enterprise and related cloud products, and several plugin docs in the APISIX tree link a canonical page on `docs.api7.ai/hub`. Which AI features, if any, API7 offers beyond the ASF plugins (for example an AI gateway control plane, UI or RBAC) I could not confirm from the Apache repository, and its pricing, terms and limits are unverified. Evaluate those products on their own documentation.
- **Dashboard.** An admin UI is embedded in APISIX and enabled by default; the older standalone `apache/apisix-dashboard` repo is linked from the README, and I did not check its status.
- **Etcd and Redis.** Traditional and decoupled modes require etcd; standalone mode does not, but then config is file-based. Shared token limits need Redis; `ai-cache` always needs Redis (Stack for semantic).
- **marv:** Apache 2.0, no tiers, no hosted offering that I know of.

## Operating footprint

| | marv | APISIX |
|---|---|---|
| Runtime | Go, static binary, distroless image | OpenResty/Nginx with LuaJIT; the 3.21 changelog pins "APISIX Runtime" 1.4.3 (NGINX 1.31.x core), which ships modules such as the FFI HTTP client used by `ai-proxy` |
| Required services | None | etcd (traditional, decoupled), or none (standalone); Redis for shared limits and cache |
| HA | None: `replicaCount: 1`, in-memory state | Multiple data-plane nodes on shared etcd; standalone nodes each load the same file |
| Kubernetes | Optional stateless Helm chart | Ingress controller project (`apisix-ingress-controller`); not reviewed here |
| Config model | `version: 2` YAML validated at startup; restart to apply | `config.yaml` per node (restart for node settings) plus dynamic routes/plugins through the Admin API |
| Admin surface | Loopback listener: metrics, control plane, read-only dashboard | Admin API (key required, optional `allow_admin` IP list), Control API, embedded UI |
| Resource needs | Not documented | Not reviewed; the repo has a `benchmark.md` |

## Choose APISIX if… / Choose marv if…

Choose APISIX if:

- You already run APISIX or need a general API gateway with auth, TLS/mTLS, rate limiting and plugins in front of both APIs and LLMs, and want it all under Apache 2.0.
- You need token rate limits with shared Redis counters, load balancing across providers, or response caching including semantic.
- You need guardrails or moderation (regex guards, AWS, Aliyun, Lakera) and are fine operating the external services.
- You need multiple replicas, dynamic route changes without restarts, or Kubernetes-native management.
- You want to write your own plugins in Lua, a plugin-runner language or Wasm.
- You want an ASF-governed project with wide adoption and optional commercial support.

Choose marv if:

- Keeping prompts on your own network is a hard requirement that must fail closed per request or per key.
- Your traffic is chat/agent calls across local llama.cpp/vLLM/Ollaya servers and a few cloud APIs, and you want an LLM classifier to pick model tiers with capability and health pruning.
- You want one small binary, one YAML file, no etcd or Redis, and accept one replica, static keys, and no spend accounting, rate limits or caching.
- You will put TLS, auth and rate limiting in front (marv can sit behind APISIX) or do without.

## Sources

Accessed 2026-12-05. The project website, `docs.api7.ai` and API7 marketing pages were not opened; the GitHub REST API was refused for this session, so release dates and repository metadata were not retrieved. All APISIX claims come from the git clone and from `git ls-remote` tag listings.

- https://github.com/apache/apisix (shallow clone, `master` at 47d8a6c, 2026-12-05): `LICENSE`, `README.md`, `CHANGELOG.md` (3.21.0 and earlier), `apisix/core/version.lua`, `apisix/plugins/` (listing, `ai-providers/`, `ai-protocols/`, `ai-cache/`), `conf/config.yaml.example`, and `apisix/plugins/ai-protocols/` (`openai-responses.lua`, `converters/`), and under `docs/en/latest/`: `plugins/ai-proxy.md` and `plugins/prometheus.md` (LLM variables and metrics), `admin-api.md` (`${{VAR}}`), `installation-guide.md` (`apisix test`), `plugins/ai-proxy-multi.md`, `ai-rate-limiting.md`, `ai-cache.md`, `ai-prompt-guard.md`, `openapi-to-mcp.md`, `deployment-modes.md`, `dashboard.md`, `external-plugin.md`, `wasm.md`, `mtls.md`, `FAQ.md`.
- marv: `docs/*.md`, `internal/proxy/proxy.go`, `charts/marv/values.yaml`, sibling pages in this directory, at v0.3.1.

Unverified (added in this pass; each "none found" came from a keyword grep of `apisix/plugins/ai-*` and the AI plugin docs, not an audit): model aliasing, capability tables, a models endpoint, `count_tokens` and sticky-session escalation in APISIX; cancel-on-client-disconnect and TTFT deadlines; whether APISIX health probes spend tokens; per-provider multi-dialect URL mapping; API7 tier differences for any of these; docs for marv's `${env.VAR}`/`-validate` behaviour were not re-read line by line. Unverified: release dates of 3.18 to 3.21; first-release version of `ai-proxy`, `ai-prompt-template`, `ai-prompt-decorator` and `ai-request-rewrite`; what API7 Enterprise or any cloud product adds for AI, plus pricing; the current status of `apache/apisix-dashboard`; whether any plugin docs or behavior differ from runtime behavior (nothing was run); Kubernetes ingress controller maturity and AI support; absence of an MCP proxy and of cumulative spend budgets (found none in the plugin list, but not exhaustively audited); Wasm and external-plugin language coverage beyond what the docs state; resource sizing.
