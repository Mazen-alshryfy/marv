# marv vs LiteLLM

LiteLLM (by BerriAI) is a Python SDK plus a self-hosted AI Gateway ("LiteLLM Proxy") that exposes 100+ providers behind an OpenAI-style API, with virtual keys, spend tracking, budgets, rate limits, caching, guardrails, load balancing and an admin UI. The core is MIT-licensed; some features sit under a separate commercial license (`litellm/enterprise/`) and need a paid subscription for production use. Honest verdict: LiteLLM is a far broader and more mature general-purpose gateway, and for most multi-tenant, multi-replica or budget-controlled deployments it is the better choice; marv is a much narrower, single-replica router that only makes sense if you specifically want its privacy-first, classifier-driven local/cloud routing.

> As of 2026-12-05; LiteLLM v1.112.2 (latest stable GitHub release; `main` was at 1.114.0 in `pyproject.toml`); marv v0.3.1.

Scope: gateway features only. LiteLLM also ships an SDK, MCP gateway, A2A agent gateway and other products; those are out of scope here.

## What LiteLLM does that marv doesn't

- **Much wider provider and model coverage.** The repo has roughly 170 provider integration directories under `litellm/llms/` (Bedrock, Vertex, Azure, Cohere, Mistral, Groq, Ollama, vLLM, Together, and many more) *(OSS)*. marv speaks OpenAI Chat Completions, OpenAI Responses, Anthropic Messages and TypeSafe, and reaches a provider only if it speaks one of those dialects ([dialects.md](../dialects.md)).
- **Far more endpoints.** LiteLLM lists `/chat/completions`, `/responses`, `/embeddings`, `/images`, `/audio`, `/batches`, `/rerank`, `/a2a`, `/messages` and more *(OSS, per its README)*; fine-tuning, files and OCR route modules also exist in the repo. marv serves only `POST /v1/chat/completions`, `/v1/responses`, `/v1/messages`, `/v1/messages/count_tokens`, `/v1/systemone` and `GET /v1/models` (checked in `internal/proxy/proxy.go`). No embeddings, images, audio, batches, rerank or files.
- **Spend tracking and budgets.** Per-key, per-user, per-team and per-model budgets with reset windows, plus a spend-log store *(OSS; needs Postgres)*. Some budget variants are license-gated in code, e.g. per-team model budgets call `premium_user` checks *(Enterprise; exact boundary per docs unverified)*. marv has no spend, cost or budget concept at all.
- **Rate limits.** RPM/TPM and max-parallel-request limits per key, user, team and model, including multi-instance enforcement via Redis *(OSS; Redis for multi-instance)*. marv has none; `virtual_keys` only carry `name`, `key`, `allowed_models`, `force_local_only` and `debug_logging`.
- **Real multi-tenant identity.** Virtual keys, internal users, teams, organizations, key rotation and an API to create them at runtime *(OSS; needs Postgres)*. Admin-UI SSO is documented as free for up to 5 users *(per LiteLLM docs, via search snippet; docs pages themselves unreachable, unverified)*; more SSO users, SCIM, team-admin roles, key tags, audit logs and advanced RBAC are premium-gated *(Enterprise)*. marv's keys are static entries in a YAML file.
- **Response caching.** In-memory, Redis, S3, GCS, Azure Blob and semantic caches (Redis, Qdrant, Valkey) are in the repo *(OSS; Redis or a vector store for the shared/semantic variants)*. marv has no response cache; it only passes Anthropic `cache_control` through.
- **Guardrails and content controls.** Dozens of guardrail integrations (Presidio PII, Lakera, Bedrock, Azure Content Safety, Aporia, and many vendors), a built-in content filter and prompt-injection hook are in the repo *(mixed: most hooks OSS, some enterprise hooks such as banned keywords, secret detection and LLM Guard live under `litellm/enterprise/`; attaching guardrails per key or team is license-gated in code)*. marv does no PII filtering, redaction of requests, or content moderation.
- **More routing and load-balancing strategies.** `simple-shuffle`, `least-busy`, usage-based, latency-based and cost-based strategies, plus tag-based routing, complexity/auto routers, retries, cooldowns, `context_window_fallbacks` and `content_policy_fallbacks` *(OSS)*. marv has weighted fallbacks and an LLM classifier but no cost-, latency- or usage-based balancing across deployments of the same model.
- **Horizontal scale.** Run many gateway replicas against one Postgres (optionally a read replica) and Redis for shared rate-limit and cooldown state *(OSS)*. marv is single-replica with all state in memory.
- **Admin UI and management API that can write.** Create keys, teams, models and budgets from the UI or REST API at runtime *(OSS; needs Postgres)*. marv's dashboard is read-only and its control plane can only drain targets and patch route targets in memory.
- **Broader observability integrations.** Prometheus, Langfuse, OpenTelemetry, Datadog, Slack/PagerDuty alerting and many logging callbacks *(OSS for most; the Prometheus module references premium gating for some label features, unverified)*. marv offers Prometheus, structured logs and OTLP traces only.
- **Cross-replica routing state.** Session and Responses-API affinity pins have a Redis-backed store (`RouterSessionPinStore`), so they can survive restarts and span replicas *(OSS; Redis)*. marv keeps response-state pins and sessions in process (50,000 entries, 30 days) and loses them on restart.
- **Latency- and TTFT-aware strategies and a DB-backed model registry.** The latency-based strategy can use a TTFT percentile, and models added through the API are reloaded across pods on an interval *(OSS; needs Postgres)*.
- **Ecosystem and maturity.** Large user base, frequent releases (multiple stable and LTS releases per week at the time of checking), Terraform and one-click deploy templates, commercial support and SLAs *(support and SLAs: Enterprise)*.

