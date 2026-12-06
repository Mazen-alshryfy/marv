# Comparisons with other gateways

How marv stacks up against other self-hostable AI/LLM gateways, **gateway features only**. These pages lead with what the other product does that marv does not, and say which of those features are open source and which sit behind a paid license, a hosted control plane or a database requirement.

They were researched from public sources on 2026-12-05. Each page lists its sources and marks anything it could not confirm as *unverified*; several vendor sites were unreachable from the research environment, so read the "Sources" section before relying on a specific claim, and check the product's current docs before deciding.

| Product | License of the core | Short version |
|---|---|---|
| [LiteLLM](litellm.md) | MIT; `enterprise/` code needs a paid license | Far broader: about 170 providers, budgets, rate limits, caching, guardrails, HA, a read/write UI. Needs Postgres for keys, spend and the UI. |
| [Bifrost](bifrost.md) | Apache-2.0; Enterprise edition is closed | Broader: more endpoints, budgets, rate limits, semantic cache, MCP gateway. Clustering/HA, guardrails, RBAC/SSO are Enterprise. |
| [Portkey](portkey.md) | MIT gateway; hosted control plane and paid tiers | Broader, but budgets, rate limits, semantic cache, logs and RBAC need the hosted control plane or paid plans. "Self-hosted" is a hybrid that calls out to Portkey. |
| [Envoy AI Gateway](envoy.md) | Apache-2.0 throughout | The stronger choice for a shared, multi-tenant, HA gateway on Kubernetes: token rate limits, mTLS/JWT/OIDC, retries, circuit breaking. Not an LLM router in marv's sense. |
| [TensorZero](tensorzero.md) | Apache-2.0 throughout; only the Autopilot add-on is paid | Stronger gateway on provider breadth, embeddings, batch, exact-match cache, rate limits with token and cost accounting, API keys and multi-replica operation. Also an LLMOps stack with A/B variant sampling. No guardrails, classifier routing or local-only enforcement found. Needs Postgres/ClickHouse/Valkey for the full feature set. |
| [Kong AI Gateway](kong.md) | Apache-2.0 OSS edition with 6 AI plugins; most AI features are Enterprise | Mature, general API gateway. In the OSS edition AI Proxy is single-target; load balancing and retries, semantic cache, token rate limits, PII sanitizing and MCP proxy need an AI/Enterprise license. |
| [vLLM Semantic Router](vllm-semantic-router.md) | Apache-2.0; pre-1.0 | Closest in spirit to marv's classifier routing, but with trained classifiers, PII/jailbreak guards, semantic cache and budgets. Needs a model runtime. Rate limiting, mTLS and JWT need its Envoy mode. |
| [llm-d](llm-d.md) | Apache-2.0; CNCF Sandbox | A Kubernetes serving stack, not a multi-provider gateway: KV-cache-aware routing, prefill/decode disaggregation and autoscaling for GPU fleets. Operates at a different layer and composes with marv. |
| [Helicone AI Gateway](helicone.md) | Gateway `LICENSE` is GPL v3 (README says Apache-2.0); platform is Apache-2.0 | Rust gateway is beta, chat-only and has not been updated since November 2025. Auth and logging need a Helicone control plane; the self-hosted platform is heavy. |
| [Higress](higress.md) | Apache-2.0 (repo and console); Alibaba Cloud sells a separate commercial gateway | Far broader shared gateway built on Envoy: about 40 providers, token limits and quotas, exact and semantic cache, guard plugins, key/JWT/OIDC auth, TLS, MCP hosting, HA, console. Needs Redis for limits, quota and cache, and a vector DB for semantic cache. Docs are Chinese-first. |
| [Apache APISIX](apisix.md) | Apache-2.0 (ASF); no tier-restricted AI plugin found | Far broader plugin-based gateway: etcd dynamic config, many auth plugins, mTLS, Redis-backed token rate limits, exact and semantic cache, guardrails, embedded admin UI. Depends on etcd, Redis and external moderation accounts. |

## What the pages agree on

- **marv does not do** spend or budget tracking, per-key rate limits, response caching, content guardrails or PII filtering, endpoints beyond chat/Responses/Messages/`count_tokens`/`systemone`, multi-replica HA (it is a single replica with in-memory state), or a write-capable UI.
- **marv is built for** fail-closed `:local-only` routing, LLM-classifier routing with capability pruning, awareness of local servers' slots and queues, sticky sessions with escalation, and running as one static binary with no database.
- For general-purpose, multi-tenant or HA gateway needs, the pages recommend the other product. llm-d and vLLM Semantic Router are different cases: llm-d works at a different layer and composes with marv, and vLLM Semantic Router overlaps on classifier routing but needs a model runtime. marv fits when a hard local-only guarantee and local/cloud routing matter more than the missing features, and it can sit beside or behind any of them.

OpenRouter is hosted only and so out of scope. Cloudflare AI Gateway is hosted and also out of scope.
