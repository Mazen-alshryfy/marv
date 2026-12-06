# marv vs TensorZero

TensorZero is an open-source, Rust-based LLMOps stack: a gateway with a unified inference API, plus an observability store, a UI, evaluations, optimization (fine-tuning, prompt and inference-time optimization) and experimentation (static and adaptive A/B tests). The repository is Apache 2.0 with no per-directory license carve-outs that I found; the project says the platform is 100% self-hosted and open source, and the only paid product I found is TensorZero Autopilot, an optional automated-engineer service in private beta. Honest verdict: TensorZero is the stronger gateway on provider breadth, embeddings and batch, caching, rate limits with cost accounting, API-key auth, shared state for multiple replicas and experimentation-driven routing, and it is far more than a gateway; marv is a narrower single-replica router whose only real edge is privacy-first, classifier-driven local/cloud routing with fail-closed local-only enforcement.

> As of 2026-12-05; TensorZero 2026.6.0 (latest tag in the clone, workspace `version = "2026.6.0"`, `main` commit 62eb8f6 dated 2026-06-04); marv v0.3.1.

Scope: gateway features only. TensorZero's observability store, evaluations, optimization (SFT, GEPA, DICL) and Autopilot are out of scope except where they change gateway behavior (experimentation-driven variant selection is covered below).

## What TensorZero does that marv doesn't