## At a glance

| Feature | marv | LiteLLM | LiteLLM tier |
|---|---|---|---|
| Provider/model breadth | Partial: OpenAI/Anthropic/TypeSafe-dialect upstreams, local llama.cpp/vLLM/Ollaya | Yes: 100+ providers | OSS |
| Endpoints beyond chat | No: chat, responses, messages, count_tokens, models, systemone only | Yes: embeddings, images, audio, batches, rerank, more | OSS |
| Routing strategies | Partial: CEL rules, virtual models, weighted fallbacks | Yes: shuffle, least-busy, usage, latency, cost, tag-based | OSS |
| Fallbacks/retries | Yes: pre-first-byte fallbacks, breakers, key rotation | Yes: retries, fallbacks, cooldowns, context/content-policy fallbacks | OSS |
| Load balancing | Partial: weighted fallbacks, load-aware spillover for local servers | Yes: across deployments of one model name | OSS |
| Semantic/LLM-classifier routing | Yes: LLM classifier with classes | Partial: auto/complexity routers (heuristic and semantic) | OSS (some routers may be gated; unverified) |
| Capability-aware pruning | Yes: vision, context window, etc., fail-open ([capabilities.md](../capabilities.md)) | Partial: pre-call context-window checks | OSS |
| Budgets/spend tracking | No | Yes | OSS (needs Postgres); some variants Enterprise |
| Rate limits | No | Yes: RPM/TPM/parallel | OSS (Redis for multi-instance) |
| Virtual keys/teams/RBAC/SSO | Partial: static keys with `allowed_models`; GitHub SSO for dashboard only | Yes | Keys/teams OSS (Postgres); SSO >5 users, SCIM, advanced RBAC Enterprise |
| Caching | No | Yes: in-memory, Redis, S3, semantic | OSS (backing store needed) |
| Guardrails/PII | No | Yes: many integrations | Mixed OSS/Enterprise |
| Local-only/data-locality enforcement | Yes: fail-closed `:local-only`, `force_local_only` ([privacy.md](../privacy.md)) | Partial: sensitive-data routing hook and per-key model restrictions, no equivalent hard transport guard verified | Unverified |
| API translation (OpenAI<->Anthropic) | Yes: chat, responses, messages, streaming, tools, vision, thinking | Yes: `/messages`, `/chat/completions`, `/responses` | OSS |
| Observability/metrics/tracing | Yes: Prometheus, OTLP, structured decision logs | Yes: many callbacks, Prometheus, OTel | Mostly OSS |
| Admin UI | Partial: read-only, GitHub OAuth | Yes: read/write | OSS; SSO beyond 5 users Enterprise |
| Dynamic control plane/API | Partial: in-memory drains and route overrides, REST and MCP | Yes: full CRUD for keys, teams, models | OSS (Postgres) |
| HA/multi-replica | No: single replica by design | Yes | OSS (Postgres, Redis) |
| State/storage requirements | None; in-memory, lost on restart | Postgres for keys/spend/UI; Redis for shared limits/cache | OSS |
| Config format | YAML file, restart to change (plus in-memory overrides) | YAML plus DB-stored runtime config | OSS |
| Model aliasing / wildcard exposure | Yes: ordered first-match glob `aliases`, `passthrough` globs, `model:free` tier variants | Yes: `model_group_alias`, wildcard deployments (`openai/*`), optional `/v1/models` listing of wildcard routes | OSS |
| Capability knowledge | Yes: upstream discovery, offline embedded table, per-model overrides, per-value provenance in errors, logs and dashboard | Partial: `model_prices_and_context_window.json` map with `supports_*` flags; no per-value provenance found | OSS (provenance: unverified) |
| Thinking-level / request-form mapping | Yes: `thinking_levels` nearest-level map, `thinking_form`, `sampling_params`, `output_limit_field`, logged as `thinking_mapping` | Partial: `reasoning_effort` mapped to Anthropic thinking budget or adaptive thinking by model; `supports_*_reasoning_effort` flags in the model map | OSS |
| Responses API | Yes: passthrough, translation to Chat/Messages, state pinned to the target and key that created it | Yes: `/responses`; `previous_response_id` affinity to the originating deployment via `deployment_affinity` pre-call check | OSS (affinity state in Redis when multi-replica: unverified) |
| `GET /v1/models` | Yes: one superset for OpenAI, Anthropic and TypeSafe SDKs, health annotations, `marv_*` fields, `:local-only` entries, paging, key-filtered | Partial: `/models`, `/v1/models`, `/model/info`; `model_list_healthy_only` hides unhealthy models (needs background health checks) | OSS |
| Unknown-model catch-all / response model mode | Yes: `routing.catch_all` (never hijacks known models), `response_model_mode: requested\|upstream` | Partial: wildcard `*` deployments catch unknown names; per-request response-model behavior unverified | OSS (unverified) |
| Response headers | `X-Marv-Model`, `X-Marv-Route`, `X-Marv-Request-ID` | `x-litellm-call-id`, `x-litellm-model-id`, `x-litellm-model-group`, `x-litellm-attempted-fallbacks`, cost headers | OSS |
| Client-disconnect cancellation | Yes: propagated upstream so GPU slots free at once | Partial: `cancel_on_disconnect` general setting, non-streaming requests only per its description; logged as 499 | OSS |
| First-token deadline / pre-first-byte fallback | Yes: TTFT deadline scaled by prompt size; fallback only before first byte | Partial: `stream_timeout`, retries and fallbacks; no token-scaled TTFT deadline found (unverified) | OSS |
| Config interpolation and validation | `${env.VAR}` (fails on unset), YAML anchors, load-time validation incl. cycle and weight checks (`marv -validate`), no hot reload | `os.environ/VAR` references in config; DB-stored models reload on an interval (`proxy_config_reload_interval_seconds`); offline validator unverified | OSS |
| Health checks | Zero-cost provider-native probes plus passive signals; never spends tokens | Background health checks call the model with a real request (default `max_tokens` 16, configurable), so they cost tokens; `enable_health_check_routing` can drop unhealthy deployments | OSS |
| Token-usage metrics | `marv_tokens_total` from upstream-reported usage only | Yes: `litellm_total_tokens_metric` and input/output counters, plus spend metrics | OSS (some label features possibly gated, unverified) |
| Circuit breaking | `gpu_pool` shared scope, hysteresis, single-canary half-open, queue depth as preference, token-normalized TTFT | Partial: `cooldown_time`, `allowed_fails` and policies per deployment; latency-based strategy can use TTFT percentile | OSS |
| Multi-dialect providers / `dialect` in rules | Yes: `endpoint.dialects`, `dialect_base_urls`, `dialect_auth`, virtual-model dialect narrowing, `dialect` CEL variable | No equivalent found (unverified); one `custom_llm_provider` per deployment | OSS (unverified) |
| Sticky sessions / escalation | Yes: ID hierarchy (`X-Marv-Session-ID`, `prompt_cache_key`, `metadata.session_id`, Claude Code `metadata.user_id`), `high_water_mark` or `reclassify_on_trigger` | Partial: `DeploymentAffinityCheck` pins by API-key hash or session ID, with TTL, for prompt-cache locality; no escalation policy found | OSS (Redis-backed pins) |
| `count_tokens` | Yes: upstream passthrough, local-estimate fallback | Yes: `/v1/messages/count_tokens` and `/utils/token_counter`; fallback behavior unverified | OSS |

