# Roadmap (draft)

**Status:** first pass, derived from the [11 competitor comparisons](comparisons/README.md) and the [market survey](research/market-survey.md). Nothing here is committed work. Priorities are a proposal for discussion, and the "Open questions" at the end change the ordering.

## How this was built

1. Every "What *X* does that marv doesn't" list was reduced to a gap, and gaps were counted by how many of the 11 products have them.
2. Each gap was tested against marv's [core principles](#principles-the-filter). A gap that many products fill but that breaks a principle is a non-goal, not a backlog item.
3. Survivors were bucketed Now / Next / Later by size, dependence on new infrastructure (database, Redis, vector store), and how much it widens the audience.

Caveat: the comparison pages were researched from public sources and mark many claims *unverified*. Before starting any item, confirm the gap in `internal/` rather than trusting the page. A quick grep found no SIGHUP/TLS-listener code, which agrees with the pages.

## Principles (the filter)

These are marv's differentiators from the survey. A feature that costs one of them needs an explicit decision.

- **P1. Fail-closed privacy.** `:local-only` and `force_local_only` must hold for any new feature (caches, retries, new endpoints, logs).
- **P2. No required database.** One static binary, state in memory. Optional external state is acceptable, required external state is not.
- **P3. Fail-open capabilities.** Prune on *known* mismatch only.
- **P4. Local-aware routing.** Slots, queues and zero-cost health checks stay the centre of gravity.

## What the competitors have that marv lacks, by frequency

| Gap | Products with it (of 11) | Fits P1-P4? |
|---|---|---|
| Rate limits, budgets, spend/cost accounting | 10 (all but llm-d) | Yes, in-memory per replica |
| Response caching (exact and/or semantic) | 9 | Exact: yes. Semantic: needs embeddings/vector store |
| Config reload, write-capable control plane | 8 | Yes |
| Multi-replica HA / shared state | 8 | Conflicts with P2 unless optional |
| Guardrails, PII handling | 8 | Partly: on-brand as *routing*, off-brand as vendor integrations |
| Same-target retries with backoff | 7 | Yes |
| More endpoints (embeddings first, then images/audio/batch/rerank) | 7 | Embeddings yes; the rest low value for marv's users |
| More providers / cloud-native auth (Bedrock, Vertex, Azure) | 9 | Yes, but expensive |
| MCP *tool* gateway | 6 | Off-mission |
| Native TLS / mTLS / JWT / OIDC | 5 | TLS yes; the rest is deployment-layer |
| Cost-, latency- or usage-based balancing | 5 | Yes, narrow |
| Plugin / extension API | 5 | Off-mission |
| Standard GenAI telemetry, richer response headers | 4 | Yes, cheap |

Two gaps are *already* marv's strengths and worth defending rather than closing: classifier routing with capability pruning (vLLM Semantic Router is the only close one, and it needs a model runtime), and hard local-only enforcement (no other page found a transport-level guard).

## Now (small, no new infrastructure, high frequency)

1. **Same-target retries with backoff and `Retry-After`.** Configurable retry count and backoff before falling back, honour `Retry-After`, add an attempt-count response header. Seven products have it, and fallback-without-retry is the most visible reliability gap. Must not retry into a non-local target under `:local-only` (P1). Pre-first-byte only.
2. **Config validate-then-activate reload.** SIGHUP and/or an admin endpoint that runs the existing `-validate` path and swaps the snapshot atomically; add an ETag/revision and rollback to the control plane. Today a restart loses sticky sessions, response-state pins and overrides, so reload removes the main reason to restart. The survey names vLLM-SR's ETag/CAS plan/apply/rollback as the pattern to borrow.
3. **In-memory usage accounting and per-key limits.** Count requests and tokens per virtual key and model (the token counters already exist as `marv_tokens_total`), then add RPM/TPM limits and optional per-key budgets with reset windows. Cost comes from an optional per-model price in config; local models cost nothing. State is per replica and resets on restart, which has to be documented. This is the gap nearly every page leads with, and it is what makes marv safe to share beyond one person.
4. **Native TLS listener with certificate reload.** Docs currently say "put TLS in front". A direct listener is small and removes a deployment dependency. Leave mTLS, JWT and OIDC to the layer in front.
5. **Cheap observability wins.** Extra response headers (serving provider/model, fallback index, attempt count; Bifrost and vLLM-SR do this), OpenTelemetry GenAI metric/trace names (Envoy), and per-provider/model cost counters in Prometheus (Kong). The Envoy page did not check whether marv already follows GenAI conventions, so audit first.
6. **Caller metadata in CEL rules.** Portkey routes on request metadata. Exposing selected headers and request fields to `routing.rules` is a small extension of the existing rule engine. Check it cannot be used to bypass `force_local_only`.

