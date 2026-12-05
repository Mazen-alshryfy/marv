# Roadmap (draft)

**Status:** working draft derived from the [11 competitor comparisons](comparisons/README.md) and the [market survey](research/market-survey.md). Nothing here is committed work. Audience, state-backend direction and the reopened non-goals have been decided in review; the remaining open questions are at the end.

## How this was built

1. Every "What *X* does that marv doesn't" list was reduced to a gap, and gaps were counted by how many of the 11 products have them.
2. Each gap was tested against marv's [core principles](#principles-the-filter). A gap that many products fill but that breaks a principle is a non-goal, not a backlog item.
3. Survivors were bucketed Now / Next / Later by size, dependence on new infrastructure (database, Redis, vector store), and how much it widens the audience.

Caveat: the comparison pages were researched from public sources and mark many claims *unverified*. Before starting any item, confirm the gap in `internal/` rather than trusting the page. Every Now and Next item now carries a *Verified in code* note. A quick grep found no SIGHUP/TLS-listener code, which agrees with the pages.

## Principles (the filter)

P1, P3 and P4 are marv's differentiators from the survey; P2 is an engineering direction. A feature that costs one of them needs an explicit decision.

- **P1. Fail-closed privacy.** `:local-only` and `force_local_only` must hold for any new feature (caches, retries, new endpoints, logs).
- **P2. Durable state is first-class (replaces "no required database").** The in-memory design was an MVP scoping decision made to ship sooner, not a design goal, and its costs now show: restarts drop sessions, response-state pins, drains, overrides and any usage counts. From here, durable state goes behind store interfaces with a memory implementation (zero-config quickstart and the test baseline), Postgres as the expected durable backend and Valkey for shared hot state (item 15). The core router must still degrade safely when a store is down, and P1 wins any conflict.
- **P3. Fail-open capabilities.** Prune on *known* mismatch only.
- **P4. Local-aware routing.** Slots, queues and zero-cost health checks stay the centre of gravity.

## Audience

**Target: scenario B, a small shared group** (a household or a few collaborators, several humans plus their automated workloads) on a single replica. Scenario A, one operator with many workloads, is the base case and what the repo's [real-world config](../configs/real-world.yaml) shows: five virtual keys, all workloads, a homelab with four local engines on plain `http://` across two LAN hosts (the dashboard is published over TLS by a proxy in front) and three cloud providers, and no Bedrock or Vertex. B adds per-person keys, shared budgets and some self-service. Scenario C, an organization gateway with SSO, HA and audit, is **not** targeted.

What B changes against A: writable key management (12), team scope (22) and the identity header (25) stay in Next instead of being demoted; persistence (15) moves up because budgets must survive restarts; orgs/SSO/SCIM (24), multi-replica (16) and Bedrock/Vertex (14) are parked.

## Index: everything on the roadmap

One row per item. Item numbers are stable IDs. "Work items" refers to [work-items-now.md](work-items-now.md); the store design is in [design/store-interfaces.md](design/store-interfaces.md).

| # | Item | Bucket | Work items | Status |
|---|---|---|---|---|
| 1 | Same-target retries with backoff and `Retry-After` | Now | WI-01 (M) | Scoped |
| 2 | Config validate-then-activate reload (everything but providers) | Now | WI-02 (M) | Scoped |
| 3 | Usage accounting, per-key limits, budgets, `group` label | Now | WI-10, WI-11, WI-12, WI-13 | Scoped |
| 4 | TLS on the listeners and upstream TLS settings | Now | WI-03 (S), WI-04 (M) | Scoped |
| 5 | Attempt headers, GenAI-convention metrics | Now | WI-05a (S), WI-05 (S), WI-06 (M) | Scoped |
| 6 | Request-body fields in CEL rules | Now (trigger-based) | WI-07 (S) | Unscheduled |
| 15 | State backends: store interfaces, Postgres, then Valkey | Now (a, b), Next (c) | WI-08 (M), WI-08b (L), WI-09 (L); design done | Scoped, designed |
| 7 | `/v1/embeddings` and `/v1/rerank` | Next | none yet | Verified, not scoped |
| 8 | Opt-in exact-match response cache | Next | none yet | Verified, not scoped |
| 9 | Sensitivity-based routing (local detectors) | Next | none yet | Verified, not scoped |
| 10 | Cost- and latency-aware selection | Next | none yet (shares WI-11) | Verified, not scoped |
| 11 | Breaker failure-rate threshold | Next | none yet | Verified, not scoped |
| 12 | Key management: file or database mode, `key_hash`, `marv keys import/export` | Next | none yet | Decided, not scoped |
| 13 | Azure OpenAI auth style | Next | none yet | Verified, not scoped |
| 19 | MCP tool gateway, proxy-only | Next | none yet | Verified, not scoped |
| 20 | External HTTP hook, pre-routing first | Next | none yet | Verified, not scoped |
| 21 | Adaptive routing, reporting-only | Next | none yet | Verified, not scoped |
| 22 | Team scope above keys | Next | none yet | Verified, not scoped |
| 25 | Trusted identity header | Next | none yet | Verified, not scoped |
| 17 | Semantic cache and embedding-based routing | Later | none | Low priority |
| 18 | Read/write dashboard (database-owned data only) | Later | none | After item 12 |
| 23 | Adaptive routing, live | Later | none | After item 21 |
| 26 | Audio endpoints via a generic passthrough | Later | none | Check engine support first |
| 27 | Live provider reconciliation | Later | WI-02b (L) | Unscheduled |
| 14 | Bedrock and Vertex auth | Later, parked | none | No audience need yet |
| 16 | Multi-replica | Later, parked | none | Single replica for now |
| 24 | Orgs, SSO and SCIM | Later, parked | none | Out of scope for audience B |