## Where marv differs

- **Privacy enforcement is the design center.** `:local-only` and `force_local_only` prune non-local targets, promote local fallbacks and add a hard transport guard that fails closed with `403`/`503` ([privacy.md](../privacy.md)). Debug capture of `:local-only` bodies is redacted by default (`telemetry.redact_local_only_bodies`).
- **LLM-classifier routing with pre-classification pruning.** Complex virtual models ask a small classifier to pick among declared classes, after pruning classes whose primary target lacks a needed capability or health ([virtual-models.md](../virtual-models.md)). LiteLLM's auto routers are a different design; I did not verify whether it prunes by capability before classification.
- **Sticky sessions with escalation.** Opt-in session pinning for KV-cache locality, with `high_water_mark` escalation ([resilience.md](../resilience.md)).
- **Local-server awareness.** Circuit breakers read llama.cpp slot occupancy and vLLM/Ollaya queue depth, and can be shared across a `gpu_pool`.
- **Capability knowledge with provenance.** Each capability value records where it came from (embedded table, provider default, discovery, model config) and that is shown in rejection errors, decision logs and the dashboard; fail-open semantics are explicit ([capabilities.md](../capabilities.md)). LiteLLM's model map is comparable in breadth, but I found no per-value provenance.
- **Health checks that cost nothing.** marv probes with provider-native, zero-cost endpoints and passive signals, never synthetic completions, and reports tokens only as the upstream reported them. LiteLLM's health checks issue real model calls.
- **Responses state pinning by provider key.** Follow-ups go back to the target and the exact provider key that created the state, and fail rather than hit another target ([responses-api.md](../responses-api.md)). LiteLLM pins to the deployment, with a Redis store available.
- **Native multi-dialect providers and one model list.** A provider can declare several dialects with their own base URLs and auth, and `GET /v1/models` serves OpenAI, Anthropic and TypeSafe SDKs from one response.
- **Lossless same-dialect passthrough.** When client and upstream share a dialect, only `model` and auth headers are rewritten, so beta and vendor fields survive ([dialects.md](../dialects.md)).
- **No database, one static binary.** Go, distroless image, no Postgres or Redis, and configuration that can be validated offline in CI (`-validate`).
- **Single license.** Apache 2.0, with no enterprise tier or feature gating in the repository.