## Next (medium, mostly self-contained)

7. **`/v1/embeddings` passthrough and routing.** The most-requested missing endpoint, and local servers already serve it. Keep it to passthrough plus model routing and capability pruning, with no translation layer. Defer images, audio, batch, rerank and files.
8. **Opt-in exact-match response cache.** In memory, bounded, scoped per virtual key, off by default, and never shared across a `:local-only` boundary (P1). Skip streamed replay at first. Semantic cache is deferred (see Later).
9. **Sensitivity-based routing instead of a guardrail suite.** The on-brand version of PII handling is *route* rather than *block*: detect sensitive content (built-in patterns first, then an optional local classifier model) and force the request to behave as `:local-only`. vLLM-SR does something similar but needs a model runtime. Do not integrate vendor moderation services (Lakera, Azure, AWS, Alibaba), which sends prompts off-network and contradicts P1.
10. **Cost- and latency-aware selection.** Let a route order candidates by configured cost or measured TTFT (power-of-two or EWMA, as Helicone does), alongside weights. Local-server saturation spillover already exists, so this extends it to cloud targets.
11. **Breaker tuning.** Failure-percentage thresholds with a minimum request count, and configurable failure status codes (Portkey). Cloud targets benefit most.
12. **Writable key management.** Create, rotate and revoke virtual keys through the control plane, store them hashed, add expiry. Needs a decision on where keys live without a database (see open questions).
13. **Azure OpenAI and OpenRouter-style aggregator polish.** Azure is nearly OpenAI-compatible and the cheapest step in provider breadth.

## Later (large, or needs a decision first)

