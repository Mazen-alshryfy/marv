# marv vs llm-d

llm-d is a Kubernetes-native distributed inference serving stack: an LLM-aware router (an endpoint picker, EPP) plus KV-cache management, prefill/decode disaggregation, flow control and autoscaling, all for running open models such as vLLM and SGLang on a GPU cluster. marv is a privacy-aware router in front of heterogeneous providers (local servers and cloud APIs). They mostly operate at different layers: llm-d schedules requests across replicas of one model on hardware you run; marv chooses which provider or model should answer at all. For large self-hosted GPU fleets llm-d is in a different league and marv has no equivalent; the two compose rather than compete.

> As of 2026-12-05; llm-d v1.1.0 (latest tag, commit 0682f61, 2026-12-04; `main` read at d394c72); marv v0.3.1.

Scope: the gateway, routing and scheduling layer only. llm-d's model-server images, KV offloading, wide expert parallelism, batch gateway and benchmarking tooling are mentioned only where they bear on routing. The Gateway API Inference Extension from the Envoy side is covered in [envoy.md](envoy.md); this page does not repeat it.

## What llm-d does that marv doesn't

- **Prefix/KV-cache-aware routing across replicas.** The EPP scores replicas with a `prefix-cache-scorer`, approximate by default, or "precise" using KV events from the model servers ([router configuration](https://github.com/llm-d/llm-d/blob/main/docs/architecture/router/configuration.md), [precise-prefix-cache-routing guide](https://github.com/llm-d/llm-d/tree/main/guides/precise-prefix-cache-routing)). Its README reports 3x output throughput and 2x faster TTFT versus round-robin on one Llama 3.1 70B setup (vendor-reported, not reproduced). marv's sticky sessions pin a conversation to one target for locality ([resilience.md](../resilience.md)); it has no view of any KV cache.
- **Load-aware scoring over a pool, plus predicted latency.** Filter, Score, Pick plugin pipeline using queue depth, KV utilization and an online-trained latency predictor for TTFT/TPOT-aware scheduling and admission ([scheduling.md](https://github.com/llm-d/llm-d/blob/main/docs/architecture/router/scheduling.md), [latency-predictor.md](https://github.com/llm-d/llm-d/blob/main/docs/architecture/router/latency-predictor.md)). marv polls llama.cpp slot occupancy and vLLM queue depth per configured provider and opens a breaker; it does not pick among replicas by score.
- **Prefill/decode disaggregation.** Separate prefill and decode instances, with the EPP and a routing sidecar coordinating, KV blocks moved over RDMA via NIXL ([disaggregation docs](https://github.com/llm-d/llm-d/blob/main/docs/architecture/disaggregation/README.md)). Also wide expert parallelism for large MoE models. marv: none.
- **LoRA/adapter awareness.** A `lora-affinity-scorer` prefers replicas with the adapter active or loadable; `InferenceModelRewrite` handles adapter rollouts ([scheduling.md](https://github.com/llm-d/llm-d/blob/main/docs/architecture/router/scheduling.md), [guides](https://github.com/llm-d/llm-d/blob/main/guides/README.md)). marv has no adapter concept.
- **Flow control with priority and fairness.** Per-tenant, per-priority in-memory queues at the router, saturation backpressure, and optional in-flight eviction of negative-priority work ([flow-control.md](https://github.com/llm-d/llm-d/blob/main/docs/architecture/router/flow-control.md)). Queues are not persisted. marv has no queueing; it spills over or fails.
- **Autoscaling integration.** EPP metrics (queue depth, saturation, token backlog, predicted latency) drive KEDA scaling of model-server replicas, including scale-to-zero ([autoscaling docs](https://github.com/llm-d/llm-d/blob/main/docs/architecture/autoscaling/README.md)). marv does not manage capacity.
- **Router HA.** EPP active-passive leader election via a Kubernetes Lease; the docs say switchover takes 10 to 30 seconds, with an optional fail-open to direct backend routing ([router operations](https://github.com/llm-d/llm-d/blob/main/docs/operations/components/router.md)). marv is a single replica.
- **Fleet operations.** Model-server orchestration (LeaderWorkerSet, DisaggregatedSet), blue-green and LoRA rollouts, fast model actuation, pod snapshots, a batch API, multimodal and omni serving, and an experimental stateful Responses API ([guides index](https://github.com/llm-d/llm-d/blob/main/guides/README.md)). None of this exists in marv.
- **Hardware breadth.** NVIDIA, AMD, Intel XPU, Google TPU, x86 CPU and several other vendors are listed as supported ([accelerators.md](https://github.com/llm-d/llm-d/blob/main/docs/getting-started/accelerators.md)); marv only talks HTTP to whatever serves the model.

## At a glance

| Feature | marv | llm-d | Notes/tier |
|---|---|---|---|
| Routing signals: load | Partial: llama.cpp slots, vLLM queue depth, own in-flight count, TTFT, per provider | Yes: queue depth, KV utilization, predicted latency across a pool | llm-d OSS; predicted-latency listed GA in v0.7 news, per-plugin stability unverified |
| Routing signals: KV/prefix cache | No (sticky sessions only) | Yes: approximate and precise (KV-event) prefix scoring | OSS |
| Routing signals: adapters | No | Yes: LoRA affinity scorer | OSS |
| Prefill/decode disaggregation | No | Yes | OSS; needs RDMA-class networking for best results |
| Fallbacks/retries | Yes: pre-first-byte fallbacks, breakers, key rotation ([resilience.md](../resilience.md)) | No router-level retry found; evicted or rejected callers own retry; fail-open on EPP loss | Retries would sit in the proxy; unverified per proxy |
| Flow control/priority | No | Yes: priority bands, fairness, eviction | OSS, feature-gated in EPP config |
| Autoscaling integration | No | Yes: KEDA on EPP metrics | OSS; needs KEDA |
| Multi-provider/cloud routing | Yes: local and cloud targets | No: replicas of self-hosted models only | llm-d does not route to cloud providers (none found in docs) |
| API translation | Yes: Chat, Responses, Messages, streaming, tools ([dialects.md](../dialects.md)) | No: OpenAI-compatible parsing only; no Anthropic translation found | Parser lists `/chat/completions`, `/completions`, `/responses`, `/embeddings`, `/conversations` |
| Endpoints | Chat, Responses, Messages, `count_tokens`, models, `systemone` | OpenAI-style set above; Batch API via batch gateway | OSS |
| Classifier routing | Yes: LLM classifier, virtual models ([virtual-models.md](../virtual-models.md)) | Partial: pool-level model-name routing via IPP; `llm-d-semantic-classifier` is an ecosystem component, features unverified | OSS |
| Capability pruning | Yes: vision, context window, fail-open ([capabilities.md](../capabilities.md)) | No: filters are health, SLO headroom, cache and adapter affinity | OSS |
| Auth/keys | Partial: static keys with `allowed_models`; GitHub SSO for dashboard | Not in the router; delegated to the proxy/gateway (Istio, agentgateway, etc.) | Unverified per proxy |
| Rate limits/budgets | No | No in the router; tenant fairness and priority instead; cost attribution via OpenCost | Not token or dollar budgets |
| Caching | No | No response cache found; KV/prefix caching is a different thing | OSS |
| Guardrails | No | Hook only: IPP can host guardrail/filter plugins; none shipped found | Unverified |
| Local-only/data-locality | Yes: fail-closed `:local-only` ([privacy.md](../privacy.md)) | N/A: all traffic stays in your cluster by construction; no policy engine | Different problem |
| Observability | Prometheus, OTLP traces, decision logs | Prometheus metrics, Grafana dashboards, OpenTelemetry tracing, alert rules | OSS |
| Admin UI | Read-only dashboard | None found; Grafana dashboards only | OSS |
| Control plane | In-memory drains and route overrides (REST, MCP) | Kubernetes CRDs (`InferencePool`, `InferenceObjective`, `InferenceModelRewrite`) | CRD-driven |
| HA | No | Active-passive EPP with leader election | OSS; 10 to 30 s switchover |
| State/storage | None; in-memory | In-memory queues; Kubernetes API for discovery; optional Postgres for the stateful Responses guide | OSS |
| Hardware/platform | Any host; one static binary | Kubernetes plus GPUs/accelerators by default; a no-Kubernetes path exists with gaps | See Licensing and limits |
| Config format | YAML at startup | `llm-d.ai/v1` EPP config YAML, Kubernetes manifests, Helm/Kustomize | v1 alpha deprecated |
| Config loading and validation | `${env.VAR}` expansion (unset fails startup), YAML anchors for route reuse, load-time validation incl. cycle and weight checks (`marv -validate`), no hot reload ([virtual-models.md](../virtual-models.md), [spec.md](../spec.md)) | Config read only at startup, restart to change; validates plugin graphs (e.g. DAG check for extractors) ([configuration.md](https://github.com/llm-d/llm-d/blob/main/docs/architecture/router/configuration.md)) | Both restart to apply; env interpolation and offline validate CLI in llm-d: none found |
| Session affinity | Yes, opt-in: `X-Marv-Session-ID`, `prompt_cache_key`, `metadata.session_id`, Claude Code `metadata.user_id`, then prefix hash; escalation `high_water_mark` or `reclassify_on_trigger` ([resilience.md](../resilience.md)) | Yes: `session-affinity-scorer` scores the endpoint that served earlier requests of the same session highest; `prefix-cache-affinity-filter` is a related stickiness filter ([scheduling.md](https://github.com/llm-d/llm-d/blob/main/docs/architecture/router/scheduling.md)) | llm-d pins to a replica of one model; marv pins to a model/target and can only move upward. How llm-d identifies a session: unverified |
| Circuit breaking | Yes: per-model and shared `gpu_pool` scopes, open/close hysteresis, single-canary half-open, queue depth as a demotion not a gate, token-normalized TTFT ([resilience.md](../resilience.md)) | Not a breaker model: unhealthy endpoints leave the candidate list on readiness changes ([inferencepool.md](https://github.com/llm-d/llm-d/blob/main/docs/architecture/router/inferencepool.md)); saturation is handled by filters, scorers and flow control | No breaker plugin found; plugin-level detail unverified |
| Cancellation and deadlines | Yes: client disconnect cancels the upstream call so slots free at once; pre-first-byte fallback boundary; first-token deadline scaled by input size ([routing.md](../routing.md)) | Model servers free in-flight work on disconnect (vLLM/SGLang abort); llm-d extends this across prefill/decode via NIXL notify; a client leaving while queued is rejected `rejected-context-cancelled` ([vllm.md](https://github.com/llm-d/llm-d/blob/main/docs/operations/disaggregation/vllm.md), [epp-http-headers.md](https://github.com/llm-d/llm-d/blob/main/docs/api-reference/epp-http-headers.md)) | llm-d router-level TTFT deadline or pre-first-byte fallback: none found |
| Health checking | Zero-cost: reachability, model listing and engine endpoints (`/slots`, `/metrics`), never a synthetic completion; plus passive signals from live traffic ([local-providers.md](../local-providers.md)) | Pod readiness and scraped model-server metrics drive membership and scoring ([inferencepool.md](https://github.com/llm-d/llm-d/blob/main/docs/architecture/router/inferencepool.md)); the smoke-test script uses `GET /v1/models` for readiness | llm-d probes spend no tokens as far as I read; not exhaustively checked |
| Token-usage metrics | `marv_tokens_total` from upstream-reported usage only, never estimated; `marv_token_usage_missing_total` counts gaps ([observability.md](../observability.md)) | `llm_d_epp_request_input_tokens`, `_output_tokens`, `_cached_tokens` and `llm_d_epp_inflight_tokens` per model, flow and priority ([router-metrics.md](https://github.com/llm-d/llm-d/blob/main/docs/operations/observability/router-metrics.md)) | Whether llm-d counts are upstream-reported or estimated: unverified |
| Model aliasing / exposure | Ordered glob aliases per provider, glob passthrough, `model:free`-style tier variants ([cloud-providers.md](../cloud-providers.md)) | `InferenceModelRewrite` rule-based model-name rewrite, plus a per-request `x-llm-d-model-name-rewrite` header ([epp-http-headers.md](https://github.com/llm-d/llm-d/blob/main/docs/api-reference/epp-http-headers.md)) | Rewrite targets models in one pool, not providers; aliases and tier variants: none found |
| Capability knowledge | Discovery from upstream metadata, offline embedded table, per-model overrides, per-value provenance in errors, decision logs and dashboard; fail-open ([capabilities.md](../capabilities.md)) | Not applicable: different layer; models are whatever you deploy, and the router filters on health, load and affinity, not declared capabilities | None found |
| Thinking/request-form translation | Yes: nearest-level `thinking_levels` mapping, `thinking_form`, `sampling_params`, `output_limit_field`, recorded as `thinking_mapping` ([dialects.md](../dialects.md)) | Not applicable: no cross-dialect translation, so no field remapping found | N/A |
| Responses API | Passthrough, translation to Chat/Messages, and state pinning of `previous_response_id`/`conversation` follow-ups to the target and provider key that created it; no retrieve/cancel ([responses-api.md](../responses-api.md)) | Parser accepts `/responses` and `/conversations`; an experimental stateful Responses guide uses optional Postgres ([guides index](https://github.com/llm-d/llm-d/blob/main/guides/README.md)) | llm-d's state design and routing of follow-ups: unverified; marv's state is in-process and lost on restart |
| `GET /v1/models` | One superset for OpenAI, Anthropic and TypeSafe SDKs: health status, `marv_*` fields, `<id>:local-only` entries, Anthropic-style paging, key-filtered ([model-list.md](../model-list.md)) | Serves `GET /v1/models` (used by the smoke-test and benchmark docs as the served model name) | Whether it aggregates, pages or annotates health: unverified |
| Unknown-model handling and attribution | `routing.catch_all` for unknown names only (never hijacks known models), `response_model_mode`, `X-Marv-Model`/`X-Marv-Route`/`X-Marv-Request-ID` ([routing.md](../routing.md)) | `x-llm-d-request-dropped-reason` on router-rejected requests (`rejected-saturated`, `evicted`, ...); no served-model or route header found ([epp-http-headers.md](https://github.com/llm-d/llm-d/blob/main/docs/api-reference/epp-http-headers.md)) | llm-d headers explain drops, not routing choices |
| Native multi-dialect providers and `count_tokens` | `endpoint.dialects`, `dialect_base_urls`, `dialect_auth`; `dialect` CEL variable; `count_tokens` with upstream passthrough and local-estimate fallback ([dialects.md](../dialects.md)) | Not applicable: OpenAI-shaped only; a gRPC tokenize/render API exists in the EPP but it is not Anthropic `count_tokens` ([epp-grpc-apis.md](https://github.com/llm-d/llm-d/blob/main/docs/api-reference/epp-grpc-apis.md)) | Different layer |

## Where marv differs

- **Multi-provider and hybrid routing.** marv picks between local servers and cloud APIs per request; llm-d's scheduling domain is replicas of models you host ([README](https://github.com/llm-d/llm-d/blob/main/README.md)). I found no cloud-provider backend in the docs I read.
- **Dialect translation.** marv translates among OpenAI Chat, Responses and Anthropic Messages ([dialects.md](../dialects.md)) so Claude Code and OpenAI clients can reach the same targets. llm-d's EPP parser is OpenAI-shaped.
- **Privacy enforcement.** `:local-only` and `force_local_only` prune non-local targets and add a hard transport guard that fails closed ([privacy.md](../privacy.md)). llm-d has no equivalent; it assumes everything is already in your cluster.
- **Virtual models and classifier routing**, with capability and health pruning before classification ([virtual-models.md](../virtual-models.md)).
- **Runs without Kubernetes or GPUs.** A single Go binary on a laptop or one box. llm-d does have a no-Kubernetes path (Envoy, EPP and a YAML endpoints file), but it targets vLLM on NVIDIA GPUs in its guide and drops `InferenceObjective` flow control and `InferenceModelRewrite` ([no-kubernetes-deployment.md](https://github.com/llm-d/llm-d/blob/main/docs/infrastructure/no-kubernetes-deployment.md)).
- **Capability and dialect awareness.** marv decides per request whether a target can take it (vision, context window, structured outputs), shows where each fact came from, and reshapes thinking levels, sampling parameters and output-limit fields when translating between dialects ([capabilities.md](../capabilities.md), [dialects.md](../dialects.md)). llm-d routes among identical replicas, so neither question arises.
- **Cheap, client-visible gateway behavior.** A client disconnect cancels the upstream call so a GPU slot frees at once, health checks never spend tokens, and responses carry `X-Marv-Model`/`X-Marv-Route` so a client can see what answered. llm-d's models free work on disconnect too, so the difference is who does it, not the outcome.
- **Complementary placement.** marv can treat an llm-d gateway as one OpenAI-compatible provider, with `gpu_pool`-style breakers around it. marv's own slot/queue polling would add little in front of an llm-d pool, which already does that better; whether marv's vLLM queue polling works through an llm-d gateway (it would not see per-replica metrics) is unverified.

## Licensing and limits

- **License.** Apache-2.0 (`LICENSE` in the repo; README states it). marv is also Apache-2.0 with no tiers. No paid feature tier exists in the llm-d repository that I found.
- **Governance and backing.** CNCF Sandbox project (accepted March 2026 per the README and a CNCF blog link, not fetched), founded by Red Hat, Google Cloud, IBM Research, CoreWeave and NVIDIA. `MAINTAINERS.md` lists project leads from Google, IBM and Red Hat. Sandbox is the CNCF's earliest stage; it implies no maturity guarantee.
- **Stated maturity.** The README says v1.0 (October 2026) graduates the configuration API to `v1` and calls the stack production-validated on NVIDIA, AMD, Intel GPUs and Google TPUs via vLLM and SGLang. The same docs mark several pieces experimental (predicted-latency "experimental" in the README, P2P KV sharing, the stateful Responses guide), and the router config doc describes feature gates for experimental features and a deprecating `v1alpha1`. Performance numbers in the README are vendor- or partner-reported; I did not reproduce them.
- **Component stability.** `COMPONENTS.md` splits core from ecosystem components; incubation work lives in a separate org with no stability promise. The EPP itself now lives in `llm-d/llm-d-router`, which I did not clone, so plugin-level stability is unverified.
- **Vendor distributions (not llm-d itself).** Red Hat ships llm-d in Red Hat AI on OpenShift, and Google integrates it into GKE (both per the README; vendor pages not fetched). What those packages gate, or add as paid support, is unverified.
- **Backend dependency.** Value depends on model servers (vLLM, SGLang) exposing metrics and KV events; those have their own licenses and release cadence.
- **marv limits.** No KV-aware routing, no disaggregation, no adapter awareness, no flow control, no autoscaling, single replica ([spec.md](../spec.md)).

## Operating footprint

| | marv | llm-d |
|---|---|---|
| Language/runtime | Go, static binary, distroless image | Go EPP, plus a proxy (Istio, Envoy, agentgateway and others), model servers (vLLM/SGLang) and sidecars |
| Required services | None | Kubernetes (reference path), a Gateway API or standalone proxy, an accelerator fleet; KEDA for autoscaling; Prometheus/Grafana for the documented observability |
| HA story | None: single replica, in-memory state | EPP leader election; queued requests lost on crash; 10 to 30 s switchover |
| Config model | `version: 2` YAML, validated at startup, restart to apply | EPP plugin config YAML plus CRDs and Helm/Kustomize guides |
| Admin surface | Loopback listener: metrics, control plane, read-only dashboard | `kubectl`, Grafana, CRDs |
| Startup time / image size | Not documented | Not documented here; model loading dominates, the project has a startup guide |

## Choose llm-d if…

- You run vLLM or SGLang on many GPU replicas and care about TTFT, throughput and cost per token.
- You need prefix/KV-cache-aware routing, prefill/decode disaggregation, LoRA-aware placement or wide expert parallelism.
- You have multiple tenants with priorities and need queueing, fairness and SLO-aware admission at the router.
- You want autoscaling driven by inference signals, on Kubernetes (or a vendor distribution of it).
- You are comfortable operating a CNCF Sandbox project at v1.x with several experimental components.

## Choose marv if…

- Your models are a mix of a few local servers and cloud APIs, and you want one front door.
- Keeping prompts local is a hard rule enforced fail-closed per request or key.
- You need dialect translation (Claude Code, OpenAI-compatible clients) and classifier-based model-tier selection.
- You want one binary on one machine with no Kubernetes, accepting no HA, budgets, rate limits, caching or guardrails.
- You may use both: marv in front for privacy and provider choice, with an llm-d pool as the self-hosted target.

## Sources

Accessed 2026-12-05. Read from a shallow clone of https://github.com/llm-d/llm-d (`main` at d394c72; `v1.1.0` tag resolves to 0682f61, 2026-12-04). Vendor, CNCF, llm-d.ai and blog sites were not fetched, so claims citing them are as stated in the repo README only. The `llm-d-router` repo was not cloned.

- https://github.com/llm-d/llm-d: `README.md`, `LICENSE`, `COMPONENTS.md`, `PROJECT.md`, `MAINTAINERS.md`, `docs/architecture/router/*.md`, `docs/architecture/disaggregation/README.md`, `docs/architecture/autoscaling/README.md`, `docs/operations/components/router.md`, `docs/infrastructure/no-kubernetes-deployment.md`, `docs/getting-started/accelerators.md`, `guides/README.md`, `guides/flow-control/README.md`, `guides/multi-model-routing/README.md`.
- Also read for this extension: `docs/api-reference/epp-http-headers.md`, `docs/api-reference/epp-grpc-apis.md`, `docs/operations/disaggregation/vllm.md` and `sglang.md` (request cancellation), `docs/operations/observability/router-metrics.md`, `docs/architecture/router/inferencepool.md`, `docs/architecture/router/configuration.md` (config read only at startup), `docs/operations/validation/smoke-test/README.md`, `docs/operations/integrations/litellm.md` (llm-d fronted by LiteLLM alongside external provider APIs).
- marv: `docs/*.md`, `README.md`, `docs/research/market-survey.md`, `docs/comparisons/envoy.md` at v0.3.1.

Unverified: how llm-d identifies a session for `session-affinity-scorer`; any circuit-breaker, router TTFT deadline or pre-first-byte fallback in the EPP or proxies; whether llm-d's token metrics are upstream-reported or estimated; llm-d's `/v1/models` aggregation, paging and health annotation; routing of Responses follow-ups in the stateful Responses guide; each plugin's stability tier; the semantic-classifier component's capabilities; router-level retries; guardrails or auth in the proxies llm-d recommends; what Red Hat AI and GKE packaging gate; CNCF acceptance date; benchmark numbers; marv's queue polling through an llm-d gateway; LICENSE of the `llm-d-router` repo.