Parked without an item number: cluster scheduling, a Kubernetes CRD control plane, the long-tail provider catalogue. Confirmed non-goals: prompt management, evaluation and fine-tuning; a hosted control plane; multi-model execution.

## What the competitors have that marv lacks, by frequency

| Gap | Products with it (of 11) | Fits P1-P4? |
|---|---|---|
| Rate limits, budgets, spend/cost accounting | 10 (all but llm-d) | Yes, on the state backends (item 15) |
| Response caching (exact and/or semantic) | 9 | Exact: yes. Semantic: needs embeddings/vector store |
| More providers / cloud-native auth (Bedrock, Vertex, Azure) | 9 | Yes, but expensive |
| Config reload, write-capable control plane | 8 | Yes |
| Multi-replica HA / shared state | 8 | Yes, through item 15(c) |
| Guardrails, PII handling | 8 | Partly: on-brand as *routing*, off-brand as vendor integrations |
| Same-target retries with backoff | 7 | Yes |
| More endpoints (embeddings first, then images/audio/batch/rerank) | 7 | Embeddings yes; the rest low value for marv's users |
| MCP *tool* gateway | 6 | Reopened: proxy-only slice (item 19) |
| Native TLS / mTLS / JWT / OIDC | 5 | TLS yes; identity header instead of JWT/OIDC (item 25) |
| Cost-, latency- or usage-based balancing | 5 | Yes, narrow |
| Plugin / extension API | 5 | Reopened: external HTTP hook (item 20); no Wasm |
| Standard GenAI telemetry, richer response headers | 4 | Yes, cheap |

Two gaps are *already* marv's strengths and worth defending rather than closing: classifier routing with capability pruning (vLLM Semantic Router is the only close one, and it needs a model runtime), and hard local-only enforcement (no other page found a transport-level guard).

## Now (high frequency; item 15 is the first new infrastructure)