14. **Cloud-native provider auth: Bedrock (SigV4) and Vertex (GCP identity).** Nine products cover these, and they are the largest provider gap. They are also the most work and the least aligned with marv's local-first user. Do it if the audience includes teams already on those clouds.
15. **Optional persistence.** A file or `bbolt` snapshot for sticky sessions, Responses-API state and overrides, so a restart does not drop them. The spec already defers this "if ever needed". Keep it optional (P2).
16. **Optional shared state and multi-replica.** Redis-backed sessions, limits and breaker state. Eight products offer HA, but every free-tier implementation needs a database. Only worth doing if single-replica proves to be the blocker for real users, and only as opt-in.
17. **Semantic cache and embedding-based routing.** Kong, APISIX, Higress, Bifrost and vLLM-SR all need a vector store or embedding service. Marv's LLM classifier already covers routing, so this is low priority.
18. **Read/write dashboard.** Only after keys and reload exist. Until then the REST/MCP control plane is the write path.
19. **MCP tool gateway.** *Reopened, see [Under evaluation](#under-evaluation-reopened-from-non-goals).*

## Under evaluation (reopened from non-goals)

These were first listed as non-goals and were reopened on review. None has a placement yet; each needs a scoping decision before it can be ranked.

- **Adaptive routing.** Learn from outcomes which class or target works best (the useful slice of what TensorZero did with adaptive A/B and what vLLM-SR calls feedback learning). Still out: prompt management, evaluations and fine-tuning. To decide: what is the outcome signal (explicit feedback header, escalation or retry events, user-supplied score)? Where do outcomes live without a database (P2)? Is it advisory (report which class under-performs) or does it change routing live? A reporting-only first step fits the in-memory model.
- **Teams and tenant identity.** Where "per-key budgets" (item 3) ends and "teams" begins. Options: (a) keys only, with a free-form `group` label for aggregation; (b) teams as a budget and allow-list scope above keys; (c) full orgs, SSO and SCIM. Billing and SCIM stay out unless (c) is chosen. To decide: the audience question below, and whether groups can be expressed in YAML alone.
- **Extension mechanism.** Five of 11 products have a plugin API. Options, smallest first: (a) an external HTTP hook called before routing and/or after the response, with a timeout and a fail-open or fail-closed setting per hook; (b) more CEL surface (see item 6); (c) in-process Wasm. Under `:local-only` a hook must itself be a `local: true` endpoint, or P1 is broken. Option (a) is also the escape hatch for guardrails and custom auth, so it may reduce pressure on items 9 and 12.
- **MCP tool gateway.** Proxy and multiplex third-party MCP servers, with per-key tool filtering. Six products have one, and agents are marv's main clients. Marv already has an MCP server for its own control plane, so the transport exists. To decide: scope (proxy only, or also REST-to-MCP conversion as Kong, Higress and APISIX do), tool-level authorization (CEL as in Envoy?), and how `:local-only` applies to tool calls that leave the network.

## Parked (undecided, not in scope for now)

No decision either way. Revisit when the open questions below are answered.

- **Cluster scheduling.** KV-cache-aware replica routing, prefill/decode disaggregation, autoscaling (llm-d, Higress `ai-load-balancer`). llm-d composes in front of marv; a plain "pool of replicas" provider is the only piece worth reconsidering.
- **Kubernetes CRD control plane.** Envoy and Higress. The Helm chart and YAML are the current answer.
- **Long-tail provider catalogue.** LiteLLM's ~170. Bedrock and Vertex are tracked separately as item 14.

## Non-goals (confirmed)

- **Prompt management, evaluation and fine-tuning** (TensorZero, Helicone). The adaptive-routing slice has been reopened above.
- **Hosted control plane** (Portkey, Helicone). Contradicts the local-first, no-database position.
- **Multi-model execution** (fusion, ensembles, mixture-of-models; vLLM-SR only).

### Exclusions made elsewhere in this document, not yet reviewed

- Vendor moderation integrations (item 9), firm only for `:local-only` traffic.
- mTLS, JWT and OIDC left to a fronting layer (item 4).
- Images, audio, batch, rerank and files endpoints (item 7).

## Housekeeping found along the way

- **The comparison pages disagree with the market survey on two products.** The survey says TensorZero archived its repo in June 2026 and Portkey was acquired by Palo Alto Networks in spring 2026. [`comparisons/README.md`](comparisons/README.md) still presents TensorZero as an active "stronger gateway" and Portkey as a live product. Verify both and fix whichever is stale before anyone relies on them.
- The README's Features list and the comparisons should be re-read after items 1 to 4 ship, since "marv does not do..." is stated in several places (`comparisons/README.md`, each page's lead).

## Open questions (these reorder the list)

1. **Who is the audience?** A single homelab user needs reload, retries and TLS. A shared team gateway needs items 3 and 12 first, and possibly 14 and 16.
2. **Is single-replica a permanent position?** If yes, drop 16 and keep per-replica accounting. If "optional Redis" is acceptable, items 3, 8 and 15 should be designed with a pluggable state interface now (the `internal/store` interface already exists).
3. **Where do accounting and keys persist without a database?** Options are reset-on-restart (simplest), a snapshot file, or Prometheus as the source of truth.
4. **How much is cloud-provider breadth worth?** It is the biggest single item and is only justified if users actually need Bedrock or Vertex.
5. **Adaptive routing:** what counts as an outcome, and is a reporting-only first step enough?
6. **Teams:** keys with a group label, or a real scope above keys?
7. **Extension hooks:** is an external HTTP hook enough, or is in-process Wasm needed?
8. **MCP gateway:** proxy only, or REST-to-MCP conversion as well?