## Licensing and limits

- **LiteLLM core: MIT.** The `LICENSE` file says everything outside `litellm/enterprise/` is MIT, Copyright 2023 Berri AI ([LICENSE](https://raw.githubusercontent.com/BerriAI/litellm/main/LICENSE)).
- **Enterprise directory: commercial.** Code under `litellm/enterprise/` may be used in production only with a BerriAI subscription "for the correct number of user seats"; copying and modifying for development and testing is allowed without one ([enterprise LICENSE](https://github.com/BerriAI/litellm/blob/main/litellm/enterprise/LICENSE.md)). Pricing is not published in anything I could reach; treat any figure you see elsewhere as unverified.
- **License gating is runtime, not just directory-based.** The proxy checks a `LITELLM_LICENSE` key (`premium_user`) and returns 403 for gated operations. In the source I saw it gate, among others: assigning team admins, key tags, wildcard model access groups, per-team model budgets, SCIM, key/team-level guardrails, and some SSO operations. The official docs' feature-by-feature enterprise table could not be fetched (`docs.litellm.ai` is blocked in this environment), so the complete list is unverified; consult [the enterprise docs](https://docs.litellm.ai/docs/enterprise).
- **SSO cap.** Docs (via a search snippet, not read directly) say SSO is free up to 5 users and needs a license beyond that; audit logs, SCIM and org/team admin roles are Enterprise. Unverified against current docs.
- **Database requirement.** Virtual keys, spend tracking, teams and the UI need Postgres (`DATABASE_URL`). Without it LiteLLM runs as a config-file-only proxy with a master key.
- **Hosted option.** BerriAI offers a hosted/managed LiteLLM and enterprise support; terms and pricing not verified.
- **marv:** Apache 2.0, no license tiers in the repository; no hosted offering that I know of.

## Operating footprint

| | marv | LiteLLM |
|---|---|---|
| Language/runtime | Go, static binary, distroless image | Python (FastAPI/uvicorn); the repo also builds a Rust component for the SDK core |
| Required services | None | Postgres for keys/spend/UI; Redis recommended for multi-replica limits and caching |
| HA story | None: `replicaCount: 1`, in-memory sessions, drains and Responses-API state lost on restart ([spec.md](../spec.md)) | Run N replicas on shared Postgres/Redis |
| Config model | `version: 2` YAML, `${env.VAR}` expansion, validated at startup; no hot reload found in code, restart to apply (control-plane overrides excepted) | YAML `config.yaml` plus runtime changes stored in the DB |
| Admin surface | Separate loopback listener: `/metrics`, `/healthz`, control plane, read-only dashboard | Same server: management API and UI |
| Startup time / image size | Not documented | Not verified; the project advertises 8 ms P95 overhead at 1k RPS (its own benchmark, unverified) |

## Choose LiteLLM if…

- You need budgets, spend tracking, per-key or per-team rate limits, or chargeback.
- You serve many teams or users and need self-service key management, SSO and RBAC.
- You need embeddings, images, audio, batches, rerank or other non-chat endpoints.
- You use many providers (Bedrock, Vertex, Azure, and so on) beyond OpenAI/Anthropic-compatible APIs.
- You need caching, PII or content guardrails at the gateway.
- You need multiple replicas, a shared state store and runtime changes without restarts.
- You want vendor support, SLAs and a large community, and can pay for Enterprise if you hit the gated features.

## Choose marv if…

- Keeping prompts on your own network is a hard requirement and you want it enforced fail-closed per request or per key.
- Your traffic is mostly chat/agent calls (including Claude Code and OpenAI-compatible clients) across a mix of local llama.cpp/vLLM/Ollaya servers and a few cloud APIs.
- You want an LLM classifier to choose among model tiers, with capability and health pruning and local fallbacks.
- You want a single small binary with no database, run as one replica, and are fine with static YAML keys and no spend accounting.
- You accept that you will need another layer (or LiteLLM) for budgets, rate limits, caching and guardrails.

## Sources

Accessed 2026-12-05. `docs.litellm.ai` and `www.litellm.ai` could not be reached from this environment (DNS blocked), so claims below come from the repository, not the docs site, unless noted.

- https://github.com/BerriAI/litellm — README: feature summary, endpoint list, enterprise section, "8ms P95" claim.
- https://github.com/BerriAI/litellm/releases — latest stable v1.112.2, LTS 1.108.x, pre-releases; release years not shown on the page (assumed 2026).
- https://raw.githubusercontent.com/BerriAI/litellm/main/LICENSE — MIT with `litellm/enterprise/` carve-out.
- https://github.com/BerriAI/litellm/blob/main/litellm/enterprise/LICENSE.md — commercial terms (read from a shallow clone of `main`, commit eb9dffd4).
- Shallow clone of `main` (`litellm/router.py`, `litellm/router_strategy/`, `litellm/caching/`, `litellm/proxy/guardrails/`, `litellm/proxy/hooks/`, `litellm/llms/`, `litellm/proxy/management_endpoints/`): routing strategies, fallbacks, caches, guardrail hooks, rate-limiter hooks, provider count, `premium_user` gating call sites.
- https://docs.litellm.ai/docs/enterprise — SSO up to 5 users free; audit logs, SCIM, org/team admin Enterprise (seen only as a web-search summary, not fetched; unverified).
- Shallow clone of `main`, added in this pass: `litellm/proxy/_types.py` (`cancel_on_disconnect`, `background_health_checks`, `model_list_healthy_only`, `return_wildcard_routes`, `proxy_config_reload_interval_seconds`); `litellm/proxy/health_check.py` (health checks via `litellm.ahealth_check`, `max_tokens` default 16); `litellm/router_utils/pre_call_checks/deployment_affinity_check.py` and `responses_api_deployment_check.py` (affinity); `litellm/router_strategy/lowest_latency.py` (`ttft_percentile`); `litellm/llms/anthropic/chat/transformation.py` (`_map_reasoning_effort`); `litellm/proxy/common_request_processing.py` (`x-litellm-*` headers); `litellm/proxy/anthropic_endpoints/` (`/v1/messages/count_tokens`); `litellm/integrations/prometheus.py` (token metrics); `litellm/router.py` (`model_group_alias`, `cooldown_time`, `allowed_fails`, `stream_timeout`); `model_prices_and_context_window.json`.
- Unverified in this pass (code read only, no docs, nothing run): whether `cancel_on_disconnect` covers streaming, wildcard catch-all semantics versus `routing.catch_all`, per-request response-model behavior, `count_tokens` fallback, offline config validation, multi-dialect providers, capability provenance, and Redis-backed affinity behavior across replicas.
- marv: `docs/*.md`, `internal/proxy/proxy.go`, `internal/config/types.go`, `charts/marv/values.yaml` at v0.3.1.
