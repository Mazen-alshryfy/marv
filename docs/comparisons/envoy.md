# marv vs Envoy AI Gateway

Envoy AI Gateway is an Apache-2.0 control plane that configures [Envoy Proxy](https://github.com/envoyproxy/envoy) (via Envoy Gateway and Gateway API) to carry LLM, embedding and MCP traffic. Envoy itself is a general-purpose proxy, so most of the heavy lifting (data plane, TLS, auth, rate limiting, HA) comes from Envoy and Envoy Gateway, and the AI layer adds LLM-specific schemas, translation, token accounting and provider auth. Verdict: if you run Kubernetes and need a shared, multi-tenant, horizontally scaled gateway with quotas and mature traffic management, Envoy is the stronger and broader choice; marv is a much smaller single-replica router whose only real edge is LLM-aware routing and fail-closed local-only handling.

> As of 2026-12-05; Envoy AI Gateway v1.3.0 (project now renamed "Agent Router", see below); Envoy Gateway v1.10.0; marv v0.3.1.

Scope: gateway features only (routing, resilience, auth, limits, translation, observability, control plane, deployment, privacy). Release dates come from the GitHub releases page, which shows day and month but not the year; the year is inferred. The project's own docs site (`aigateway.envoyproxy.io`, `theagentrouter.ai`) and `gh api` were unreachable from this session, so feature claims below were read from the project's markdown sources on GitHub and are "documented as available", not hands-on verified.

Naming: the README says Envoy AI Gateway is now **Agent Router**, an Agentic AI Foundation project, with the same code, maintainers, release cadence and Apache-2.0 license. The repo moved to `theagentrouter/agent-router`; CRDs, the `aigateway.envoyproxy.io` API group, the `aigw` CLI, images, Helm charts and the Go module path are unchanged. This page uses "AI Gateway" for both names.

## What Envoy does that marv doesn't

- **Token-based rate limits and quotas** *(AI Gateway + Envoy Gateway)*. `llmRequestCosts` extracts input, cached-input, output, total or CEL-computed token costs; a `BackendTrafficPolicy` global rate limit applies them per tenant (for example `x-tenant-id`) and model. A separate `QuotaPolicy` caps what the gateway spends per provider backend and model, with shadow mode and 429s on exhaustion. marv has no rate limits, spend or budget tracking at all (verified: no limiter code in `internal/`; the only `ratelimit` hits are upstream header pass-through and `Retry-After` handling). Caveats in the Envoy docs: tokens are charged after the response, streams can overshoot, it needs Redis and a rate-limit service, and QuotaPolicy fails open by default if that service is missing.
- **Real HA and horizontal scale** *(Envoy + AI Gateway)*. Envoy is a stateless data plane you can run in many replicas; the controller supports leader election and multiple replicas with HPA. marv is documented as a single-replica `Deployment` with all state in memory ([spec.md](../spec.md): sticky sessions, control-plane overrides and Responses API state maps reset on restart; the Helm chart defaults `replicaCount: 1`).
- **Mature traffic management** *(Envoy Gateway)*. Retries with backoff, timeouts, circuit breaking, outlier detection, connection limits, traffic splitting, mirroring, fault injection, session persistence, zone-aware routing, HTTP/3, multicluster services and header/body mutation are documented task pages in the Envoy Gateway repo. marv has weighted fallbacks, per-model circuit breakers and a first-token deadline, but nothing near this breadth.
- **TLS, mTLS and a full auth stack** *(Envoy Gateway)*. TLS termination and passthrough, client mTLS, backend TLS/mTLS (including SPIRE), JWT authentication and claim authorization, OIDC, API-key and basic auth, ext_authz, IP allow/deny, CORS, CSRF, GeoIP authorization. marv terminates no TLS (verified: no TLS listener in the code; docs say to "put TLS in front") and authenticates with static `virtual_keys` plus `allowed_models` globs.
- **Per-request, per-tenant upstream credentials and workload identity** *(AI Gateway)*. API keys from Secrets, plus short-lived credentials via AWS STS/OIDC, Azure Entra ID and GCP workload federation, with an optional ext_authz-supplied per-request credential for multi-tenant setups. marv does key rotation over static keys from config/env.
- **Broader endpoint coverage** *(AI Gateway)*. Beyond chat, responses and messages: legacy completions, embeddings (translated for Bedrock Titan and Vertex), image generations, audio transcriptions/translations, Cohere rerank, tokenize, Files and Batches (OpenAI schema only), `responses/input_tokens`, and a Decisions API. marv serves only `/v1/chat/completions`, `/v1/responses`, `/v1/messages`, `/v1/messages/count_tokens`, `/v1/systemone` and `/v1/models` (verified in `internal/proxy/proxy.go`); no embeddings, images or audio.
- **Wider provider list with first-class cloud auth** *(AI Gateway)*. 20+ providers documented, with native translation for Bedrock, Azure OpenAI, Vertex AI and Vertex-hosted Claude. marv translates only between OpenAI, Anthropic and TypeSafe dialects and relies on OpenAI-compatible endpoints elsewhere.
- **LLM-aware load balancing for self-hosted fleets** *(Inference Extension)*. The Gateway API Inference Extension's endpoint picker (EPP) uses ext-proc to pick a model-server replica from live metrics such as prefix-cache state and LoRA adapter availability, and AI Gateway integrates it through `InferencePool` with either `HTTPRoute` or `AIGatewayRoute`. marv's local awareness (llama.cpp slots, vLLM/Ollaya queue depth, spillover) works per configured provider endpoint, not across a pool of replicas.
- **MCP gateway** *(AI Gateway)*. Streamable HTTP, server multiplexing, tool filtering, OAuth per the MCP authorization spec, CEL-based tool authorization. marv's MCP surface is its own admin control plane, not a proxy for third-party MCP servers.
- **Standard observability** *(AI Gateway + Envoy)*. OpenTelemetry GenAI metrics (`gen_ai.client.token.usage`, time to first token, time per output token), OpenInference or GenAI-convention traces, Envoy access logs. marv emits its own Prometheus metrics, decision logs and optional OTLP traces ([observability.md](../observability.md)); I did not check whether they follow the GenAI conventions.
- **Kubernetes-native, dynamic config** *(AI Gateway + Envoy Gateway)*. `AIGatewayRoute`, `AIServiceBackend`, `BackendSecurityPolicy`, `QuotaPolicy`, `MCPRoute`, applied via GitOps with live reconciliation, no restart. marv reads one YAML file; live changes go through its opt-in REST/MCP control plane and are held in memory.
- **Extensibility** *(Envoy Gateway)*. ext_proc, Lua, Wasm, dynamic modules, EnvoyPatchPolicy and extension servers. marv has none; you fork it.
- **Ecosystem and governance** *(Envoy)*. Envoy has a large operator base and an open, foundation-hosted ecosystem (not independently sourced here), versus a young single-project router.

Neither marv nor, as far as the docs I read show, AI Gateway has content guardrails or PII filtering; those are *(you build it)* on both sides (for Envoy, via ext_authz/ext_proc/Wasm, or a vendor product). Neither does gateway-side semantic response caching; AI Gateway's "prompt caching" page only translates the provider's `cache_control` marker.

## At a glance

| Feature | marv | Envoy AI Gateway | Where it comes from |
|---|---|---|---|
| Provider breadth | Partial: Anthropic, OpenAI-compatible clouds, OpenRouter, llama.cpp, vLLM, Ollaya, TypeSafe | Yes: 20+ listed, incl. Bedrock, Azure, Vertex | AI Gateway |
| Endpoints beyond chat | No: responses, messages, count_tokens, systemone, models | Yes: embeddings, images, audio, rerank, files, batches (some OpenAI-only) | AI Gateway |
| Routing strategies | Yes: CEL rules, virtual models, weighted fallbacks, nesting | Partial: header/model match, weights, priority | AI Gateway + Gateway API |
| Fallbacks/retries | Yes: pre-first-byte fallback on 429/5xx/timeouts/context overflow | Yes: priority tiers plus Envoy retry policy; richer knobs | Envoy Gateway |
| Load balancing | Partial: per-provider slot/queue awareness | Yes: Envoy LB algorithms; LLM-aware EPP via InferencePool | Envoy; Inference Extension |
| LLM-classifier routing | Yes: small-model classifier picks a class | No (documented): model/header match only | marv |
| Capability-aware pruning | Yes: vision, context window, structured output; fail-open | No (documented) | marv |
| Token rate limits / budgets | No | Yes: usage-based limits and QuotaPolicy; needs Redis | AI Gateway + rate limit service |
| Auth / keys / RBAC / mTLS | Partial: static virtual keys, model allow-list, no TLS | Yes: JWT, OIDC, API key, ext_authz, mTLS, claim authz | Envoy Gateway |
| Caching | No | No gateway response cache; provider prompt-cache passthrough only | n/a |
| Guardrails / PII | No | No (documented); build via ext_proc/ext_authz | you build it |
| Local-only enforcement | Yes: `:local-only`, `force_local_only`, transport guard | No built-in notion; approximate with routes and policy | marv |
| API translation | Yes: OpenAI <-> Anthropic <-> TypeSafe incl. streaming | Yes: OpenAI to Bedrock/Azure/Vertex, Anthropic to Vertex | AI Gateway |
| Observability | Partial: Prometheus, decision logs, OTLP | Yes: GenAI metrics, OTLP traces, access logs | AI Gateway + Envoy |
| Admin UI | Partial: read-only GitHub-SSO dashboard | No AI-specific UI found in docs (unverified) | n/a |
| Dynamic control plane | Partial: opt-in REST/MCP overrides, in memory | Yes: Kubernetes API, live reconcile | Envoy Gateway |
| HA / multi-replica | No: single replica, in-memory state | Yes | Envoy; AI Gateway controller |
| State / storage | None required; lost on restart | Kubernetes API; Redis for quotas and rate limits | AI Gateway |
| MCP support | Control plane only | Yes: MCP gateway (`MCPRoute`, `v1beta1`) | AI Gateway |
| Config format | One YAML file, `${env.VAR}` secrets | Kubernetes CRDs and Gateway API; `aigw run` standalone mode | AI Gateway |
| Model aliasing and exposure | Yes: ordered first-match glob `aliases`, glob `passthrough`, serving-tier variants (`model:free`) | Partial: `modelNameOverride` per backend ref; model-name virtualization across providers; no glob aliases or tier variants found (unverified) | AI Gateway |
| Capability knowledge | Yes: discovery, embedded table, per-model overrides, per-value provenance in errors, logs and dashboard | No (documented): no capability table or provenance | marv |
| Thinking and request-form translation | Yes: `thinking_levels` nearest-level mapping, `thinking_form`, `sampling_params`, `output_limit_field`, logged as `thinking_mapping` | Partial: unified `thinking` extension field translated for Vertex Gemini, GCP Anthropic and Bedrock | AI Gateway |
| Responses API | Yes: passthrough or translation to Chat Completions/Messages; follow-ups pinned to the target and key holding server state | Partial: passthrough, plus a Chat Completions bridge that rejects `previous_response_id`, `conversation` and `store: true` | AI Gateway |
| `GET /v1/models` | Yes: one superset for OpenAI, Anthropic and TypeSafe SDKs; health annotations, `<id>:local-only` entries, paging, key-filtered | Partial: OpenAI-format list of models declared in `AIGatewayRoute`s (ID, owner, created) | AI Gateway |
| Unknown-model catch-all and response headers | Yes: `routing.catch_all` (never for known models), `response_model_mode`, `X-Marv-Model/Route/Request-ID` | No equivalent found for catch-all (unverified); routing uses the `x-ai-eg-model` header, and access logs can carry it | AI Gateway |
| Client-disconnect cancellation, first-token deadline | Yes: upstream cancel frees GPU slots; fallback only before first byte; TTFT deadline | Not read; Envoy timeouts and retries apply (unverified for cancel behavior) | Envoy Gateway |
| Config safety | Partial: fail-on-unset `${env.VAR}`, YAML anchors, load-time validation (cycles, weights, `-validate`), no hot reload | Yes: CRD schema validation and status conditions, live reconcile | AI Gateway + Kubernetes |
| Health checks | Yes: zero-token probes (reachability, `/v1/models`, engine endpoints) plus passive signals | Partial: Envoy health checking and outlier detection (not read in detail, unverified); no LLM-engine probes found | Envoy Gateway |
| Token usage metrics | Yes: `marv_tokens_total` from upstream-reported usage, never estimated | Yes: `gen_ai.client.token.usage` and `llmRequestCosts` from response usage | AI Gateway |
| Circuit-breaker detail | Yes: `gpu_pool` shared scope, hysteresis, single half-open canary, queue depth as preference, token-normalized TTFT | Partial: Envoy circuit breaking and outlier detection; no GPU-pool, slot or TTFT signals (unverified) | Envoy Gateway |
| Multi-dialect providers | Yes: `endpoint.dialects`, per-dialect base URLs and auth, virtual-model dialect narrowing, `dialect` in CEL rules | Partial: a backend declares one API schema; Anthropic-format endpoints are served on a separate path prefix | AI Gateway |
| Sticky sessions and escalation | Yes: session-ID hierarchy (header, `prompt_cache_key`, metadata, Claude Code `user_id`); `high_water_mark` or `reclassify_on_trigger` | Session persistence only (Envoy Gateway); no LLM-aware escalation | Envoy Gateway |
| `count_tokens` | Yes: upstream passthrough, local estimate fallback | Yes: Anthropic `count_tokens` passed to GCP Anthropic and Bedrock count APIs; no local estimate found | AI Gateway |

## Inference Extension and plain Envoy

**Gateway API Inference Extension** *(Inference Extension)*. A Kubernetes project (Apache-2.0) that turns a gateway into an inference gateway for self-hosted models via an endpoint picker over ext-proc and the `InferencePool` API. Its README says the EPP routes on signals such as prefix-cache state and LoRA adapter availability and that the project "is GA'd", while its roadmap text still speaks of working "towards" GA; treat the maturity of individual pieces as unverified. The README also says the EPP and related APIs have moved to llm-d repositories, with a lightweight EPP and the `InferencePool` API remaining. The AI Gateway docs list prerequisites (the extension CRDs, Envoy Gateway with InferencePool support, an EPP) but no version matrix I could read. I did not research Istio's integration; it is out of scope here.

**Plain Envoy / Envoy Gateway** *(Envoy, Envoy Gateway, you build it)*. Without the AI layer you get a superb proxy that knows nothing about LLMs: no token accounting, no OpenAI/Anthropic translation, no model-name routing from the body, no provider auth schemes. You would write ext_proc, Lua or Wasm for that. marv's own research ([implementation-options.md](../research/implementation-options.md)) rejected this route for its needs. Choose it only when you already have an Envoy fleet and want to write the AI logic yourself.

## Where marv differs

- **Routing is LLM-aware by default.** A small model can classify each prompt into classes, with sticky sessions and escalation when a conversation outgrows its model ([routing.md](../routing.md), [virtual-models.md](../virtual-models.md), [resilience.md](../resilience.md)). In AI Gateway the equivalent is something you build as an ext_proc/ext_authz filter.
- **Capability pruning.** marv drops targets known not to support images, structured output or the estimated context size, and never prunes on unknown metadata ([capabilities.md](../capabilities.md)).
- **Fail-closed local-only.** `:local-only` and `force_local_only` prune non-local targets and abort with an error rather than leak ([privacy.md](../privacy.md)). Envoy can approximate this with route and egress policy, but it is not a built-in concept.
- **Fallback decisions use live local-server state**, such as llama.cpp slot occupancy and first-token deadlines, with fallback allowed only before the first byte reaches the client ([resilience.md](../resilience.md)).
- **Model knowledge and the model list.** marv resolves each model's capabilities from discovery, an offline table and overrides, with provenance, and maps thinking levels and request forms across dialects ([capabilities.md](../capabilities.md)); `GET /v1/models` is one annotated superset ([model-list.md](../model-list.md)). AI Gateway has `modelNameOverride` and a unified `thinking` field but no capability layer I found.
- **Responses state is pinned.** Follow-ups using `previous_response_id` or `conversation` return to the target and provider key that created the state ([responses-api.md](../responses-api.md)); AI Gateway's Responses bridge rejects those fields. The pin map is in memory and lost on restart.
- **Cancellation and token-free health.** Client disconnects cancel upstream calls so GPU slots free at once, and health probes never spend tokens ([resilience.md](../resilience.md), [local-providers.md](../local-providers.md)). I did not find the equivalent in the AI Gateway docs.
- **Operations are small.** One static binary and one YAML file, with no cluster, controller, Redis or CRDs. That is a deliberate trade for the limits listed above, not a superset.

## Licensing and limits

- **License.** Envoy AI Gateway / Agent Router, Envoy Gateway, Envoy and the Gateway API Inference Extension all carry the Apache License 2.0 (confirmed from each repo's LICENSE file). Nothing I found in the AI Gateway docs is commercial-only.
- **Commercial products built on Envoy** (not Envoy AI Gateway itself): vendors such as Tetrate, Solo.io, Kong and others sell distributions or separate gateways with support, enterprise features and, in some cases, guardrails. I did not verify any vendor's feature set or pricing; the AI Gateway provider list does include Tetrate's Agent Router Service as a backend.
- **Maturity.** The README states no explicit maturity level. In the docs I read, only "A2A Traffic" is labelled preview. In the v1.3.0 release notes (secondary, via a page summary), quota-aware backend failover is described as preview and needs an Envoy build with `host_allowlist` that Envoy v1.40.2 lacks, plus a rate-limit service with dynamic metadata enabled. `MCPRoute` is `aigateway.envoyproxy.io/v1beta1` and its `Backend` dependency is `gateway.envoyproxy.io/v1alpha1`. Per the release notes, v1.3.0 changed `QuotaPolicy` types and removed a deprecated field; expect API churn on minor releases and read the notes before upgrading.
- **Support matrix.** v1.3.x requires Envoy Gateway v1.10.0+, Kubernetes v1.32+ and Gateway API v1.6.1; older minors back to v0.5 are listed as supported, others end of life ([compatibility.md](https://raw.githubusercontent.com/theagentrouter/agent-router/main/site/docs/compatibility.md)).
- **marv** is a single project with no HA mode; see [spec.md](../spec.md) for its design status.

## Operating footprint

- **Runtime.** Envoy Proxy (C++) as the data plane, an AI Gateway extproc container in the request path, the AI Gateway controller, and Envoy Gateway as the control plane. Whether extproc runs as a sidecar is not stated in the page I read (unverified). The extension server is described as CPU-bound and a possible bottleneck under load.
- **Kubernetes.** Required for the full feature set (CRDs, Gateway API). `aigw run` offers a local standalone OpenAI-compatible router on `localhost:1975`; I did not evaluate how much of the policy surface it covers.
- **Extra dependencies.** Redis plus a rate-limit service for token limits and quotas; the Helm chart does not deploy Redis. Quota checks fail open unless `quotaRateLimitFailureModeDeny` is set.
- **HA.** Multiple controller replicas with leader election and an example HPA (2 to 10 replicas on CPU); Envoy replicas scale as usual. No benchmark numbers were found.
- **Config model.** Declarative Kubernetes resources reconciled continuously. Per-gateway extproc settings via `GatewayConfig`.
- **marv.** One static Go binary (distroless image, optional stateless Helm chart), one YAML file, data plane on `:8080`, admin on a separate listener. No TLS, no clustering, state in RAM. Operationally trivial, and correspondingly limited.

## Choose Envoy AI Gateway if… / Choose marv if…

Choose Envoy AI Gateway if:

- You already run Kubernetes and want gateway config as CRDs under GitOps.
- You need per-tenant token limits, upstream budgets, or usage attribution.
- You need multiple replicas, rolling upgrades and no loss of state on a restart.
- You need TLS/mTLS, JWT/OIDC, ext_authz and the rest of Envoy's security features in front of LLM traffic.
- You need embeddings, images, audio, rerank, batches or direct Bedrock, Azure OpenAI and Vertex support.
- You run a pool of vLLM-style replicas and want endpoint-picker load balancing.
- You need an MCP gateway or want to write your own Envoy filters.

Choose marv if:

- You are one person or a small team with a few cloud keys and some LAN GPU boxes, and want one binary and one file.
- You need routing by prompt difficulty, capability pruning, or sticky sessions with escalation without writing a filter.
- You need a hard, fail-closed `:local-only` guarantee that is easy to audit.
- Chat, responses, messages and token counting are all you need, and a single replica is acceptable.

They are not mutually exclusive: marv can sit behind Envoy (Envoy handling TLS, authn and rate limits, marv handling model choice), or beside it as a local-first router that Envoy fronts for the whole organisation.

## Sources

All accessed 2026-12-05.

- https://github.com/envoyproxy/ai-gateway and https://github.com/theagentrouter/agent-router: project README, rename notice, provider list, license, two-tier pattern.
- https://raw.githubusercontent.com/envoyproxy/ai-gateway/main/LICENSE, https://raw.githubusercontent.com/envoyproxy/gateway/main/LICENSE, https://raw.githubusercontent.com/envoyproxy/envoy/main/LICENSE, https://raw.githubusercontent.com/kubernetes-sigs/gateway-api-inference-extension/main/LICENSE: Apache-2.0 confirmation.
- https://github.com/envoyproxy/ai-gateway/releases: v1.3.0 and preview items (page summary; year not shown).
- https://github.com/envoyproxy/gateway/releases: Envoy Gateway v1.10.0.
- https://raw.githubusercontent.com/theagentrouter/agent-router/main/site/docs/index.md and `.../capabilities/index.md`: capabilities, preview labels.
- `.../capabilities/llm-integrations/supported-endpoints.md`, `supported-providers.md`, `prompt-caching.md`: endpoints, providers, prompt-cache passthrough.
- `.../capabilities/traffic/provider-fallback.md`, `usage-based-ratelimiting.md`, `quota-policy.md`, `model-virtualization.md`: fallback, token limits, quotas, model mapping.
- `.../capabilities/security/index.md`, `upstream-auth.mdx`, `.../capabilities/mcp/index.md`: auth, upstream credentials, MCP.
- `.../capabilities/observability/metrics.md`, `tracing.md`: GenAI metrics and trace conventions.
- `.../capabilities/scaling.md`, `gateway-config.md`, `.../concepts/architecture/index.md`, `.../inference/index.md`, `inferencepool-support.md`: HA, extproc config, architecture, InferencePool.
- `.../site/docs/compatibility.md`: version matrix.
- https://raw.githubusercontent.com/kubernetes-sigs/gateway-api-inference-extension/main/README.md: Inference Extension scope and maturity wording.
- https://github.com/envoyproxy/gateway/tree/main/site/content/en/latest/tasks/ (`traffic`, `security`, `extensibility`): Envoy Gateway feature page listings (titles only; contents not read).
- marv: `docs/spec.md`, `docs/admin.md`, `docs/routing.md`, `docs/research/implementation-options.md`, `charts/marv/values.yaml`, `internal/proxy/proxy.go`, at v0.3.1.

Added in the feature pass (read from the cloned `theagentrouter/agent-router` repo, `site/docs/`): `capabilities/traffic/model-virtualization.md`, `api/api.mdx` (`modelNameOverride`, `llmRequestCosts`), `capabilities/llm-integrations/vendor-specific-fields.md` (unified `thinking`), `connect-providers.md` (Responses bridge rejections), `supported-endpoints.md` (`GET /v1/models`, Anthropic `count_tokens`), `capabilities/observability/accesslogs.md` and `metrics.md` (`x-ai-eg-model`, token and TTFT metrics), `capabilities/traffic/provider-fallback.md`. marv side: `README.md`, `docs/{cloud-providers,capabilities,dialects,responses-api,model-list,routing,resilience,local-providers,observability,virtual-models,spec}.md`.

Unverified (feature pass): glob aliases or tier variants in AI Gateway; a catch-all for unknown models; upstream-cancel behavior on client disconnect; Envoy active health checking and outlier detection detail; Envoy circuit-breaker signals for LLM servers; whether `aigw`/CRDs offer anything like per-dialect backend URLs; local-estimate token counting; LLM-aware session escalation. Row entries marked "unverified" were not searched exhaustively.

Unverified: exact release years; Envoy AI Gateway guardrails (none found, not exhaustively searched); admin UI; whether extproc is a sidecar; vendor product features; Istio integration; marv's GenAI-convention compliance; Inference Extension GA status of each component.