- **Broader provider coverage, including cloud-native ones.** Anthropic, AWS Bedrock, AWS SageMaker, Azure, DeepSeek, Fireworks, GCP Vertex (Anthropic and Gemini), Google AI Studio, Groq, Hyperbolic, Mistral, OpenAI, OpenRouter, SGLang, TGI, Together, vLLM, xAI, plus any OpenAI-compatible API such as Ollama *(OSS)* ([provider table](https://github.com/tensorzero/tensorzero/blob/main/docs/integrations/model-providers/index.mdx)). marv reaches a provider only if it speaks one of its four dialects ([dialects.md](../dialects.md)); it has no Bedrock, Vertex or Gemini adapters. That is roughly 20 first-class providers, far fewer than LiteLLM or Bifrost claim.
- **Embeddings and batch inference.** `POST /openai/v1/embeddings`, a native `/batch_inference` API and a `/feedback` API *(OSS; batch needs a database)* (`crates/gateway/src/routes/external.rs`, `crates/tensorzero-core/src/endpoints/openai_compatible/mod.rs`). marv serves only chat completions, responses, messages, count_tokens, models and systemone.
- **Experimentation as a routing mechanism.** Per function, the gateway samples among variants (prompt plus model plus parameters) uniformly, by weight, or adaptively with a bandit-style algorithm that optimizes a metric and converges on a winner; variants stay sticky within an "episode"; candidate and fallback variant lists are explicit *(static: OSS, no database needed for the sampling itself; adaptive: OSS but requires Postgres)* ([run-adaptive-ab-tests](https://github.com/tensorzero/tensorzero/blob/main/docs/experimentation/run-adaptive-ab-tests.mdx), [retries-fallbacks](https://github.com/tensorzero/tensorzero/blob/main/docs/gateway/guides/retries-fallbacks.mdx)). marv has no metric feedback loop or A/B testing; its weighted fallbacks are not an experiment.
- **Rate limits, usage and cost accounting.** Rules on model inferences, tokens or dollars per second/minute/hour/day/week/month, scoped globally, by user-defined tag (`tensorzero::each`/`total`) or by API-key public ID, with priorities; state is shared across gateway instances *(OSS; needs Valkey or Postgres)*. Cost is computed from per-provider `cost` config and reported per inference, and cost-based rate limits act as a crude budget ([enforce-custom-rate-limits](https://github.com/tensorzero/tensorzero/blob/main/docs/operations/enforce-custom-rate-limits.mdx), [track-usage-and-cost](https://github.com/tensorzero/tensorzero/blob/main/docs/operations/track-usage-and-cost.mdx)). Limits reset when a rule is modified, and cost tracking is unavailable for shorthand models. marv has no spend, cost, budget or rate-limit concept.
- **Gateway API keys.** `sk-t0-...` keys created in the UI or with `--create-api-key`, with `auth.enabled = true` requiring them on every endpoint except `/status` and `/health` *(OSS; needs Postgres)* ([set-up-auth](https://github.com/tensorzero/tensorzero/blob/main/docs/operations/set-up-auth-for-tensorzero.mdx)). Auth for the UI itself is documented as not yet available; the docs recommend Nginx, OAuth2 Proxy or Tailscale in front. I found no teams, RBAC, SSO or per-key model allowlists; marv's static keys do have `allowed_models` and `force_local_only`, and marv's dashboard has GitHub OAuth.
- **Response caching.** Modes `on`, `off`, `write_only`, `read_only` with `max_age_s`; cached per model request, for chat and single embeddings *(OSS; stored in ClickHouse, or Valkey when Postgres is the primary store)* ([inference-caching](https://github.com/tensorzero/tensorzero/blob/main/docs/gateway/guides/inference-caching.mdx)). It is exact-match, not semantic. marv has no response cache.
- **Retries, timeouts and layered fallbacks.** Provider routing lists per model, per-variant retries with truncated exponential backoff and jitter, variant fallbacks, and granular timeouts including TTFT and total-stream timeouts, at provider, model and variant scope *(OSS)*. marv has pre-first-byte fallbacks, circuit breakers and key rotation, but no per-request exponential-backoff retry policy that I verified.
- **Multi-replica operation with shared state.** Rate limits, auth keys, adaptive experiment state and the inference store live in Postgres, Valkey and/or ClickHouse, so several stateless gateways can share them; ClickHouse supports replicated clusters *(OSS; you operate the databases)*. A Helm chart is provided as a reference example. marv is a single replica with all state in memory.
- **Gateway relay.** An edge gateway can forward through a central relay gateway that holds credentials, auth and rate limits *(OSS)* ([centralize-auth-rate-limits-and-more](https://github.com/tensorzero/tensorzero/blob/main/docs/operations/centralize-auth-rate-limits-and-more.mdx)).
- **Typed functions, templates and schemas.** Prompt templates (MiniJinja), JSON output schemas, tool configuration and inference-time strategies (best-of-N, mixture-of-N, dynamic in-context learning) are gateway-side features *(OSS)*. marv forwards client payloads and does not own prompts.
- **A read/write product UI and large public data model.** The UI (`tensorzero/ui`) browses inferences, runs a playground, creates API keys, and (with a writable config mount) applies Autopilot-proposed config changes *(UI OSS; Autopilot paid/beta)*. marv's dashboard is read-only.
- **Per-provider timeouts including TTFT, and unified inference parameters.** `timeouts.streaming.ttft_ms` and total-stream limits can be set per provider, model or variant, and `reasoning_effort`, `thinking_budget_tokens`, `verbosity` and `service_tier` are first-class variant parameters *(OSS)* ([retries-fallbacks](https://github.com/tensorzero/tensorzero/blob/main/docs/gateway/guides/retries-fallbacks.mdx), [inference API](https://github.com/tensorzero/tensorzero/blob/main/docs/gateway/api-reference/inference.mdx)). marv's deadline is a single first-token limit; its thinking-level mapping is across dialects rather than per-variant configuration.
- **Maturity and scale claims.** Self-reported sub-millisecond p99 overhead at 10k+ QPS in its own benchmarks (unverified by me) and "used by companies ranging from frontier AI startups to the Fortune 10" (marketing claim, unverified).

## At a glance

| Feature | marv | TensorZero | TensorZero tier |
|---|---|---|---|
| Provider breadth | Partial: OpenAI, Anthropic, TypeSafe dialects; local llama.cpp/vLLM/Ollama | Yes: ~20 named providers plus any OpenAI-compatible | OSS |
| Endpoints beyond chat | No: chat, responses, messages, count_tokens, models, systemone | Partial: OpenAI chat completions and embeddings, native `/inference`, batch, feedback; no inbound Anthropic `/v1/messages` found | OSS (batch needs a DB) |
| Routing / variant selection | CEL rules, virtual models, weighted fallbacks | Yes: per-function variant sampling (uniform, weighted, adaptive) | OSS; adaptive needs Postgres |
| Fallbacks / retries | Yes: pre-first-byte fallbacks, breakers, key rotation | Yes: provider routing, variant retries with backoff, variant fallbacks, timeouts; no circuit breaker found | OSS |
| Load balancing | Partial: weighted fallbacks, load-aware spillover for local servers | Partial: only via equal-probability variants; docs say no dedicated strategy yet | OSS |
| LLM-classifier routing | Yes: classifier with classes | No: not found (selection is sampling by metric or weight, not by request content) | n/a |
| Capability-aware pruning | Yes, fail-open ([capabilities.md](../capabilities.md)) | Not found | n/a |
| Experimentation / A-B | No | Yes: static and adaptive | OSS; adaptive needs Postgres |
| Budgets | No | Partial: cost-based rate limits and cost tracking, no hard per-key budgets found | OSS (Valkey or Postgres) |
| Rate limits | No | Yes: inferences, tokens, cost, by tag or API key | OSS (Valkey or Postgres) |
| Keys / teams / RBAC / SSO | Partial: static keys with `allowed_models`; GitHub SSO for dashboard | Partial: API keys only; no teams, RBAC or SSO found; no UI auth | OSS (Postgres) |
| Caching | No | Yes: exact-match, per model request | OSS (ClickHouse or Valkey) |
| Guardrails / PII | No | No: docs say no built-in guardrails | n/a |
| Local-only / data-locality enforcement | Yes: fail-closed `:local-only`, `force_local_only` ([privacy.md](../privacy.md)) | No equivalent found (self-hosting only; routing is not privacy-aware) | n/a |
| API translation | Yes: chat, responses, messages, streaming, tools, vision, thinking | Partial: OpenAI-compatible inbound and native API outbound to many providers | OSS |
| Observability / metrics / tracing | Yes: Prometheus, OTLP, structured decision logs | Yes: Prometheus `/metrics`, OTLP export, plus built-in inference/feedback store and UI | OSS; store needs ClickHouse or Postgres |
| Admin UI | Partial: read-only, GitHub OAuth | Yes: observability, playground, API keys, evals | OSS (UI has no auth of its own) |
| Control plane / API | Partial: in-memory drains and route overrides, REST and MCP | Partial: APIs for datasets, inferences, optimization, evaluations; config remains a file | OSS |
| HA / multi-replica | No: single replica | Yes, with shared databases | OSS |
| State / storage | None; in-memory | Optional: ClickHouse or Postgres (observability), Postgres (auth, adaptive experiments), Valkey (rate limits, cache) | OSS |
| Config format | YAML, restart to change | TOML (glob-able multiple files), applied at startup; stored-config crates exist but I did not verify their role | OSS |
| Model aliasing / `GET /v1/models` | Yes: ordered glob aliases, `model:free` tier variants, one models list for OpenAI, Anthropic and TypeSafe SDKs with health and `marv_*` fields, synthesized `:local-only` entries ([cloud-providers.md](../cloud-providers.md), [model-list.md](../model-list.md)) | Partial: named models with provider routing and `provider::model` shorthand; no `/v1/models` route found (only chat completions and embeddings under `/openai/v1`) | OSS |
| Capability knowledge and request-form translation | Yes: discovered, embedded and overridden capabilities with per-value provenance; `thinking_levels` nearest-level mapping, `thinking_form`, `sampling_params`, `output_limit_field` ([capabilities.md](../capabilities.md)) | Partial: unified per-variant parameters (`reasoning_effort`, `thinking_budget_tokens`, `verbosity`, `service_tier`) mapped by each provider adapter; no capability table or provenance found (unverified) | OSS |
| OpenAI Responses API | Yes: passthrough, translation to chat/messages, `previous_response_id`/`conversation` pinned to the creating target and key ([responses-api.md](../responses-api.md)) | Partial: calls OpenAI's Responses API upstream with built-in tools and reasoning; no inbound `/v1/responses` route found, no state pinning found | OSS |
| `count_tokens` | Yes: upstream passthrough with local-estimate fallback ([dialects.md](../dialects.md)) | None found (no route) | n/a |
| Unknown-model catch-all, response headers | Yes: `routing.catch_all` (never for known models), `response_model_mode`, `X-Marv-Model`/`-Route`/`-Request-ID` ([routing.md](../routing.md)) | None found; the response carries inference and episode IDs in the body (unverified for headers) | n/a |
| Streaming deadlines and cancellation | Yes: first-token deadline, pre-first-byte fallback boundary, client disconnect cancelled upstream ([resilience.md](../resilience.md)) | Partial: `timeouts.streaming.ttft_ms` and `total_ms` per provider, model or variant; upstream cancellation on disconnect not verified | OSS |
| Circuit-breaker detail | Yes: `gpu_pool` scope, hysteresis, single-canary half-open, queue depth as preference, token-normalized TTFT | None found (no breaker logic in the clone) | n/a |
| Health checking | Yes: zero-token provider-native probes plus passive signals, no synthetic completions ([local-providers.md](../local-providers.md)) | Partial: gateway `/health` and `/status` only; no per-provider active probes found (unverified) | OSS |
| Token and usage metrics | Yes: `marv_tokens_total` from upstream-reported usage, never estimated ([observability.md](../observability.md)) | Yes: usage stored per inference, with cost; Prometheus documents only `tensorzero_inferences_total`, `tensorzero_requests_total` and an overhead histogram | OSS (store needs a DB) |
| Multi-dialect providers and CEL `dialect` | Yes: `endpoint.dialects`, `dialect_base_urls`, `dialect_auth`, virtual-model dialect narrowing ([dialects.md](../dialects.md)) | No equivalent found; one provider type per provider entry | n/a |
| Sticky sessions and escalation | Yes: session ID hierarchy (`X-Marv-Session-ID`, `prompt_cache_key`, `metadata.session_id`, Claude Code `user_id`), `high_water_mark` or `reclassify_on_trigger` ([resilience.md](../resilience.md)) | Partial: variants sticky per `episode_id`, supplied by the client; no escalation policy | OSS |
| Config validation and interpolation | Yes: `${env.VAR}` fail-on-unset, YAML anchors, cycle and weight checks, `marv -validate`, no hot reload | Partial: `env::VAR` only for credential fields, TOML globs; startup validation and general interpolation not verified | OSS |

## Where marv differs

- **Privacy enforcement is the design center.** `:local-only` and `force_local_only` prune non-local targets and add a transport guard that fails closed ([privacy.md](../privacy.md)). TensorZero is self-hosted and keeps data in your database, but I found no request-level mechanism that refuses to send a given request to a cloud provider.
- **Content-based routing.** marv routes by request content with CEL rules and an LLM classifier, after pruning by capability and health ([virtual-models.md](../virtual-models.md), [routing.md](../routing.md)). TensorZero selects variants per function by sampling, tuned toward a feedback metric; it expects the application to say which function it is calling.
- **Anthropic-native clients.** marv serves `/v1/messages` and `/v1/messages/count_tokens`, so Claude Code and Anthropic SDK clients work unchanged. TensorZero's inbound compatibility layer I found is OpenAI-only (`/openai/v1/...`).
- **Local-server awareness.** Circuit breakers read llama.cpp slot occupancy and vLLM/Ollama queue depth and can be shared across a `gpu_pool` ([resilience.md](../resilience.md)).
- **No databases.** One Go binary, no Postgres, ClickHouse or Valkey, offline `-validate` in CI.
- **Wire fidelity.** Same-dialect requests are passed through with only `model` and auth rewritten ([dialects.md](../dialects.md)); TensorZero normalizes requests into its own data model.
- **Request-aware model surface.** marv serves one `GET /v1/models` list to OpenAI, Anthropic and TypeSafe SDKs, with health annotations, `:local-only` variants and key filtering, and keeps Responses API follow-ups on the target that holds the state ([model-list.md](../model-list.md), [responses-api.md](../responses-api.md)). I found no models route or Responses state handling in TensorZero.
- **Capability provenance and no-token health checks.** Capability values record where they came from (table, provider default, discovery, model config) and appear in errors and decision logs; health probes never spend tokens ([capabilities.md](../capabilities.md), [local-providers.md](../local-providers.md)). I found no TensorZero counterpart, though absence is not proven.
- **Drop-in model names.** marv exposes ordinary model names and virtual models; TensorZero clients typically use `tensorzero::function_name::...` or `tensorzero::model_name::...` identifiers.

## Licensing and limits

- **Repository: Apache 2.0.** `LICENSE` at the repo root is Apache 2.0; the Cargo workspace sets `license = "Apache-2.0"`. I found no other `LICENSE*` files and no per-directory carve-outs in the clone ([LICENSE](https://github.com/tensorzero/tensorzero/blob/main/LICENSE)). A CLA exists (`CLA.md`).
- **Gateway features are not license-gated.** Everything listed above (rate limits, auth, caching, adaptive experiments, UI) is in the open-source repo. The FAQ says TensorZero is "100% self-hosted and open-source".
- **Paid / hosted:** TensorZero Autopilot (automated AI engineer) is described as a complementary paid product, currently private beta, requiring the gateway, UI and Postgres plus an API key from autopilot.tensorzero.com; terms and pricing unverified. The FAQ says a managed service may launch "one day"; I found no hosted gateway today. Gateway behavior does not depend on Autopilot.
- **Storage dependencies:** auth keys and adaptive experiments need Postgres (with `pg_cron`, `pg_trgm`, `pgvector` extensions; a `tensorzero/postgres` image bundles them). The docs suggest ClickHouse over Postgres above roughly 100 inferences per second for the observability store, and Valkey over Postgres above roughly 100 QPS for rate limiting. Without a database the gateway still routes, falls back and retries.
- **Limits worth knowing:** token rate limits require `max_tokens` on requests; cost limits use a default estimate ($1.00) until the provider reports real cost; rate-limit windows are fixed and non-sliding; no UI auth.
- **marv:** Apache 2.0, no license tiers in the repository, no hosted offering.

## Operating footprint

| | marv | TensorZero |
|---|---|---|
| Language/runtime | Go, static binary, distroless image | Rust gateway; React UI (separate `tensorzero/ui` container); Python and Node clients |
| Required services | None | None for the bare gateway; ClickHouse or Postgres for observability, Postgres for auth and adaptive experiments, Valkey optional for rate limits and cache |
| HA story | None: `replicaCount: 1`, in-memory sessions, drains and Responses-API state lost on restart ([spec.md](../spec.md)) | Stateless gateways over shared databases; reference Helm chart; you run the databases |
| Config model | `version: 2` YAML, `${env.VAR}` expansion, validated at startup, restart to apply | TOML via `--config-file` (glob patterns allowed), plus API keys and rate-limit state in databases; hot reload unverified |
| Admin surface | Separate loopback listener: `/metrics`, `/healthz`, control plane, read-only dashboard | Gateway `/metrics`, `/status`, `/health`; separate UI on port 4000 |
| Footprint / performance | Not documented | Project-reported <1ms p99 overhead at 10k+ QPS (self-reported, not reproduced) |

## Choose TensorZero if…

- You want a gateway that is also your observability, evaluation and optimization loop, and you will actually run experiments on prompts and models.
- You need embeddings, batch inference, caching, tag- or key-scoped rate limits, or cost accounting.
- You use Bedrock, Vertex, Gemini, Azure, SageMaker or other providers marv has no adapter for.
- You need several gateway replicas sharing limits and keys, and can run Postgres, ClickHouse or Valkey.
- You want everything under Apache 2.0 with no enterprise tier to hit.

## Choose marv if…

- Keeping prompts on your own network is a hard requirement and you want it enforced fail-closed per request or per key.
- Your clients are Claude Code, Anthropic SDK or OpenAI-compatible tools and you need `/v1/messages` and `/v1/responses` served natively.
- You want request-content routing (CEL rules, an LLM classifier) across local llama.cpp/vLLM/Ollama servers and a few cloud APIs, with capability and health pruning.
- You want one small binary with no databases and accept one replica, static YAML keys, no spend accounting, no caching and no guardrails.
- You will pair it with something else, or accept doing without, for budgets, rate limits and teams.

## Sources

Accessed 2026-12-05. I read a shallow clone of `https://github.com/tensorzero/tensorzero` (commit 62eb8f6, 2026-06-04, tag 2026.6.0); I did not attempt `tensorzero.com` or its docs site, so all TensorZero documentation claims come from the `docs/*.mdx` source in that repository, not the rendered site. `gh release list` was blocked (GitHub GraphQL unavailable), so "latest stable" means the latest tag in the clone; its release date is unverified. Runtime behavior was not tested.

- https://github.com/tensorzero/tensorzero — `README.md` (feature list, FAQ on cost and Autopilot), `LICENSE` (Apache 2.0), `crates/Cargo.toml` (version, license), `CLA.md`.
- `docs/integrations/model-providers/index.mdx` — provider/feature matrix.
- `docs/gateway/guides/retries-fallbacks.mdx` — provider routing, retries, variant fallbacks, load-balancing note, timeouts.
- `docs/experimentation/run-static-ab-tests.mdx`, `run-adaptive-ab-tests.mdx` — variant sampling; adaptive requires Postgres.
- `docs/operations/enforce-custom-rate-limits.mdx`, `track-usage-and-cost.mdx`, `set-up-auth-for-tensorzero.mdx`, `centralize-auth-rate-limits-and-more.mdx`, `export-prometheus-metrics.mdx`.
- `docs/gateway/guides/inference-caching.mdx` — cache modes and backends.
- `docs/deployment/{tensorzero-gateway,tensorzero-ui,postgres,clickhouse,valkey-redis,tensorzero-autopilot}.mdx`; `docs/gateway/configuration-reference.mdx` (TOML sections, Postgres/ClickHouse requirements).
- `docs/comparison/{litellm,portkey,kong}.mdx` — the project's own statements that it has no built-in guardrails.
- `docs/faq.mdx` — monetization statement.
- `docs/gateway/call-the-openai-responses-api.mdx`, `docs/gateway/api-reference/inference.mdx` (variant parameters, `episode_id`), `docs/operations/export-prometheus-metrics.mdx` (three documented metrics), `docs/gateway/configuration-reference.mdx` (`env::` credential locations).
- `crates/gateway/src/routes/external.rs`, `crates/tensorzero-core/src/endpoints/openai_compatible/mod.rs` — route list (no inbound `/v1/messages` or `/v1/responses`; `grep` for circuit-breaker/cooldown logic found nothing relevant).
- marv: `docs/*.md`, `charts/marv/values.yaml` at v0.3.1; structure and tone follow [litellm.md](litellm.md) and the other sibling pages.

Newer tags: `git ls-remote --tags` on 2026-12-05 still shows 2026.6.0 as the newest tag, so the version note is current.

Unverified: inbound Responses API support (docs describe calling OpenAI's Responses API through TensorZero's own format; no `/v1/responses` route found), whether config can be hot-reloaded, the role of the `tensorzero-stored-config` crate, benchmark and customer claims, Autopilot pricing, existence of any teams/RBAC/SSO, and the absence of any privacy/locality enforcement (not found, not proven absent). Also unverified: capability tables or provenance, `/v1/models`-style listing, `count_tokens`, response headers, client-disconnect cancellation, per-provider active health probes, startup config validation and general env interpolation, token metrics in Prometheus beyond the three documented, multi-dialect provider entries, and any escalation policy for sticky variants (all "not found" in docs and route code, not proven absent).
