# Work items: the Now list

Sized, testable work items for everything in the [roadmap's Now section](roadmap.md#now-high-frequency-item-15-is-the-first-new-infrastructure). Each item points back to its roadmap item and to the code it touches.

## How to read the sizes

| Size | Rough effort | Meaning |
|---|---|---|
| S | 1 to 2 days | One package, few call sites, no new dependency. |
| M | 3 to 7 days | Several packages or a new subsystem, with a design choice inside. |
| L | 8 to 15 days | New infrastructure or a dependency, schema, CI and docs changes. |

These are estimates for one engineer who knows the codebase, made from reading the code. There is no velocity data behind them, so treat each as plus or minus 50%. They exclude review wait time.

## Summary

| ID | Work item | Roadmap | Size | Needs |
|---|---|---|---|---|
| WI-01 | Same-target retries | 1 | M | none |
| WI-02 | Config reload, phase 1 (allowlisted sections only) | 2 | M | WI-08b |
| WI-02b | Live provider reconciliation | 2 | L (unscheduled) | WI-02, WI-04 |
| WI-03 | TLS on the listeners | 4 | S | none (reload by file modification time) |
| WI-04 | Upstream TLS settings | 4 | M | none |
| WI-05a | Always-on attempt tracking | 5, 21 | S | none |
| WI-05 | Attempt and fallback response headers | 5 | S | WI-05a (WI-01 for retry counts) |
| WI-06 | GenAI-convention metrics | 5 | M | none |
| WI-07 | Body fields in CEL rules | 6 | S | a rule that needs one (unscheduled) |
| WI-08 | Store interface hardening | 15(a) | M (was S) | none |
| WI-08b | Durable commit path in the control plane | 15(a) | L (9 to 13 days) | WI-08 |
| WI-09 | Postgres backend | 15(b) | L | WI-08, WI-08b |
| WI-10 | Usage accounting and RPM/TPM limits | 3 | M | none (limits are in memory by design) |
| WI-11 | Price schema and cost | 3, 5, 10 | S | none |
| WI-12 | `group` label on keys | 3 | S | none |
| WI-13 | Budgets and durable ledger | 3 | L | WI-09, WI-10, WI-11 |

Totals: 5 S, 6 M (including WI-08), 3 L (WI-08b, WI-09, WI-13; WI-07 and WI-02b excluded as unscheduled) give roughly **48 to 95 working days** of single-engineer effort, so about 2 to 4 months. Lanes that can run in parallel are listed at the end.

---

## WI-01. Same-target retries (roadmap 1). Size M

**Scope.** Retry the *same* target, before the first byte only, on retryable failures, before falling back. Reuse the existing per-key cooldown and the `Retry-After` clamp in `internal/catalog` (5 minutes maximum); do not duplicate them.

**Out of scope.** Retrying after the first byte; retrying a different target (that is a fallback); percentage-based thresholds (roadmap 11).

**Acceptance criteria**
- A provider or global `retry` setting with maximum attempts, base backoff, jitter and a retryable-status set. Default is **off**, so behaviour is unchanged until configured.
- Retries fire on `429`, `5xx`, connect errors and first-token timeouts. They never fire on other `4xx`, on a context-overflow `400`, or once any response byte has been relayed.
- A `Retry-After` from the upstream is honoured up to the existing clamp, and a retry does not pick a key that is in cooldown.
- Under `:local-only` or `force_local_only`, a retry only ever goes to the same already-permitted target. A test proves no retry can reach a non-local target.
- Client disconnect cancels pending retries and waiting backoff.
- Total time spent waiting on retries per request is capped (suggested default 10 s, configurable) regardless of `Retry-After`; beyond the cap the request falls back instead of waiting up to the 5-minute clamp. A provider with a single key whose only key is cooling down is not retried.
- A `marv_retries_total{provider,reason}` counter with config-bounded labels, and each retry appears as a `marv.upstream` attempt span.
- Tests use a fake upstream that fails N times: success after retries, exhaustion followed by fallback, and cancellation during backoff.

**Risks.** A retried request that the upstream already started processing can be billed twice; document it. Interaction with circuit breakers: decide whether a retry counts as a breaker error (suggest: yes, per attempt).

---

## WI-02. Config reload (roadmap 2). Size M (top of the range)

**Scope.** Reload the config file on SIGHUP and through an admin endpoint: load, validate, then swap. A failed reload leaves the running config untouched.

**Already in the code.** `Router.SwapConfig` validates, compiles and atomically swaps the routing snapshot; the control plane already uses versioned, rolled-back mutations with an audit log. The new work is the file loader, the wiring, a provider-change check, and recording a reload as a version in that history.

**What `Catalog.ApplyConfig` and `SyncConfig` actually do (read in `internal/catalog/catalog.go`).** Both update only each provider's *set of referenced models* and the virtual-model listings, then store the new config and rebuild entries. They iterate `c.providers`, a map built once in `New` and never changed afterwards (it is read without a lock, so it is treated as immutable). Consequences: a config that **adds** a provider leaves the catalog without it (it has no catalog entry, so routing to it fails; `HasProvider` has no non-test caller); one that **removes** a provider leaves a stale runtime still probing and listed; and one that **changes** a provider's endpoint, keys, `local` flag, discovery, aliases, passthrough or capability overrides is not applied, because those live in per-provider runtime state built at startup (for example per-key cooldown slices sized to the key list). `SyncConfig`, which also refreshes newly referenced models, has no caller outside the catalog; only `ApplyConfig` is used, by the control plane for route overrides, where the provider set never changes.

**Decision: reload in two phases.** Phase 1 (this item) reloads everything except the provider set. Phase 2 (WI-02b) reconciles providers live.

**Acceptance criteria**
- `SIGHUP` and `POST /admin/v1/reload` both call `Manager.Reload`, which loads the file with the real environment (not `-allow-missing-env`), validates it, and commits through the control plane's commit function (WI-08b), never by calling `SwapConfig` directly. Supports `expected_version` and `dry_run`.
- On any error, the old config stays active, the HTTP call returns the validation error, and the audit log records a rejected reload.
- A successful reload becomes a new version in the control plane's history, visible in `GET /admin/v1/state`, with a digest of the loaded file. **The rollback endpoint restores overrides only, never an old base config or key set** (decided), so a reload is undone by editing the file and reloading; `reset_to_startup` means "clear overrides, keep the loaded file".
- Existing overrides are re-applied to the new base; any that no longer apply are dropped with an audit entry and `marv_overrides_dropped_total{reason}`. The response and audit entry list changed sections, dropped overrides, and routes where an override **masks** a changed file value.
- `baseCfg` in the Manager becomes an atomic pointer; a `-race` test reloads while `UpdateRoute`, `Drain`, rollback and expiry run.
- Sticky sessions, response-state pins, drains and route overrides survive a reload; a test reloads while a request is streaming and the stream completes.
- **Default-deny allowlist (decided).** Phase 1 reloads only `virtual_keys`, `routing` and `virtual_providers`, plus any further section a test proves is read live. A difference in **any other section, including `providers`, rejects the whole reload**, names the sections, and says a restart is required; nothing is partly applied. New config sections are restart-required until added to the allowlist.
- Settings that cannot change live (listen addresses, TLS certificate paths, proxy transport settings, the provider set) are listed in the response as "requires restart", never silently ignored. `SwapConfig` documents that transports, mux and catalog are not rebuilt, so the allowlist is tested section by section. Known so far: the circuit breaker is built once from `cfg.CircuitBreakers` at startup and the session store is sized at startup, so those are restart-required. The first task is a test that reloads a change in each remaining section and records which take effect, which decides whether any more belong on the allowlist.
- Mixed-state key checks (roadmap 12) hook in here later, so the reload path validates through a single function.
- Documented in `docs/admin.md`.

**Design for the base-config problem (review finding R1; [design/store-interfaces.md](design/store-interfaces.md) section 4G).** The control plane rebuilds every effective config from its own startup copy (`baseCfg`) plus the live overrides, so a direct `SwapConfig` would be undone by the next override, rollback or expiry. Reload therefore goes through the Manager as a fifth client of the commit function. Decided: rollback never restores an old base or keys (restoring one would re-enable a revoked key); a default-deny allowlist; and WI-02 sequenced after WI-08b.

**Risks.** The section-by-section classification above is the main unknown; `circuit_breakers` in particular may be read from the live snapshot or captured at startup. Rejecting any provider change is deliberately conservative: adding a new local box then needs a restart until WI-02b.

## WI-02b. Live provider reconciliation (roadmap 2, phase 2). Size L, unscheduled

**Scope.** Let a reload add, remove and change providers without a restart.

**What it needs.** Make the catalog's provider map copy-on-write (an atomic pointer, or a lock on every read, since it is read unlocked today); rebuild a provider's runtime when its config changes while **keeping health, quarantine and cooldown state for unchanged providers**; stop probing a removed provider and drop its entries; rebuild the proxy transports and classifier client for changed endpoints or TLS settings (WI-04); and decide what happens to in-flight requests to a removed provider (let them finish).

**Acceptance criteria (when scheduled).** Adding a provider makes its models routable within one discovery sweep; removing one returns a clear routing error and leaves in-flight requests untouched; changing keys preserves other providers' state; a `-race` test reloads while requests stream.

**Why unscheduled.** Audience B changes providers rarely, and a restart already works. Revisit if restarts become painful once sessions and counters are durable (WI-09).

---

## WI-03. TLS on the listeners (roadmap 4, part 1). Size S

**Scope.** Optional TLS for the data listener and the admin listener, each with its own certificate.

**Acceptance criteria**
- `server.tls` and `server.admin_tls` with `cert_file` and `key_file`; unset means plain HTTP as today.
- Certificate and key are re-read by file modification time, and on SIGHUP once WI-02 exists, without dropping existing connections, via `tls.Config.GetCertificate`.
- Validation fails on an unreadable or mismatched pair. TLS 1.2 minimum.
- The dashboard's cookie and base-URL logic (which today depends on `X-Forwarded-Proto` and `base_url`) is checked and still correct when marv terminates TLS itself.
- Tests use a generated certificate with an `httptest` client.
- The Helm chart gains optional values for a TLS secret mount.

**Out of scope.** Client-certificate authentication (excluded in the roadmap review), ACME.

---

## WI-04. Upstream TLS settings (roadmap 4, part 2). Size M

**Scope.** Per-provider `endpoint.tls` with a custom CA file and an optional client certificate and key, so local servers behind an internal CA work. Today upstream calls use the system trust store only.

**Motivation caveat (from review).** All four providers in `configs/real-world.yaml` use plain `http://`, so nobody in the current audience needs an internal CA yet. Confirm demand before starting.

**Why M.** Four upstream-facing HTTP clients must share the setting: the proxy's stream and non-stream transports (`internal/proxy/proxy.go`), the catalog probes (`internal/catalog/catalog.go`) and the classifier client (`internal/router/classifier.go`). One per-provider transport builder, used by all four, is the design.

**Acceptance criteria**
- `endpoint.tls.ca_file`, `client_cert`, `client_key`. There is **no** skip-verify option.
- All four clients honour the setting; a test provider behind a private CA works for discovery, health probes, classification and inference.
- Validation rejects an unreadable file, and a client cert without a key (or the reverse).
- Changing these settings is reported as "requires restart" by WI-02 unless transports are rebuilt (decide which; restart-required is acceptable for now).
- Documented in `docs/local-providers.md`.

---

## WI-05a. Always-on attempt tracking (roadmap 5 and 21). Size S

**Scope.** `UpstreamAttempt` records exist but are collected only when OTLP export is on and the request is sampled (`tracingAttempts` in `internal/telemetry/attempts.go`). Count attempts, the fallback index and the fallback reason for every request, independent of tracing, with span export unchanged.

**Acceptance criteria**
- Attempt count, fallback index and reason are available on the decision record for untraced requests.
- No change to exported spans for traced requests.
- A benchmark shows no meaningful per-request allocation increase on the untraced path (no hard threshold until measured).
- Item 21's outcome aggregation and WI-05's headers both read from it.

---

## WI-05. Attempt and fallback response headers (roadmap 5). Size S

**Scope.** Expose the attempt data that already exists (`UpstreamAttempt` in `internal/telemetry/attempts.go`) in response headers.

**Acceptance criteria**
- `X-Marv-Attempts` (total upstream attempts) and `X-Marv-Fallback-Index` (position of the serving target in the plan) on every inference response, alongside the existing `X-Marv-Model`, `X-Marv-Route` and `X-Marv-Request-ID`.
- Headers carry no content and no upstream error text; values are integers only.
- Present on streaming responses (set before the first byte) and on error responses.
- No new setting: like the existing `X-Marv-*` headers (`setMarvHeaders` in `internal/proxy/proxy.go`), they are always set.
- Test covers: first-try success, success after retry (WI-01), success after fallback.

---

## WI-06. GenAI-convention metrics (roadmap 5). Size M

**Scope.** Add OpenTelemetry GenAI-named metrics (`gen_ai.client.token.usage`, `gen_ai.server.time_to_first_token` and the operation-duration equivalent) alongside the existing `marv_*` metrics. Audit found no `gen_ai` names anywhere in the code.

**Acceptance criteria**
- New series are **added**; no existing `marv_*` metric or label is renamed or removed (dashboards and alerts keep working).
- Label cardinality stays config-bounded; nothing a client sends becomes a label, and virtual-key IDs are not labels (see WI-10).
- A short mapping table in `docs/observability.md` from `marv_*` to GenAI names, with the convention version targeted (the conventions are still evolving; pin the version).
- Spans from `internal/telemetry/otlp.go` use the matching `gen_ai.*` attributes where they exist.

**Risks.** The GenAI conventions change between releases; keep the mapping in one file.

---

## WI-07. Body fields in CEL rules (roadmap 6). Size S, unscheduled

**Scope.** `headers`, `virtual_key`, `model`, `local_only` and `dialect` are already available to routing rules. Add body-derived fields (for example Anthropic `metadata`, OpenAI `user`) **only when a real rule needs one.**

**Acceptance criteria (when scheduled)**
- Fields are read-only, typed, and absent fields evaluate to empty rather than erroring.
- A test proves no new field can change the `local_only` result or bypass `force_local_only`.
- Header keys are case-normalised and the list is documented in `docs/routing.md`.

---

## WI-08. Store interface hardening (roadmap 15(a)). Size M (5 to 7 days)

**Scope (revised after reading the call sites; full reasoning in [design/store-interfaces.md](design/store-interfaces.md)).** Prepare `internal/store` for durable and shared backends without changing behaviour. The original plan, a context and error return on all four interfaces, would put I/O under the circuit breaker's mutex (`DrainStore` is called inside the admission check) and push error handling into about 20 call sites. Instead: hot-path interfaces stay error-free and gain a context, a separate `Backend` interface (context and errors) is what Postgres and Valkey implement, and one adapter per store owns timeouts, error-to-miss conversion and metrics. `DrainStore` is unchanged and stays the in-memory read model. The control-plane changes (durable commit path, drain persistence) are WI-08b.

**Acceptance criteria**
- `SessionStore` and `ResponseStateStore` gain a context and `Approx()` (replacing `Len()`); `DrainStore` and `OverrideStore` are unchanged in-memory read models. `Backend` interfaces and per-store adapters exist; the memory implementations remain and behave identically, and `NewMemory` still builds a pure-memory store.
- `internal/store/storetest` is a conformance suite (expiry, overwrite, delete, bounds, `-race` concurrency, cancellation, `Prune` deleting expired rows and then the oldest over a cap, `LoadRecent` ordering and limit) run against the memory implementations now and against Postgres in WI-09. The session and response-state `Backend` interfaces include `LoadRecent` and `Prune` (design, retention section, decided).
- The response-state adapter reads through to the backend on a memory miss with a 50 ms timeout (decided); the session adapter does not.
- Session and response-state backend errors become misses and dropped writes; both use a bounded drop-oldest writer. Counters `marv_store_errors_total{store,op}` and `marv_store_queue_dropped_total{store}` exist with fixed-enum labels.
- Three P1 tests: a non-local session pin is refused for a `:local-only` request even if the backend returned it; a response-state target outside the requested model's route tree is not honoured; a backend failure never routes a `:local-only` request to a non-local target.
- The existing store, router, proxy and control tests pass apart from signature updates, and a `FaultyBackend` test double (latency, errors, hangs) drives the adapter tests.
- `CommitSessionPin` (`internal/router/router.go:694`, three callers in `proxy/proxy.go`) takes a context, a signature change rather than a mechanical edit. The response-state back-fill for the previous response uses a new `SetIfAbsent` (proposed, design 4I).
- Asynchronous writes use a context detached from the request, with their own timeout, so a client disconnect cannot cancel a persistence write (`rememberResponsesState` runs after the response is relayed and does a get-then-set).
- A benchmark shows the adapters add no meaningful overhead on the memory-only path (no hard threshold until measured).
- No new dependency.

**Why M.** About a dozen mechanical call-site changes plus the adapters, the conformance suite and the fault-injection tests.

**Why first.** It gates WI-08b, WI-09, and WI-13.

---

## WI-08b. Durable commit path in the control plane (roadmap 15(a)). Size L (9 to 13 days; raised after the second review)

**Scope.** Restructure `internal/control/manager.go` so every durable mutation commits through one function, writes the backend without holding `m.mu`, and cannot leave memory and the backend disagreeing. Design in [design/store-interfaces.md](design/store-interfaces.md), sections 4 and 5. Behaviour with the memory backend is unchanged, apart from `State()` no longer mutating.

**Acceptance criteria**
- `Router.SwapConfig` is split into `PrepareConfig` (validate and compile, no side effects) and `CommitConfig(prepared, version)` (publish under the Manager's version; cannot fail); `SwapConfig` remains only as a test helper, so no production code computes `prev.Version + 1` outside the Manager. `Catalog.ApplyConfig` and the in-memory override replace stay infallible. The Manager's `m.version` is the single version authority and `bumpVersionFromRouterLocked` is removed (design 4H, decided).
- `UpdateRoute`, `Rollback`, the expiry purge, `Drain` and `Undrain` all commit through one function under `persistMu`. Lock order is `persistMu`, then `m.mu`; `m.mu` is never held across I/O; for `UpdateRoute`, `persistMu` is taken only after the unlocked upstream verification.
- **Versions, history and audit (design 4H, decided):** every state change is one `ControlBackend.Commit` carrying the new version, a history row and the audit entry, with compare-and-set on the persisted version; at boot the persisted version, history and audit are restored, so version numbers never repeat across restarts; dry-run and rejected entries use best-effort `AppendAudit`; `state.audit_retention` (default 90 days) is enforced by `Prune`. Tests: version numbers continue across a restart; a stale `expected_version` from before the restart never matches a different state; two instances on one database cannot both commit (`ErrVersionConflict`); rollback to a pre-restart version works; a state change with no audit row, or the reverse, cannot be observed after a crash.
- **Overrides:** the backend write comes after prepare and before any in-memory change. A failed write returns an error with nothing applied, and a fault-injection test proves memory, catalog and router are all unchanged. No compensating write exists.
- **Drains** (section 5 of the design): `Drain`, `Undrain` and rollback's `ClearDrains` commit through `ControlBackend` before applying to the breaker. A new `CircuitBreaker.InstallDrain(DrainEntry)` installs a finished entry, used both live (the Manager computes the timestamps before the write) and at boot, so persisted timestamps are kept; at boot unexpired drains are installed before the listeners start. `ControlBackend.Prune` runs at boot and hourly. Tests: a failed `Commit` applies nothing; undrain then restart never resurrects the drain; a drain survives restart with its original expiry; an expired drain is not restored.
- **Expiry:** applied in memory first, then persisted best-effort with a latest-wins retry; an expired override is never kept live because a write failed, and boot ignores expired rows.
- **`State()` is read-only:** it filters expired overrides from its view and never purges or writes. A test with a hung backend shows `State()` returns promptly while a mutation is stuck on a slow write.
- **Boot:** overrides load from the backend, expired and no-longer-applicable ones are dropped with an audit entry and `marv_overrides_dropped_total{reason}`, the rest are applied through prepare and commit, and the cleaned set is written back.
- **Rollback with `clear_drains`:** the override set and the drain removals travel in one `Commit`, so they succeed or fail together and memory and backend agree at every point.
- `-race` tests run concurrent `UpdateRoute`, `Drain`, `Rollback` and expiry against a `FaultyBackend`.
- **A `ControlBackend` conformance suite and a transactional fake.** The memory `ControlBackend` makes `Commit` a no-op, which cannot test compare-and-set, atomicity or version continuity, so this item adds a `ControlBackend` suite in `internal/store/storetest` and a compare-and-set-enforcing in-memory fake that models one transaction and a persisted version. The same suite runs against Postgres in WI-09. Tests: two instances on one fake produce a conflict for one; version numbers continue across a simulated restart; a state change without its audit row, or the reverse, is never observable after a simulated crash.
- **Proposed in design section 4I (awaiting your decision):** a version exists only once committed, so expiry applies in memory without bumping the version and then commits with retry, and every reload commits; ambiguous commits are resolved with `ControlBackend.ReadVersion`; a conflict returns a distinct `ErrBackendConflict` as HTTP 503 and re-loads and reconciles; the response-state back-fill uses `SetIfAbsent`; a failed boot commit refuses to start. Reload calls out any `force_local_only` change.

**Decided in design section 4:** expiry applies in memory first and persists best-effort; `State()` is read-only; stale overrides are dropped at boot with an audit entry. Reload (review finding R1) is designed in section 4G as a client of the same commit function and is implemented in WI-02, which depends on this item.

---

## WI-09. Postgres backend (roadmap 15(b)). Size L

**Scope.** An optional Postgres store behind the WI-08 interfaces, with migrations, plus the first durable data, through `ControlBackend` (design 4H): route overrides, drains, the control-plane version counter, rollback history and the audit log (all in memory and capped today).

**Acceptance criteria**
- `state.postgres` config with a DSN from `${env.VAR}`, pool settings, and a `local: true|false` declaration (store locality rule, roadmap 15). Content is never written to a store not declared local; this work only writes metadata.
- Response-state tables (and session tables, created only when enabled) with `updated_at` and `expires_at` indexes; `Prune` at boot and every 10 minutes with `marv_store_pruned_total{store,reason}` and `marv_store_rows{store}`; default row caps of 500,000 response states and 100,000 sessions; boot loads only the newest N rows per store (N equal to the memory cap). Sessions persist only with `state.stores.sessions: postgres` (decided).
- A `ControlBackend` implementation whose `Commit` is one transaction (version, history row, audit entry, and the override or drain change) with compare-and-set on the stored version, passing the `ControlBackend` conformance suite from WI-08b, plus a test that two connections committing concurrently produce `ErrVersionConflict` for one of them.
- Migrations embedded in the binary and applied with a version table; a `marv -migrate` mode and a startup check that refuses to run against a newer schema.
- Overrides, drains and audit entries persist across restart. **Boot policy (decided):** with `state.postgres` configured but Postgres unreachable, marv retries for `state.connect_timeout` (default 30 s) and then **fails closed only for drains, overrides and database-mode keys**, exiting non-zero with an error naming the host. Sessions, response states and the ledger do not block startup: they start empty or in memory and catch up when the database returns. A deployment with no `state.postgres` is unchanged. After boot, an outage does not stop marv and `/readyz` keeps returning ready (decided); `marv_store_up{store}`, a `store_degraded` field in the admin listener's `/readyz` body and a log line on each transition report it.
- Operational requirements: retention settings for ledger and audit rows, backup and restore notes, a migration-rollback policy (what happens when an older binary meets a newer schema), and a hot-path benchmark showing the adapters add no meaningful overhead on the request path.
- Counters and other hot data are never written on the request path; writes are batched and asynchronous.
- A Postgres service container in CI (the current workflows in `.github/workflows` have none) running the store tests against a real database, in addition to the memory tests.
- Helm chart: optional external DSN secret; no bundled database; `strategy: Recreate` for the single-replica deployment so two pods never overlap on one database (design 4I, proposed).
- New dependency (a pgx-class driver) reviewed against the repository's dependency and licence rules (`renovate.json`, audit workflows).

**Risks.** Migration tooling choice, connection failure behaviour and the CI service are the main unknowns. The ledger tables arrive with WI-13, and key tables with roadmap item 12, not here.

---

## WI-10. Usage accounting and RPM/TPM limits (roadmap 3, part 1). Size M

**Scope.** Count requests and reported tokens per virtual key and model in memory, and enforce request and token rate limits per key. No budgets yet.

**Acceptance criteria**
- Per-key `limits` with requests per minute and tokens per minute; exceeding one returns `429` with `Retry-After` and a body that names the limit, never another key's usage.
- **Missing-usage policy (decided):** a response with no upstream usage counts as a request and adds zero tokens; limits and budgets act only on upstream-reported tokens. Any `internal/tokenest` estimate is stored in a separate `estimated` field and never summed into reported totals.
- Per-key usage is **not** a Prometheus label (key IDs are unbounded in database mode). Usage is exposed through the control plane and dashboard; Prometheus gets only config-bounded labels.
- A count of usage-less responses per key and model, mirroring `marv_token_usage_missing_total`.
- Limits apply to `:local-only` traffic too and never make a local-only request leave the network.
- Limiter state is per replica and in memory; short-window limits reset on restart, and the docs say so. Durable counters and the ledger are WI-13 and get their own backend interface there and in WI-09; WI-08 covers only the four existing stores.
- Tests for window rollover, concurrency, and streaming responses whose usage arrives only at the end (count when the usage arrives; document that a stream can overshoot a TPM limit by its own size).

---

## WI-11. Price schema and cost (roadmap 3, 5 and 10). Size S

**Scope.** An optional per-model price (input, output, cached-input per million tokens) in provider or model config, computing cost from reported usage.

**Acceptance criteria**
- Prices are optional; models without a price report no cost and local models cost nothing by default.
- Cost is computed only from upstream-reported tokens (same policy as WI-10).
- Cost appears in decision logs and a config-bounded `marv_cost_total{upstream_provider,upstream_model}` counter.
- One schema, shared with roadmap item 10 (cost-aware selection) and WI-13 (budgets), documented once in `docs/cloud-providers.md`.
- Validation rejects negative prices.

---

## WI-12. `group` label on keys (roadmap 3, part 3). Size S

**Scope.** An optional free-form `group` on `virtual_keys`, for aggregating usage and limits across several keys. The smallest slice of team identity.

**Acceptance criteria**
- `group` accepted and validated (length and character set), carried into the auth result and decision log.
- Aggregation by group in the usage views from WI-10; a group-level limit is out of scope here (roadmap 22).
- A bounded `group` Prometheus label is allowed, because groups are config-defined in file mode. In database mode it is not, to avoid unbounded cardinality, until the group set is itself bounded.
- No behaviour change when unset.

---

## WI-13. Budgets and durable ledger (roadmap 3, part 2). Size L

**Scope.** Per-key budgets with reset windows, enforced on reported usage and cost, and a durable usage ledger in Postgres so budgets survive restarts.

**Acceptance criteria**
- Per-key budget (cost and/or tokens) with a reset window (hour, day, week, month) and an alert threshold; exceeding it returns `429` with a clear error. Requests with no price or no reported usage are counted, not charged (WI-10 policy).
- The ledger records per key, model and time bucket: requests, reported tokens, estimated tokens (separate), cost, and the number of usage-less responses. Rows hold no prompt or response content.
- Counters stay in memory and flush in batches; a crash loses at most the last flush interval, which is documented and configurable.
- After restart, budget state is rebuilt from the ledger. A test restarts a replica mid-window and the budget is enforced against the persisted total.
- Behaviour when Postgres is unavailable is configurable per budget (fail open or fail closed). Budgets are enforced identically for `force_local_only` keys, with no softer treatment. At boot the ledger does not block startup (see WI-09): counters run in memory and flush when the database returns.
- The control plane can read usage and budget state; writing budgets is part of roadmap item 12 (database mode) and is not required here.

**Needs** WI-09 (Postgres and CI service), WI-10 (counters) and WI-11 (prices).

---

## Suggested order and parallel lanes

Four lanes can run in parallel; the order inside a lane matters.

| Lane | Order | Notes |
|---|---|---|
| Reliability | WI-01, then WI-05 | WI-05 is only meaningful once retries exist. |
| Operations | WI-03 and WI-04 first; WI-02 after WI-08b | WI-03 reloads certificates by file modification time and does not need WI-02. WI-02 needs WI-08b's commit function (decided; see design section 4G). |
| State | WI-08, then WI-08b, then WI-09, then WI-13 | WI-08 is the gate for everything durable; WI-08b changes how the control plane commits and must land before the Postgres backend is used. |
| Accounting | WI-11 and WI-12 first (S each), then WI-10, then WI-13 | WI-10 only needs memory, so it can start before WI-09 lands. |

WI-06 (GenAI metrics) has no dependency and fits any gap. WI-07 stays unscheduled until a rule needs it.

**A reasonable first slice (about 2 to 3 weeks):** WI-11, WI-12 and WI-03 (S each) alongside WI-08 (M) and then WI-08b, each independent and low-risk, followed by WI-01 and then WI-02 (which waits for WI-08b). That clears the interface gate and ships visible features without touching Postgres.

## Open items that affect these

- WI-02: *resolved by reading the code:* `ApplyConfig` does not handle added, removed or changed providers (see WI-02). The reload allowlist is default-deny (decided), so unclassified sections are restart-required until a test proves otherwise.
- WI-04: whether upstream TLS settings can be rebuilt live, or stay restart-required.
- WI-09: migration tool and Postgres driver choice, (`/readyz` during an outage is decided: it stays ready).
- WI-10 and WI-13: whether a budget breach on a `force_local_only` key should ever be softer than on other keys (suggestion: no, keep budgets uniform).
- All five design findings from the independent review (R1 to R5) are resolved; see [design/store-interfaces.md](design/store-interfaces.md#11-review-findings). A second review's findings are proposed in design section 4I.