1. **Same-target retries with backoff and `Retry-After`.** Configurable retry count and backoff before falling back, honour `Retry-After`, add an attempt-count response header. Seven products have it, and fallback-without-retry is the most visible reliability gap. Must not retry into a non-local target under `:local-only` (P1). Pre-first-byte only. *Verified in code (2026-12-05):* no same-target retry exists. What exists is per-key cooldown after `429`/`401` in `internal/catalog` and `Retry-After` clamped to 5 minutes, so the retry loop must reuse that clamp and respect the key cooldown rather than duplicate it.
2. **Config validate-then-activate reload.** SIGHUP and/or an admin endpoint that runs the existing `-validate` path and swaps the snapshot atomically; bring config reloads under the control plane's existing versioning. Today a restart loses sticky sessions, response-state pins and overrides, so reload removes the main reason to restart. The survey names vLLM-SR's ETag/CAS plan/apply/rollback as the pattern to borrow. *Verified in code:* `cmd/marv/main.go` handles only SIGINT and SIGTERM; there is no reload path. *Narrowed by a second check:* the control plane already has versioned, validated mutations with optimistic concurrency (`expected_version`, `ErrVersionConflict` returning 409), `POST /admin/v1/rollback`, and an in-memory audit log (`internal/control/manager.go`, `http.go`). That covers route overrides: rollback restores only override sets (drains bump the version, but `clear_drains` simply wipes them). What is missing is the *file reload* itself and a way to record it in that history. *Review finding R1, resolved:* the Manager rebuilds every effective config from its own startup copy plus overrides, so reload goes through the Manager; the rollback endpoint restores overrides only, never an old base config or keys, so a reload is undone by editing the file; see [design/store-interfaces.md](design/store-interfaces.md) section 4G.
3. **Usage accounting and per-key limits.** Count requests and tokens per virtual key and model (the token counters already exist as `marv_tokens_total`), then add RPM/TPM limits and optional per-key budgets with reset windows. Add an optional free-form `group` label on virtual keys so usage, limits and budgets can be aggregated across keys (the smallest slice of team identity). Cost comes from an optional per-model price in config; local models cost nothing. Counters live in memory and flush to Postgres through item 15(b), so per-minute rate limits live in memory by nature (they reset on restart, documented), while budgets and the usage ledger are durable and build on 15(a) and (b); do not ship a memory-only budget. This is the gap nearly every page leads with, and it is what makes marv safe to share beyond one person. *Verified in code, two constraints:* (1) `marv_tokens_total` is labelled by upstream provider, upstream model and direction only, and the code says labels must never come from anything a client sends. In database mode key IDs are unbounded, so **per-key usage belongs in the ledger, not in Prometheus labels** (a `group` or key label is acceptable only for a bounded, config-defined set). (2) marv never estimates usage: when an upstream reports none (`marv_token_usage_missing_total`), nothing is counted. **Decided policy for that case:** a response with no upstream usage counts as a request (RPM and request-count limits apply) and adds zero tokens, so budgets and TPM limits are enforced only on upstream-reported usage and are never silently tightened or loosened by a guess. Where an `internal/tokenest` estimate is shown (ledger rows, dashboard), it is stored and displayed in a separate, clearly flagged `estimated` field and is never summed into the reported totals. The practical gap is that a provider that never reports usage is effectively outside token budgets; the ledger should make that visible by showing the count of usage-less responses per key and model, mirroring `marv_token_usage_missing_total`.
4. **Native TLS listener with certificate reload.** Docs currently say "put TLS in front". A direct listener is small and removes a deployment dependency. Also add per-provider upstream TLS settings (custom CA file, optional client certificate) so local servers behind an internal CA work; a code search found no such setting, so upstream calls use the system trust store only. JWT, OIDC and in-marv client mTLS stay out; for identity from a fronting proxy see item 25. *Verified in code:* both the data and admin listeners use plain `ListenAndServe`, and no upstream TLS setting exists.
5. **Cheap observability wins.** Extra response headers (serving provider/model, fallback index, attempt count; Bifrost and vLLM-SR do this), OpenTelemetry GenAI metric/trace names (Envoy), and per-provider/model cost counters in Prometheus (Kong). The Envoy page did not check whether marv already follows GenAI conventions, so audit first. *Verified in code:* `X-Marv-Model`, `X-Marv-Route`, `X-Marv-Request-ID` and `X-Marv-Token-Count` already exist, and `marv_fallbacks_total{from_model,to_model,reason}` exists. Missing: an attempt or fallback-index header and cost counters. No `gen_ai` metric or trace names appear anywhere, so the GenAI audit result is: not followed. The per-attempt data exists as `UpstreamAttempt` (`internal/telemetry/attempts.go`: provider, model, key index, fallback reason, error type, TTFT), but it is collected only for traced, sampled requests (`tracingAttempts`). An attempt-count and fallback-index header therefore needs an always-on attempt counter (WI-05a), which item 21 needs too.
6. **Request-body fields in CEL rules.** *(Mostly built. Shrunk after checking the code.)* The routing CEL environment (`NewRoutingCELEnv`) already exposes `model`, `virtual_key`, `headers`, `local_only` and `dialect`, so routing on caller-supplied headers works today and Portkey's header-based conditions are covered. What is missing is *body-derived* fields (for example Anthropic `metadata`, OpenAI `user`). Worth doing only if a real rule needs one; confirm `headers` keys are case-normalised and document them. Check any new field cannot be used to bypass `force_local_only`.
15. **State backends: harden the store interfaces, then Postgres, then Valkey.** *(Moved to Now: the MVP deferred this, and items 3, 12, 21 and 22 all build on it. Phases (a) and (b) are Now; (c) is Next.)* *Verified in code:* `DrainStore`, `OverrideStore`, `ResponseStateStore` and `SessionStore` (`internal/store`) are memory-only with no context or error in their method signatures, and the control plane's audit log and version history are in memory too (`internal/control/manager.go`). Design, revised after reading the call sites: the hot-path interfaces gain a context and stay error-free, a separate `Backend` interface (context and errors) is what Postgres and Valkey implement, and one adapter per store owns timeouts, error policy and metrics; see [design/store-interfaces.md](design/store-interfaces.md). Phases:
    - **(a) Interface hardening.** Hot-path interfaces gain a `context.Context` and `Approx()` in place of `Len()`; `DrainStore` is unchanged (it is called under the circuit breaker's mutex); `Backend` interfaces and per-store adapters are added; a shared conformance suite runs against the memory implementations. Keep the memory implementations as the default and the test baseline.
    - **(b) Postgres, the durable backend.** Virtual keys (item 12), usage ledger and budgets (item 3), route overrides and drains, audit records (the control plane's in-memory audit log, capped and lost on restart, becomes durable), and adaptive-routing outcomes (item 21). Counters stay in memory and flush in batches, so the request path never waits on the database.
    - **Boot policy (decided).** If `state.postgres` is configured and Postgres is unreachable at startup, marv fails closed **only for drains, overrides and database-mode keys**; sessions, response states and the ledger start empty or in memory and catch up when the database returns. Operational requirements for (b): retention settings for ledger and audit rows, backup and restore notes, a migration-rollback policy, and a hot-path benchmark budget.
    - **(c) Valkey, the shared hot-path backend.** Rate-limit and budget counters, sticky sessions, Responses-API state and the response cache (item 8). Breaker state is not shared this way: it is updated under the breaker's mutex, so sharing it across replicas needs a different breaker design. It earns its place when there is more than one replica (item 16) or when cache volume outgrows memory; a single replica with Postgres does not need it.
    - **Sessions (decided):** not persisted by default (a pin lives 45 minutes and persisting costs a write per turn); opt-in with `state.stores.sessions: postgres`. Response states are persisted, read through on a memory miss, and pruned by TTL and a row cap. See [design/store-interfaces.md](design/store-interfaces.md).
    - **Store locality (P1).** Each store declares `local: true|false`, like a provider. Request or response *content* (cache bodies, payload logs) is written only to a store declared local; metadata (counts, IDs, timings) may go to any store. For a `:local-only` or `force_local_only` request, a non-local store never receives content, and an unreachable store never causes the request to be routed or served by a non-local path.
    - The snapshot-file idea is dropped: it would be a third persistence path to maintain on the way to a real database.

## Next (medium, mostly self-contained)

7. **`/v1/embeddings` passthrough and routing.** The most-requested missing endpoint, and local servers already serve it. Keep it to passthrough plus model routing and capability pruning, with no translation layer. Add `/v1/rerank` in the same step, since it is a JSON passthrough of the same shape. Audio is item 26; images, batch, files and realtime are out. *Verified in code, and larger than "passthrough" suggests:* the four inference routes that call `handleInference` (chat completions, responses, messages and systemone; `count_tokens` has its own handler) share one pipeline ( authenticate, `readAndInspectBody`, route, dispatch with translation) that is built around chat-shaped bodies, and nothing mentions embeddings or rerank. A new endpoint kind needs its own small handler that reuses authentication, model resolution, `:local-only` enforcement, fallbacks and decision logging, but skips body inspection, classification and translation. Classifier (`complex`) virtual models make no sense without a prompt, so these endpoints should accept only direct targets, aliases and `simple` virtual models, and reject a `complex` one with a clear error. Item 26 reuses the same handler.
8. **Opt-in exact-match response cache.** In memory, bounded, scoped per virtual key, off by default, and never shared across a `:local-only` boundary (P1). Skip streamed replay at first. Semantic cache is deferred (see Later). *Verified in code:* there is no response cache; `prompt_cache_key` is used only as a session-pinning hint. The streaming path is the hard part (cache only completed non-streaming responses at first, as already stated), and the cache key must include the dialect and the virtual key.
9. **Sensitivity-based routing instead of a guardrail suite.** The on-brand version of PII handling is *route* rather than *block*: detect sensitive content (built-in patterns first, then an optional local classifier model) and force the request to behave as `:local-only`. vLLM-SR does something similar but needs a model runtime. No built-in vendor moderation integrations (Lakera, Azure, AWS, Alibaba). Under `:local-only` they would send prompts off-network, contradicting P1. A user who wants one for cloud-bound traffic can wire it through the external hook (item 20), which refuses non-local endpoints for local-only requests. *Verified in code:* nothing inspects content for sensitivity. The only redaction is of debug bodies for local-only requests (`SanitizeDebugBody`). The detector slots in naturally at `readAndInspectBody`, which already produces the request summary the router uses, so a sensitivity flag can join that summary and be treated as `local_only` by the existing pruning.
10. **Cost- and latency-aware selection.** Let a route order candidates by configured cost or measured TTFT (power-of-two or EWMA, as Helicone does), alongside weights. Local-server saturation spillover already exists, so this extends it to cloud targets. *Verified in code:* fallback order is a weighted random shuffle (`weightedOrder`), and breakers react to TTFT, slot, queue and consecutive-error signals; there is no cost or latency ordering, and no price data in the config. The per-model price proposed for item 3 is the shared prerequisite, so build the two against one price schema.
11. **Breaker tuning.** Failure-percentage thresholds with a minimum request count, and configurable failure status codes (Portkey). Cloud targets benefit most. *Verified in code:* breakers already exist per provider and pool with `ttft_threshold`, `ttft_per_1k_tokens`, slot and queue hysteresis, `consecutive_errors` and `cooldown`. The gap is only a failure-*rate* threshold over a window; whether failure status codes are configurable was not checked. Smaller than the Portkey comparison implies, because the machinery exists.
12. **Key management in two exclusive modes.** *(Priority for audience B: people need keys of their own.)* Virtual keys are owned either by the config file or by the database, never both, as in LiteLLM and Bifrost. **Decided:** the mode is derived from the config, there is no separate switch, and a mixed state is a validation error rather than a silent overwrite. (This replaces the earlier "file always clobbers the database" decision.) *Verified in code:* authentication is a map lookup on the plaintext secret (`KeyBySecret` in `AuthenticateWithSnapshot`), so `key_hash` means hashing the presented key and looking up by hash, which also removes plaintext secrets from the in-memory snapshot. Zero configured keys is currently a **validation error** unless `server.allow_anonymous` is set (`internal/config/validate.go`), so database mode needs a validation change: with a database configured and no file keys, validation must pass, and `allow_anonymous` must stay refused in database mode.
    - **`key_hash` (decided).** A virtual key in the config takes either `key:` (plaintext, often `${env.VAR}`) or `key_hash:` (a hash of the key), never both. `key_hash` is the recommended form: marv matches the presented key against the hash, so the config and the environment no longer hold plaintext client keys. `-validate` rejects an entry with both or neither, and `import` accepts either form. A config-schema addition, so it needs a `version` bump or an additive field with a documented default.
    - **File mode.** If the config defines `virtual_keys`, marv boots in file mode. Keys are read-only in the dashboard (editing disabled, with a visible reason), and the control plane's key-write endpoints refuse with an explanatory error, so the API cannot bypass what the UI blocks. A database is not required, but a configured one is still used for everything else (usage ledger, budgets, audit; items 3 and 15).
    - **Database mode.** If the config defines no `virtual_keys` and a database is configured, keys, and the groups, budgets and teams attached to them (items 3 and 22), are created, rotated, revoked and expired through the control plane and dashboard, stored hashed in Postgres (item 15(b)).
    - **Mixed state is a validation error.** The config defines `virtual_keys` *and* the database already holds keys created through the API. `-validate` and startup refuse, naming the conflict and how to resolve it (remove the keys from the file, or remove the database keys). Nothing is overwritten. A reload (item 2) that introduces the conflict is rejected the same way and the running configuration stays active.
    - **Switching modes: `marv keys import` and `marv keys export`.** Switching is explicit and manual, and these two commands make it cheap. They run offline against the config and the database, not through the live API, so they are not blocked by the mixed-state check.
        - `import`: reads `virtual_keys` (plus groups, budgets and teams) from the config, resolves `${env.VAR}` secrets, hashes them and writes them to Postgres. It refuses to overwrite an existing key of the same name unless `--replace` is given, and has `--dry-run`. Afterwards the keys must be removed from the file; if they are not, the next boot reports a mixed state and says what to do, so a forgotten step cannot lose data.
        - `export`: writes the database's keys and their metadata (name, `allowed_models`, `force_local_only`, group, budgets) as a YAML `virtual_keys` block, with each key as `key_hash:`. Keys are stored hashed, so plaintext secrets cannot be exported; `key_hash` is what makes the round trip possible without them.
        - Open detail: hash algorithm and format. A fast salted hash is enough for high-entropy random keys; argon2 is not needed.
    - **Scope.** Applies to keys and what hangs off them. Providers, virtual models and routing rules stay file-owned; they are the DSL, not tenant data.
20. **External HTTP hook (extension mechanism, first slice).** A synchronous call to a configured URL before routing and/or after the response, with a timeout and a per-hook fail-open or fail-closed setting. Rules: under `:local-only` or `force_local_only` the hook endpoint must itself be `local: true`, otherwise the request fails closed (P1); hooks see the request but cannot override a privacy constraint. This is the escape hatch for custom guardrails and auth without a plugin runtime, so it may reduce the need for a built-in guardrail suite (item 9) or alternative auth schemes (item 12). In-process Wasm is not planned unless this proves insufficient. *Verified in code:* the request pipeline has natural seams after `readAndInspectBody` (before routing) and around dispatch. A **post-response hook must be non-streaming or metadata-only at first**, since streamed bodies are relayed as they arrive and buffering them would break time-to-first-token. Start with the pre-routing hook.
21. **Adaptive routing, reporting-only first step.** Record per-class and per-target outcomes (in memory, flushed to Postgres through item 15(b)) using signals marv already has (fallback taken, escalation, retry, first-token timeout, an optional caller-supplied feedback header) and surface them on the dashboard, in metrics and through the control plane: which class escalates most, which target fails most. No change to live routing. Depends on items 3 and 5. This tells you whether the live version (item 23) is worth building. *Verified in code:* the signals already exist as per-attempt records (fallback reason, error type, TTFT), but they are collected only when OTLP export is on and the request is sampled (`tracingAttempts`). This item therefore needs attempt outcomes aggregated always, in memory, independent of tracing, then flushed through item 15(b).
25. **Trusted identity header.** Accept an identity header (user, group) from a named fronting proxy and map it to a virtual key or group, so per-key policy (`force_local_only`, `allowed_models`, limits, budgets) applies to users authenticated by JWT or OIDC upstream. Only honoured from configured source addresses, so clients cannot forge it. Build alongside item 22. This is the narrow answer to "marv should do OIDC": marv does not validate tokens itself. *Verified in code:* no forwarded-header or trusted-proxy handling exists anywhere (the only mention is a comment in the dashboard auth), so source-address trust is new work.
22. **Team scope above keys.** Teams as a shared allow-list, limit and budget over several keys. In file mode they are defined in YAML; in database mode they are created through the control plane, owned by the database like keys (item 12). Builds on the `group` label from item 3. No SSO, SCIM or billing. *Verified in code:* a virtual key has only `name`, `key`, `allowed_models`, `force_local_only` and `debug_logging`, so groups, teams and budgets are new schema. Routing rules already take `scope` as a list of virtual-key IDs, so a team can expand into that list rather than needing a new scope concept.
13. **Azure OpenAI and OpenRouter-style aggregator polish.** Azure is nearly OpenAI-compatible and the cheapest step in provider breadth. *Verified in code:* no Azure code exists. The upstream auth styles are only `bearer`, `x-api-key` and `both`, so Azure's `api-key` header needs a new style and its URL scheme may need a query parameter (unverified: check whether Azure's current OpenAI-compatible v1 endpoint avoids that).
19. **MCP tool gateway, proxy-only first slice.** *(Promoted from Later: agents remain marv's main clients.)* Proxy and multiplex third-party MCP servers over Streamable HTTP, with per-key tool filtering and allow-lists. Marv already has an MCP server for its own control plane, so the transport exists, but this adds a security surface (tool authorization, upstream credentials) and tool calls that leave the network need a `:local-only` rule (P1): a tool server must be `local: true` to be reachable from a local-only key. Do after items 3 and 20, since both supply the key scoping and hook model it needs. REST-to-MCP conversion (Kong, Higress, APISIX) is not planned. *Verified in code:* the control plane already serves MCP through the official Go SDK's Streamable HTTP handler (`mcp.NewStreamableHTTPHandler` in `internal/control/mcp.go`), so the server side exists and the same SDK provides a client for the upstream side. The new work is multiplexing, tool filtering and `:local-only` handling, not the transport.

## Later (large, or needs a decision first)

14. **Cloud-native provider auth: Bedrock (SigV4) and Vertex (GCP identity).** *(Parked: no one in the target audience uses them yet.)* Nine products cover these, and they are the largest provider gap. They are also the most work and the least aligned with marv's local-first user. Do it if the audience includes teams already on those clouds.
16. **Multi-replica.** *(Parked: single replica stays for audience B, but item 15(c) makes it a configuration step instead of a rewrite.)* Valkey-backed counters, sessions and response state across replicas, plus a Helm chart that scales. Do this when one replica is the bottleneck or the availability requirement, not before.
17. **Semantic cache and embedding-based routing.** Kong, APISIX, Higress, Bifrost and vLLM-SR all need a vector store or embedding service. Marv's LLM classifier already covers routing, so this is low priority.
18. **Read/write dashboard.** Only after keys and reload exist, and only for database-owned data: file-owned config stays read-only in the UI. Until then the REST/MCP control plane is the write path.
26. **Audio endpoints (speech-to-text and text-to-speech) via a generic passthrough.** A passthrough that routes on the model name and enforces `:local-only`, with no translation and no capability pruning, so adding an endpoint is cheap. Transcription is among the most privacy-sensitive workloads, which makes this the on-brand case for extra endpoints. Needs multipart parsing, because `model` is a form field. Before building, confirm which of the configured local engines actually serve these paths; the comparison pages do not say.
23. **Adaptive routing, live.** Let observed outcomes adjust classifier or target selection. Only after item 21 shows a signal worth acting on, and outcome data lives in Postgres (item 15(b)). Must never override `:local-only`, capability pruning or an explicit rule.
24. **Orgs, SSO and SCIM.** *(Parked: out of scope for audience B.)* Full tenant identity, needed only for a multi-team organisation. Billing stays out.
27. **Live provider reconciliation (reload, phase 2).** *(Unscheduled; sized in [work-items-now.md](work-items-now.md) as WI-02b.)* Let a reload add, remove and change providers without a restart. The catalog's provider map is built once at startup and treated as immutable, so this needs a copy-on-write map, runtime rebuilds that keep health and cooldown state for unchanged providers, and rebuilt proxy transports. Until then, item 2 rejects any reload that changes the `providers` section and says a restart is required.

## Sequencing and dependencies

Item numbers are IDs, not an order. This is the order they have to land in. The Now items are broken into sized, testable work items in [work-items-now.md](work-items-now.md).

| Item | Needs first | Notes |
|---|---|---|
| 1 retries, 4 TLS, 5 observability, 6 CEL metadata | nothing | Independent; can run in parallel with item 15(a). |
| 2 reload | 15(a) (WI-08b) | Reload is a client of the control plane's commit function. |
| 15(a) interface hardening: WI-08 | nothing | The gate for everything that stores state. A pure refactor behind the memory implementations, so it ships without changing behaviour. |
| 15(a) control-plane commit path: WI-08b | WI-08 | **Changes behaviour**: `State()` becomes read-only, the Manager's version becomes the single authority, boot drops stale overrides. Needed before the Postgres backend and before reload. |
| 15(b) Postgres backend | 15(a) | Includes the store-locality rule (P1). |
| 3 usage accounting, limits, budgets | 15(a), 15(b) | Counting and limits can start in memory on 15(a); budgets that survive restarts need 15(b). |
| 12 key management (database mode), `marv keys import/export` | 15(b), 2 | File mode needs nothing. The mixed-state check must also run on reload, so it builds on item 2. |
| 22 team scope | 3 (file mode), 12 (database mode) | In file mode teams are YAML and need only the group label from item 3. |
| 25 identity header | 3 | Needs a configured trusted source address, not TLS. Independent of item 4. |
| 21 adaptive reporting | 3, 5, 15(b) | Needs the always-on attempt tracking (WI-05a) and the counters from 3. |
| 20 external hook | 6 | Shares the request-context work from 6. |
| 19 MCP tool gateway | 3, 20 | Needs per-key scoping and the hook model. |
| 8 response cache | 15(a) | Memory first; Valkey (15(c)) when volume needs it. |
| 9 sensitivity routing | 20 helpful, not required | The built-in pattern detector stands alone; a local classifier model fits better after the hook exists. |
| 7 embeddings and rerank, 10, 11, 13 | nothing | Independent. |
| 23 live adaptive routing | 21 | Only if reporting shows a signal worth acting on. |
| 18 read/write dashboard | 2, 12 | Database-owned data only; also needs reload, as its own entry says. |
| 26 audio endpoints | 7 | Reuses the generic handler built for embeddings and rerank. |
| 27 live provider reconciliation | 2, WI-04 | Phase 2 of reload; rebuilds transports. |

## Reopened items: where they landed

Item numbers are stable IDs, not a ranking; the order inside each section is a rough priority.

| Reopened item | Placement | Why there |
|---|---|---|
| Teams and tenant identity | Group label in **Now** (item 3); team scope in **Next** (22); orgs/SSO/SCIM parked (24) | The label costs almost nothing and fits in YAML. Teams need database-mode keys first. Orgs and SSO need a database or an IdP and only matter for the multi-team audience. |
| Extension mechanism | External HTTP hook in **Next** (20); Wasm not planned | One hook covers custom guardrails and auth for far less than a plugin runtime, and its P1 rule is easy to state and test. |
| Adaptive routing | Reporting-only in **Next** (21); live in **Later** (23) | Reporting needs no new infrastructure and reveals whether live adaptation is worth the risk. |
| MCP tool gateway | Proxy-only in **Next** (19); REST-to-MCP not planned | Largest new surface and the hardest P1 interaction. It should wait for key scoping and the hook model. |

Where usage counts and outcome data persist is settled in item 15 (Postgres first; open question 3 only confirms the order). Item 24 stays parked.

## Parked (undecided, not in scope for now)

No decision either way. Revisit when the open questions below are answered.

- **Cluster scheduling.** KV-cache-aware replica routing, prefill/decode disaggregation, autoscaling (llm-d, Higress `ai-load-balancer`). llm-d composes in front of marv; a plain "pool of replicas" provider is the only piece worth reconsidering.
- **Kubernetes CRD control plane.** Envoy and Higress. The Helm chart and YAML are the current answer.
- **Long-tail provider catalogue.** LiteLLM's ~170. Bedrock and Vertex are tracked separately as item 14.

## Non-goals (confirmed)

- **Prompt management, evaluation and fine-tuning** (TensorZero, Helicone). The adaptive-routing slice has been reopened above.
- **Hosted control plane** (Portkey, Helicone). Contradicts the local-first position.
- **Multi-model execution** (fusion, ensembles, mixture-of-models; vLLM-SR only).

### Exclusions (reviewed)

- **Built-in vendor moderation integrations** (Lakera, Azure Content Safety, AWS, Alibaba). Not a prohibition: the external hook (item 20) can call one for non-local-only traffic. Local guard models stay in scope as part of item 9.
- **JWT and OIDC validation, and in-marv client mTLS.** Left to a fronting proxy. The identity-header mapping (item 25) and upstream TLS settings (item 4) are the two narrow pieces taken in.
- **Images, batch, files, fine-tuning and realtime endpoints.** Little routing value, stateful and provider-specific, or a different transport. Rerank joins item 7 and audio is item 26.

## Housekeeping found along the way

- **"No database" is advertised as a strength in other docs.** The README ("Small to run... all state in memory"), `comparisons/README.md` ("built for ... no database") and the "Choose marv if" sections, and the market survey's differentiator list all say so. That wording will become wrong as item 15 lands. Reword it to "runs without a database, and uses one for durable features" when the first backend ships.
- **The comparison pages disagree with the market survey on two products.** The survey says TensorZero archived its repo in June 2026 and Portkey was acquired by Palo Alto Networks in spring 2026. [`comparisons/README.md`](comparisons/README.md) still presents TensorZero as an active "stronger gateway" and Portkey as a live product. Verify both and fix whichever is stale before anyone relies on them.
- The README's Features list and the comparisons should be re-read after items 1 to 4 ship, since "marv does not do..." is stated in several places (`comparisons/README.md`, each page's lead).

## Open questions (these reorder the list)

1. ~~Who is the audience?~~ **Decided:** scenario B, a small shared group (see [Audience](#audience)).
2. ~~Is single-replica a permanent position?~~ **Decided for now:** yes. Item 16 is parked, and per-replica accounting is the design. Revisit only if B's users hit a single-replica limit. Keeping a pluggable state interface (the `internal/store` interface already exists) leaves the door open.
3. ~~Postgres first, or Valkey first?~~ **Treated as decided:** Postgres first (WI-09), Valkey when multi-replica or cache volume needs it (15(c)). At boot, marv fails closed only for drains, overrides and database-mode keys when a configured Postgres is unreachable. Say so if you want the order reversed.
4. ~~How much is cloud-provider breadth worth?~~ **Parked:** item 14 waits until someone in the audience needs Bedrock or Vertex.
5. **Adaptive routing** *(answer when item 21 starts)*: what counts as an outcome, and is a reporting-only first step enough?
6. ~~Teams: group label or a scope above keys?~~ **Settled by placement:** the label is Now (item 3), a real team scope is Next (item 22).
7. **Extension hooks** *(answer when item 20 has real users)*: is an external HTTP hook enough, or is in-process Wasm needed?
8. **MCP gateway** *(answer when item 19 starts)*: proxy only, or REST-to-MCP conversion as well? Current plan is proxy only.
9. ~~Key ownership: clobber or error?~~ **Decided:** a mixed state (keys in the file and keys in the database) is a validation error, and booting with keys in the file disables live key editing. Still open: whether anything beyond keys, groups, budgets and teams is database-owned.
10. ~~Reload and database-mode keys.~~ **Settled by the above:** reload never overwrites database keys; a reload that would create a mixed state is rejected and the running config stays. Open detail: the import/export command in item 12.
11. **Review findings (R1 to R5, all resolved).** An independent review of this PR found five design problems: a reload must go through the control-plane Manager (R1, resolved in section 4G); the drain persistence design could race a removal (R2, resolved: drains are now persisted synchronously through the Manager); the proposed commit order put database I/O under the Manager mutex and missed the expiry path (R3, resolved: prepare/commit split of `SwapConfig` and a `persistMu`); control-plane versions and the audit log are not durable together (R4, resolved in section 4H); and evictions and expiry never reach the backend (R5, resolved in the design's retention section). All five are resolved. They are recorded, with their resolutions, in [design/store-interfaces.md](design/store-interfaces.md#11-review-findings). A second review of the reworked design found further problems in how those resolutions interact (version drift, conflict recovery, expiry); they are proposed in section 4I of the same file and are awaiting your decision.
