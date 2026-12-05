# Design: store interfaces for durable state (WI-08)

**Status:** draft for review. Covers WI-08 and prepares WI-09 (both in [work-items-now.md](../work-items-now.md)) (Postgres) and roadmap 15(c) (Valkey). Read from `internal/store` and its callers on 2026-12-05.

## 1. What the code does today

`internal/store` holds four memory-only interfaces. Its package comment says the interfaces are shaped so "a persistent or shared backend could be slotted in later without touching their call sites". Reading the call sites shows that is not true for three of the four.

| Store | Callers | How it is called | Problem for a network backend |
|---|---|---|---|
| `SessionStore` (sticky pins) | `router/router.go:535` (Get), `:701` (Set) | On **every** routed request, in the request path | A slow or failing backend would add latency to, or fail, every request. |
| `ResponseStateStore` | `proxy/responses_state.go:38` (Get, in `lookupResponsesState`, called from `proxy.go:319`) and `:169-190` (`rememberResponsesState`: six store calls in all, including a get-then-set read-modify-write) | Get on each `/v1/responses` continuation; the writes run **after the response has been relayed** and take no context today | Same as sessions, on the Responses path. |
| `DrainStore` | `router/breaker.go:259,267,274,285` | **Under the circuit breaker's mutex**, in the admission check (the file says this keeps "drain checks atomic with admission") | Network I/O while holding the breaker lock would stall every admission decision. |
| `OverrideStore` | `control/manager.go:216,245,364,372,507,537,579,581,592,662` | `Load` returns a shared map that callers must not mutate; `Replace` swaps the whole set, all under the manager's mutex | Both stay in-memory and infallible; durable writes go through `ControlBackend` (section 4). |

Also: `Len()` on sessions and response states is called by the Prometheus collector (`router/metrics.go:144`) and the dashboard (`dashboard/snapshot.go:60`, `control/manager.go:669`). An exact count over a network store is a scan on every scrape.

Two safety properties already exist and must be preserved: a session pin is re-validated against the current snapshot and `:local-only` before use (`validateStickyPin`, which refuses a non-local pin when `localOnly`), and a Responses-state target must be inside the requested model's route tree (`virtualModelRoutesTo`).

## 2. The roadmap's plan, and why it changes

The first roadmap draft said: add `context.Context` and an `error` return to all four interfaces. Applied literally that:

1. puts a context and possible I/O **under the breaker mutex**, and
2. makes about 20 call sites each decide what an error means, which will be done inconsistently.

**Revised approach: memory serves, a backend persists, and error policy lives in one place.**

- The interfaces the router, proxy and control plane use stay small, synchronous in spirit and **error-free**. They gain a `context.Context` where a call can wait, and nothing else.
- A separate **backend** interface (context and errors) is what Postgres or Valkey implements.
- One **adapter per store** joins them. It owns the timeout, the error-to-miss conversion, the metrics and the degraded-mode behaviour. Call sites never see an error.

This keeps the hot path fast and failure-tolerant by construction, and gives WI-09 a clear, small target.

## 3. Interfaces

Sketch only; names are open to review.

```go
// Used by router, proxy, control plane. Best effort: a backend problem is a miss or a dropped write.
type SessionStore interface {
    Get(ctx context.Context, key SessionKey) (SessionPin, bool)
    Set(ctx context.Context, key SessionKey, pin SessionPin)
    Delete(ctx context.Context, key SessionKey)
    Approx() int // replaces Len(): never does I/O; exact for memory, local view otherwise
}
// Same shape for ResponseStateStore (Get, Set, Approx).

// DrainStore and OverrideStore are UNCHANGED (synchronous, no context, infallible). They stay
// the in-memory read models. DrainStore is called under the breaker lock. Everything the
// control-plane Manager makes durable goes through ControlBackend below, written by the Manager
// itself, outside the breaker and before the in-memory change (sections 4 and 5).

// Implemented by Postgres (WI-09) and, later, Valkey. May fail.
type SessionBackend interface {
    Get(ctx context.Context, key SessionKey) (SessionPin, bool, error)
    Set(ctx context.Context, key SessionKey, pin SessionPin) error // upsert; row expires at UpdatedAt + TTL
    Delete(ctx context.Context, key SessionKey) error
    LoadRecent(ctx context.Context, n int) ([]SessionEntry, error) // unexpired, newest first; boot warm-up
    Prune(ctx context.Context, now time.Time, maxRows int) (PruneResult, error) // expired rows, then oldest over maxRows
}
type ResponseStateBackend interface { /* same shape, with ResponseStateEntry, plus SetIfAbsent (4I) */ }
// Everything the control-plane Manager persists, behind one atomic commit (section 4H).
// Implemented by Postgres (WI-09). A memory implementation makes Commit a no-op.
type ControlBackend interface {
    Load(ctx context.Context) (ControlState, error)   // boot, before the listeners start
    Commit(ctx context.Context, c Commit) error        // atomic: one transaction in Postgres
    ReadVersion(ctx context.Context) (uint64, error)   // cheap; used to resolve an ambiguous commit (4I)
    AppendAudit(ctx context.Context, e AuditEntry) error // entries that change no state; best effort
    Prune(ctx context.Context, p PruneSpec) error      // expired rows, old history, audit retention
}
type ControlState struct {
    Version   uint64
    Overrides map[string]RouteOverride
    Drains    []DrainEntry              // unexpired only
    History   []VersionRecord           // most recent 50
    Audit     []AuditEntry              // most recent 500
}
type Commit struct {
    ExpectedPersistedVersion uint64     // compare-and-set; ErrVersionConflict if the stored version differs
    NewVersion               uint64
    ConfigDigest             string    // reload only (4G); stored on the history row
    Audit                    AuditEntry
    History                  VersionRecord  // always recorded, including for drain changes
    Overrides                *map[string]RouteOverride // non-nil when the override set changes
    DrainSave                *DrainEntry
    DrainRemove              []string
}
```

Adapters, one per store:

| Adapter | Reads | Writes |
|---|---|---|
| Sessions | Memory only by default (see "Retention" below). When persisted: memory first, with no read-through on a miss unless the backend is shared (Valkey). | Memory immediately; the backend write is asynchronous through a bounded queue. A full queue drops the oldest write and counts it (decided). |
| Response states | Memory first. **On a miss, read through to the backend** with a short timeout (default 50 ms, configurable); an error or timeout is a miss. | Same as sessions: memory immediately, asynchronous bounded queue, drop oldest. |
| Drains | Memory only, always. | Not an adapter write. `Manager.Drain` and `Manager.Undrain` call the backend **synchronously, before** the drain is applied to the breaker, and return an error to the admin caller if it fails (see "Drain persistence" in section 5). |
| Overrides | `Load` from memory. | Not an adapter write: `Manager` commits overrides through `ControlBackend.Commit` before applying them in memory (section 4). |

With a single replica, Postgres is the durable copy for overrides, drains, versions and audit, so none of those read through at request time. Response states are the exception: the memory store holds only 50,000 of them, the upstream keeps a state for 30 days, and an evicted entry would silently break a later continuation, so a miss reads through (see Retention below). Sessions are not read through, because every first turn of a conversation misses by design.

### Retention, eviction and boot loading (decided; resolves review finding R5)

**The problem.** The memory stores are bounded: sessions at 10,000 entries (45-minute TTL) and response states at 50,000 (30-day TTL), both LRU, with expiry applied lazily on `Get`. A backend that only receives `Set` never learns about evictions or expiry. It would grow without limit and hold rows nothing can read, and the design text "memory is the full working set, loaded at boot" was wrong once the memory cap is smaller than the table.

**Design.**

1. **The backend owns retention by time and by size, not by mirroring evictions.** Every row carries `updated_at` and `expires_at` (`UpdatedAt` plus the store's TTL, the same rule as memory). Memory evictions are not propagated, because memory is a cache. `Prune(ctx, now, maxRows)` deletes expired rows and then, if the table is still over `maxRows`, the rows with the oldest `updated_at`. It runs at boot and every 10 minutes, and each run reports `marv_store_pruned_total{store,reason}` (`expired` or `over_cap`) and a `marv_store_rows{store}` gauge. Default caps are ten times the memory cap: 500,000 response states and 100,000 sessions, configurable.
2. **Boot loads only the newest N rows.** `LoadRecent(n)` returns the `n` most recently updated unexpired rows, with `n` equal to the memory store's cap (10,000 and 50,000), so the in-memory set at boot is exactly what the LRU would have kept. Boot never loads a whole table.
3. **Response states read through; sessions do not.** On a memory miss the response-state adapter asks the backend (50 ms timeout, error means miss) and, on a hit, repopulates memory. This is what keeps a continuation working after its entry was evicted, which is the failure that matters: the upstream still holds the state and marv would otherwise route the continuation to the wrong place. It also covers a restart, since the warm-up is capped. Sessions never read through on a single replica, because a miss is the normal first turn; they would read through only with a shared Valkey backend and several replicas.
4. **Sessions are not persisted by default.** A pin expires after 45 minutes, so persistence only helps across a restart, and it costs a write per turn on the hottest path. The default is memory; operators can turn it on with `state.stores.sessions: postgres`. Response states, overrides, drains, versions and audit persist by default when `state.postgres` is set.
5. **Conformance.** The shared suite (WI-08) gains tests for TTL expiry, `Prune` over the cap deleting the oldest rows first, and `LoadRecent` ordering and limit, and runs against every backend.
6. **Privacy (P1).** Rows hold the virtual-key ID, base model, a hashed session ID, target IDs and key fingerprints: routing metadata only, so the store-locality rule permits a non-local database.

**Choices for R5 (all decided)**
1. **Retention in the backend contract:** `expires_at` on every row, and `Prune` removing expired rows and then the oldest over a cap (default 10 times the memory cap), every 10 minutes; memory evictions are not mirrored.
2. **Boot loads only the newest N rows**, N being the memory cap.
3. **Response states read through on a memory miss** (50 ms timeout); sessions do not.
4. **Sessions are not persisted by default**, opt-in with `state.stores.sessions: postgres`.

## 4. Commit path in the control plane (decided; resolves review finding R3)

**Status:** decided, including the three choices at the end of this section.

### What the code does today

Every override mutation follows one shape: compute the next set from `m.overrides`, build the effective config (`baseCfg` plus overrides), validate it, then `catalog.ApplyConfig`, `router.SwapConfig`, and finally `overrides.Replace` (in memory). Three paths do this: `UpdateRoute` (three phases; the middle one runs unlocked because it probes upstreams), `Rollback`, and the expiry purge. Boot applies no overrides today: `NewManager` only reads the router's snapshot version. The expiry purge is reached from a `time.AfterFunc` timer **and** from the start of `UpdateRoute`, `Drain`, `Rollback` and `State()`, all under `m.mu`.

### Problems with writing the database inside that shape

1. Holding `m.mu` across a database round trip makes `State()` and every other mutation wait on Postgres, against the code's own promise that `State()` and `Drain()` never block on slow I/O.
2. `State()` can mutate (it calls the purge), so a plain read could trigger a database write.
3. The expiry timer has no admin caller to return an error to.
4. `catalog.ApplyConfig` runs before `SwapConfig` and is never undone if the swap fails, and a compensating `Replace(previous)` can itself fail.

### Design

**A. One commit function, one mutex for durable mutations.** `UpdateRoute`, `Rollback`, the expiry purge, `Drain`, `Undrain`, and later reload (R1) all commit through a single function. They serialise on `persistMu` (the same mutex as in the drain design, now covering every durable control-plane mutation). Lock order is always `persistMu`, then `m.mu`; `m.mu` is never held across I/O; the router, catalog and breaker locks are leaves.

**B. Make the in-memory commit infallible, so no compensation is ever needed.** Split `Router.SwapConfig` into `PrepareConfig(cfg)` (validate and compile a snapshot; no side effects; can fail) and `CommitConfig(prepared, version)` (publish it under the Manager's version number; cannot fail). `Catalog.ApplyConfig` and the in-memory override replace already cannot fail. The sequence for a mutation is then:

1. Take `persistMu`. (For `UpdateRoute`, only after the unlocked upstream verification, so a slow upstream probe never blocks other mutations behind `persistMu`.)
2. Under `m.mu`: check `expected_version`, compute the next override set (expired entries treated as absent), build and validate the effective config, `PrepareConfig`, and choose `NewVersion = m.version + 1`. Release `m.mu`.
3. **Write the backend**: `ControlBackend.Commit(ctx, c)` with a timeout (`state.write_timeout`, default 2 s): one transaction carrying the new version, the override set, the history row and the audit entry (section 4H). On error, including `ErrVersionConflict`: return it. Nothing in memory, the catalog or the router has changed.
4. Under `m.mu`: `catalog.ApplyConfig`, `CommitConfig(prepared, NewVersion)`, the in-memory override replace, `m.version = NewVersion`, and the in-memory history and audit ring. None of these can fail, so the backend and memory cannot disagree. Release both mutexes.

Because every durable mutation holds `persistMu` from step 1 to step 4, the version cannot change between steps 2 and 4, so there is nothing to re-check and no compensating write.

**C. Expiry: apply in memory first, persist best-effort.** *(Revised by section 4I, proposed: the in-memory apply does not change the version, and the persist step is a normal retried `Commit`.)* An override carries its own `ExpiresAt`, so an expired row in the database is harmless: boot ignores expired entries. The expiry commit therefore applies in memory first (steps 1, 2 and 4, infallible) and then writes the backend with a timeout; if that fails it is logged, counted, and retried later by a latest-wins timer that rewrites the *current* set. There is no admin caller to fail, no stale override staying live past its TTL because a database is slow, and no resurrection risk. Other mutations also persist the pruned set as part of their own write.

**D. `State()` stops mutating.** It returns overrides with expired entries filtered out of the view and never calls the purge; the timer and the next mutation do the real purge. A client can see a router that still carries an expired override for the few milliseconds before the timer fires, which is already true today between the deadline and the next call.

**E. Boot.** After the catalog and router are built, load overrides from the backend, drop expired ones, then drop any that no longer apply to the current config (a virtual model or class the new file removed). Apply the remainder through the same prepare and commit path, write the cleaned set back if anything was dropped, and record each drop in the audit log with `marv_overrides_dropped_total{reason}`. A dropped override reverts that route to the file's own definition, which is the authoritative, validated config, and `:local-only` rules are immutable here, so dropping is always safe. This is separate from the fail-closed rule: an unreachable database still stops startup (section 5); stale *content* does not.

**F. Rollback with `clear_drains` is one commit.** The override set and the drain removals travel in the same `Commit`, so they succeed or fail together and the earlier partial-failure case disappears.

### G. Reload through the Manager (decided; resolves review finding R1)

**The problem.** The Manager rebuilds every effective config as `baseCfg` (its own startup copy) plus the live overrides. A reload that called `Router.SwapConfig` directly would publish a new config the Manager does not know about: `baseCfg` stays old, so the next `UpdateRoute`, rollback or expiry rebuilds from the old base and silently undoes the reload, and live overrides vanish from the router while `OverrideStore` still holds them. `baseCfg` is also read without a lock in places (`validateDrainTarget`), and `control/http.go` reads parts of it once, at route registration.

**Design.** Reload is a fifth mutation through the commit function in A to F, implemented as `Manager.Reload(ctx, req, actor)`. `main` gives the Manager a loader (`func() (*config.Config, error)` that runs `config.LoadFile` with the real environment and rejects placeholder variables), and SIGHUP and `POST /admin/v1/reload` both call `Reload`. It supports `expected_version` and `dry_run` like the other mutations.

1. Take `persistMu`; load and validate the new file outside `m.mu`.
2. **Default-deny diff.** Compare the new config with the current base section by section. Only an explicit allowlist may differ: `virtual_keys`, `routing`, `virtual_providers`, and any further section a test proves is read live from the router snapshot. A difference in any other section (including `providers`, `server`, `control_plane`, `dashboard`, `telemetry`, `circuit_breakers`, and the session store's size settings, which are captured at startup) rejects the whole reload and names the sections that need a restart. New sections stay restart-required until someone adds them to the allowlist.
3. Under `m.mu`: re-apply the existing overrides to the new base. Any override that no longer applies (its virtual model or class was removed, or it fails validation) is dropped with an audit entry and `marv_overrides_dropped_total{reason}`, the same rule as at boot. The effective config is validated and prepared (`PrepareConfig`).
4. **Every reload issues a `Commit`** (new version, history row carrying the loaded file's digest, audit entry, and the override set, which is rewritten even when nothing was dropped), so a reload always has a persisted version and audit row. Hook for roadmap item 12: if the new file defines `virtual_keys` while the database holds keys, the reload is rejected as a mixed state.
5. Commit: `catalog.ApplyConfig`, `CommitConfig`, `baseCfg` replaced, overrides replaced, version bumped, history recorded, audit written. A failure in steps 1 to 4 changes nothing.

`baseCfg` becomes an `atomic.Pointer[config.Config]`, so the unlocked readers stay race-free. The audit entry and the reload response list: the sections that changed, the overrides dropped, the routes whose override **masks** a changed file value (an override still wins over the file until it expires or is cleared, so an operator who edits `route.target` in the file for a model that has an override would otherwise see no effect), and a digest of the loaded file. **Any change to a key's `force_local_only` is called out explicitly**, because the Manager's long-standing guarantee that `:local-only` rules are immutable no longer holds for keys once reload can change them. `dry_run` returns the same report without applying.

**Rollback and "reset to startup".** Version records already store the override set; each reload record also stores the base config's digest for the audit trail. **The rollback endpoint restores overrides only, never a previous base config or key set.** Restoring an old base would re-enable keys that a later reload revoked, which is a security regression, so the file stays the single authority for everything but overrides. Consequences: a reload is not undone by the rollback endpoint (edit the file and reload again); rolling back to a pre-reload version restores that version's overrides on top of the *current* base, dropping any that no longer apply; and `reset_to_startup` is redefined as "clear all overrides, leaving the currently loaded file", which is what it did before the first reload.

**Choices for R1 (all decided)**
1. **Rollback never restores a previous base config or keys** (above), so reload cannot be rolled back with the rollback endpoint.
2. **Default-deny allowlist** for the sections reload may change, rather than a denylist of known restart-required sections.
3. **Sequencing:** WI-02 depends on WI-08b, since reload is a client of its commit function. The alternative, shipping WI-02 first under the current lock structure and folding it into the commit function later, delivers reload sooner at the price of reworking it.

### H. Versions, history and audit (decided; resolves review finding R4)

**The problem.** `m.version` starts from the router's snapshot version at every boot, and the history and audit ring start empty. Persisting overrides without persisting these means version numbers repeat across restarts, so a client's pre-restart `expected_version` could match a different state; `rollback to_version` cannot reach pre-restart versions; and an audit log in the database could record two different changes under the same version. The code also keeps two counters in step (`m.version` and the router snapshot's `Version`, reconciled by `bumpVersionFromRouterLocked`).

**Design.**

1. **The Manager's version is the single authority.** `Router.CommitConfig(prepared, version)` takes it from the Manager instead of computing `prev.Version + 1`, and `bumpVersionFromRouterLocked` goes away. Drains and overrides both bump it, as today.
2. **One atomic `Commit`.** The new version, the history row, the audit entry and the state change (override set, drain save or removals) are written in one transaction through `ControlBackend` (section 3). This replaces the separate drain and override backends, since both are written only by the Manager. `Commit` also carries `ExpectedPersistedVersion`, a compare-and-set: the transaction updates the stored version only if it still equals the Manager's previous version, and otherwise fails with `ErrVersionConflict`. That catches a second marv process writing to the same database, for example the overlap during a Kubernetes rolling update, instead of letting two instances interleave versions. The losing instance returns an error naming the cause; it does not retry silently. *(Recovery and the error type are revised by section 4I, proposed.)*
3. **Boot.** `Load` returns the persisted version, overrides, unexpired drains, the last 50 history rows and the last 500 audit rows. `m.version` is set to the persisted version (or to the router's initial 1 on an empty database), and the in-memory history and audit ring are warmed from the rows. Reapplying persisted state is not a mutation, so the version does not change; only if boot drops an override or purges an expired one does it commit a new version with an audit entry (sections 4E and 4C).
4. **History** (rollback targets) is persisted, capped at 50 by `Prune`, so `rollback to_version` works across restarts. Rollback still restores overrides only (section 4G).
5. **Audit.** Entries for state changes are inside the `Commit`, so a persisted version always has its audit row and vice versa. Entries that change no state (dry runs, rejected mutations, rejected reloads) go through `AppendAudit`, best effort on a bounded drop-oldest queue like the other writers (`marv_store_queue_dropped_total{store="audit"}`). The existing `control_audit` log line is unchanged and stays the always-on record. Retention is `state.audit_retention` (default 90 days), enforced by `Prune`. `GET /admin/v1/audit` keeps serving the in-memory ring (the last 500, warmed at boot); older rows are reachable in the database, and an API for paging them is out of scope here.
6. **Memory-only deployments** use a memory `ControlBackend` whose `Commit` is a no-op, so versions behave exactly as today within a process.
7. **Privacy (P1).** History rows hold override sets and audit rows hold target names, reasons and the caller-asserted actor: routing metadata only, no prompts, so the store-locality rule allows a non-local database.

**Choices for R4 (all decided)**
1. **One `ControlBackend` with an atomic `Commit`**, replacing the separate drain and override backends (and keeping `DrainStore` and `OverrideStore` as unchanged in-memory read models).
2. **The Manager's version is the single authority**, persisted and restored at boot, with `CommitConfig(prepared, version)`.
3. **Compare-and-set on the persisted version** in every commit, so a second instance on the same database fails loudly.
4. **Audit:** atomic with state changes; best-effort for dry-run and rejected entries; 90-day default retention; the API keeps serving the last 500 from memory.

### Choices (all decided)

1. **Expiry (C):** apply in memory first and persist best-effort. An expired override is never kept live because a database write failed.
2. **`State()` is read-only (D).** A small behaviour change, accepted, so a read never writes.
3. **Stale overrides are dropped at boot (E)** with an audit entry, rather than refusing to start.

### I. Version drift, conflicts and expiry (proposed; resolves second-review findings)

A second independent review found that sections 4C, 4D and 4H.2 interact badly. This section changes them; where it conflicts with those sections, this one wins once accepted.

**1. The compare-and-set can wedge a healthy instance.** `Commit` succeeds only when the stored version equals the Manager's previous version, but three paths move the in-memory version without a successful `Commit`: the expiry path (applied in memory, persisted best-effort, section 4C), a reload that dropped nothing (it bumped the version but wrote only when something was dropped), and a commit whose 2 s timeout fires after Postgres has already committed. After any of them every later commit fails until a restart. The expiry persistence loop ("rewrite the current set") also has no defined version.

*Proposed:*
- **A version exists only once it is committed.** Expiry applies in memory under `m.mu` alone: no `persistMu`, no I/O, and no change to `m.version`. A latest-wins persist loop then takes `persistMu`, re-reads the current in-memory state, and issues a normal `Commit` with `NewVersion = m.version + 1`, retrying with backoff until it succeeds; it does nothing if the state is already persisted (for example because another mutation wrote the pruned set first). Memory is applied immediately, so an expired override is never kept live; the version number simply follows the write.
- **Every reload commits** (section 4G, step 4), so nothing bumps a version without a write.
- **An ambiguous commit is resolved by reading back.** On a timeout or connection error after the request was sent, the Manager calls `ControlBackend.ReadVersion`: if the stored version equals `NewVersion` the commit happened and memory is applied; if it equals the previous version it did not and the error is returned; anything else is a conflict (below).

**2. Conflicts need recovery and the right error.** In a rolling-update overlap the old pod can commit a drain at version N+1 and acknowledge it, while the new pod loaded version N and never applies it; every later mutation on the new pod then conflicts, and `ErrVersionConflict` maps to HTTP 409 (`control/http.go:102,134,152,172`), which clients read as "refresh `expected_version` and retry", so they would retry forever against an unchanged `State()`.

*Proposed:* a distinct `ErrBackendConflict`, returned as **HTTP 503** with a message saying another instance wrote to the same database. On it the Manager re-`Load`s the persisted state and reconciles memory: it applies the persisted overrides and drains through prepare and commit, adopts the persisted version, history and audit, and logs the event with `marv_control_conflicts_total`. The Helm chart sets `strategy: Recreate` for the single-replica deployment so two pods do not overlap in the first place (WI-09).

**3. The dashboard's consistency (section 4D).** The dashboard calls `State()` before `Router.Snapshot()` so a purge has already updated the config it displays (`dashboard/snapshot.go`). With the change in point 1 the in-memory expiry runs from the timer under `m.mu` alone, so the gap between an override's deadline and its removal from routing is timer jitter, not a write timeout. `State()` still only filters expired entries from its view.

**4. Smaller points.**
- **Response-state back-fill.** `rememberResponsesState` back-fills the *previous* response's target with zero tokens (`proxy/responses_state.go:183-190`). If a backend read timed out or memory lacked the entry, that write could overwrite a correct durable row with a wrong one for 30 days. The back-fill uses `SetIfAbsent` (insert, do not overwrite); the primary write for the response just served stays an upsert.
- **A failed boot-time commit** (dropping stale overrides, section 4E) is treated like an unreachable database for overrides: marv refuses to start.
- **Boot re-applies overrides before catalog discovery** (`cmd/marv/main.go`), so their targets are checked statically only, not against the upstream model list. Documented; the first request to a vanished target fails over as usual.
- `Router.SwapConfig` stays only as a test helper; production code uses `PrepareConfig` and `CommitConfig(prepared, version)`, so nothing computes `prev.Version + 1` outside the Manager.

**Choices for decision**
1. **A version exists only once committed.** Expiry applies in memory without touching the version, then commits with the next version (retrying), and every reload commits.
2. **Ambiguous commits are resolved with `ReadVersion`**, treating "stored equals the version I tried to write" as success.
3. **Conflicts return a distinct `ErrBackendConflict` as HTTP 503**, trigger a re-load and reconcile, and the Helm chart uses `strategy: Recreate`.
4. **The smaller points above:** `SetIfAbsent` for the back-fill, refuse to start if the boot commit fails, and static-only checking of overrides at boot.

## 5. Failure policy

One table, implemented only in the adapters.

| Store | Backend read fails or times out | Backend write fails | Backend down at boot |
|---|---|---|---|
| Sessions | Miss: routed as a new session (may reclassify). Never an error to the client. | Dropped, counted. | Start empty; retry in the background. |
| Response states | Miss: the request is routed as if no state were known, which is the existing behaviour for an unknown ID. | Dropped, counted, retried once by the writer. | Start empty; warn loudly, since losing these breaks continuations; retry in the background. |
| Drains | n/a (memory only) | **Returns an error to the admin caller**; nothing applied, because the backend write comes first. | **Refuse to start.** A drain is a safety control, so it must not silently come back empty. |
| Overrides | n/a (memory only) | **Returns an error to the admin caller**; nothing applied. | **Refuse to start.** Starting empty would drop live route overrides. |

Every adapter exports `marv_store_errors_total{store,op}` and `marv_store_queue_dropped_total{store}` (labels are fixed enums, so bounded). A store that fails repeatedly is skipped for a cooldown rather than retried on every request.

**Boot policy (decided): fail closed only for drains, overrides and keys.** If `state.postgres` is configured and Postgres is unreachable at startup, marv retries the connection and the initial load for a bounded window (`state.connect_timeout`, default 30 s, so a database that starts a few seconds after marv in Kubernetes does not cause a crash loop). It then exits non-zero with an error naming the DSN host, **if any of drains, overrides or database-mode keys depend on it**, because starting with those empty would silently lift drains, drop route overrides or reject every key. Sessions, response states and the ledger never block startup: they start empty or in memory, retry in the background and catch up when the database returns (`marv_store_up{store}` shows which are degraded). There is no global `degrade` mode in v1. A deployment with no `state.postgres` is unaffected and stays memory-only.

**Consequence to know about.** When `state.postgres` is set, drains and overrides persist there by default, so an unreachable database at boot still stops marv, `:local-only` traffic included. *Suggested, not decided:* a per-store selection (`state.stores.drains|overrides|sessions|response_states|ledger: postgres|memory`) so an operator who prefers availability over durable drains can keep those in memory, and only database-mode keys, which cannot work without Postgres, are unconditionally fail-closed.

**Runtime policy.** The decision above covers boot. After marv is serving, a Postgres outage does not stop it: stores keep serving from memory, the table's read and write rules apply, and `marv_store_up{store}` goes to 0. **Decided: `/readyz` keeps returning ready during a runtime outage.** On a single replica, failing readiness would take the whole gateway out of rotation whenever the database blips. The outage is visible instead through `marv_store_up{store}`, a `store_degraded` field in the `/readyz` body (status code unchanged; `/readyz` is unauthenticated and served on both the data and admin listeners, so the field appears **only on the admin listener** and the data listener's body stays `{"status":"ready"}`), and a warning log on each transition. `/readyz` still reports not-ready before the initial discovery sweep and initial load complete, as it does today.

**Overflow policy (decided): drop the oldest write.** This applies to the session and response-state writers only. For those, a dropped write loses a pin, which is a miss later. Drains and overrides do not use a queue: both are persisted synchronously by the Manager and return an error to the admin caller on failure.

**Drain persistence (decided; replaces the earlier per-target map and periodic full write).** The review (R2) showed that an asynchronous writer with a periodic full snapshot can resurrect a lifted drain, and that drains were acknowledged before they were durable. Drains are written only by the Manager (`Drain`, `Undrain`, and `ClearDrains` in rollback), so the Manager persists them itself:

1. `Manager.Drain` validates the target (outside any lock, as today), then takes `persistMu`, which serialises every durable control-plane mutation (drains, overrides, rollback, expiry persistence and reload; section 4).
2. Under `m.mu` it checks `expected_version`, computes the entry (`CreatedAt`, `ExpiresAt`) and handles `dry_run`, then releases `m.mu`.
3. It calls `ControlBackend.Commit` (a `DrainSave` change, with the new version, history row and audit entry) with a timeout (`state.write_timeout`, default 2 s). **On error, nothing is applied** and the error is returned.
4. It re-takes `m.mu`, applies the entry to the breaker, bumps the version, records history and the audit entry.

`Undrain` does the same with `DrainRemove`, and rollback's `ClearDrains` is part of the rollback commit (section 4F). `m.mu` is never held across I/O, so `State()` and the dashboard never wait on the database; every other durable mutation (overrides, rollback, expiry persistence, reload) waits on `persistMu`, not only other drains. Because `persistMu` serialises all durable mutations, the version cannot change between the check in step 2 and the apply in step 4, so `expected_version` needs no re-check and no compensating delete. The breaker lock is never taken while `persistMu` is held across I/O, so there is no lock-order problem.

At boot, `Load` runs before the listeners start and each unexpired entry is installed with `CircuitBreaker.InstallDrain`, which keeps the original `CreatedAt` and `ExpiresAt`. The live path uses the same method: the Manager computes `CreatedAt` and `ExpiresAt` before the write (step 2), so it must hand the breaker a finished entry rather than call `Breaker.Drain`, which stamps its own time. Expired rows are ignored on load and removed by `Prune` at boot and hourly. The in-memory `DrainStore` and the breaker's admission logic are otherwise unchanged. The cost: a drain request now takes one database round trip, and a drain cannot be created while Postgres is down (it fails loudly, which is the right behaviour for a safety control).

**Privacy (P1).** The four stores hold routing metadata only: target IDs, class names, floors, key fingerprints (never keys), drain reasons. They carry no prompts or responses, so they may live in a non-local Postgres or Valkey under the store-locality rule in the roadmap. Required tests: (1) a session pin naming a non-local target is refused for a `:local-only` request, even if the backend returned it; (2) a response-state target outside the requested model's route tree is not honoured; (3) a backend failure never makes a `:local-only` request route to a non-local target.

## 6. Conformance suite

Add `internal/store/storetest`, a table of behavioural tests that any implementation of each backend interface must pass: TTL and expiry, overwrite, delete, bounded size, concurrent access under `-race`, and context cancellation. The memory implementations run it now; the Postgres backend runs the same suite in WI-09, and Valkey later. A `FaultyBackend` test double (configurable latency, errors, hangs) drives the adapter tests.

## 7. Call-site changes

| File | Change |
|---|---|
| `router/router.go:535,701` | `Get` gains the request context. The `Set` at `:701` is inside `CommitSessionPin(dec, actualTargetID)` (`:694`), which takes no context and has three callers (`proxy/proxy.go:861,947,1129`), so it becomes a signature change; the write uses a context detached from the request. |
| `proxy/responses_state.go:38,169-190` | `lookupResponsesState` passes the request context. `rememberResponsesState` takes no context today and runs after the response is relayed, so it receives a context detached from the request (own timeout), or a client disconnect would cancel the write. |
| `router/breaker.go` | **One new method**, `InstallDrain(DrainEntry)`, used both live (after the Manager's commit) and at boot, so a drain keeps the timestamps that were persisted. `DrainStore` and the admission logic are unchanged. |
| `control/manager.go` | All durable mutations commit through one function under `persistMu` (section 4); `Drain`, `Undrain` and rollback's `ClearDrains` persist through `ControlBackend.Commit` before applying (sections 4 and 5); `State()` stops purging; `OverrideStore` is unchanged; `Len` becomes `Approx`. |
| `router/metrics.go:144`, `dashboard/snapshot.go:60`, `control/manager.go:669` | `Len()` becomes `Approx()`. |
| `store/store.go` | `Store` gains the adapters and a constructor taking optional backends; `NewMemory` still builds the pure-memory store, so every existing test and the default deployment are unchanged. |

About a dozen non-test call sites change, all mechanical, and the breaker does not change.

## 8. Alternatives considered

- **Context and error on every interface, as in the roadmap.** Rejected: I/O under the breaker lock, and error handling repeated at every call site.
- **Never read through; backends only persist and hydrate at boot.** Simplest, and enough for Postgres on one replica. Rejected as the *only* design because it would force a rewrite of the hot-path interfaces when Valkey and multiple replicas arrive. The adapters here make read-through an addition, not a change.
- **Persist the session store at all?** Decided (R5): no, not by default. Sessions expire after 45 minutes, so durability only helps across restarts, at a write per turn on the hottest path. Opt in with `state.stores.sessions: postgres`.

## 9. Phasing

**WI-08 (interfaces and adapters), size M, 5 to 7 days**
1. **Pure refactor.** Add contexts, `Approx`, the `Backend` interfaces, the adapters wrapping memory-only (no backend), and the conformance suite. No behaviour change; all existing tests pass.
2. **Failure-policy tests** with `FaultyBackend`, including the three P1 tests in section 5.

**WI-08b (control-plane commit path), size M to L, 6 to 9 days**
3. **Prepare/commit split** of `Router.SwapConfig`, the single commit function under `persistMu`, `State()` made read-only, and the overrides, expiry and boot behaviour in section 4.
4. **Drain persistence** (section 5) with the drain tests: a failed `Commit` applies nothing and returns an error; `Undrain` then restart never resurrects the drain; a drain survives a restart with its original `ExpiresAt`; an expired drain is not restored; and a `State()` call is not blocked while a slow write is in flight.

No new dependency, so WI-09 is where the Postgres driver and migrations first appear. Together WI-08 and WI-08b are larger than first estimated (which was S, then M, then 7 to 10 days) because reading the call sites showed the Manager's lock and commit structure had to change, not just the store interfaces.

## 10. Open questions

1. Is a 50 ms read-through timeout the right default, and should it be per store?
2. ~~Writer queue overflow.~~ **Decided:** drop the oldest queued write and count it (`marv_store_queue_dropped_total{store}`) for sessions and response states; never block the producer. Drains and overrides are persisted synchronously by the Manager and have no queue.
3. ~~`state.on_unavailable` setting.~~ **Decided:** no setting. At boot marv fails closed only for drains, overrides and database-mode keys (30 s bounded retry); sessions, response states and the ledger degrade and catch up. See the suggested per-store selection under the boot policy.
4. ~~Is persisting sessions worth the extra rows?~~ **Decided (R5): no, not by default; opt-in per store.**
5. ~~Should a runtime Postgres outage fail `/readyz`?~~ **Decided: no.** `/readyz` stays ready; the outage is exposed through `marv_store_up{store}`, a `store_degraded` field in the body, and a log on each transition.

## 11. Review findings

An independent review of this PR found these design problems. Each was confirmed against the source. All five are resolved (struck through below, with the resolutions in sections 3, 4 and 5).

- ~~**R1. Reload must go through the Manager**~~ **Resolved** in section 4G: reload is a client of the commit function; rollback restores overrides only, never an old base config or keys; reload may change only allowlisted sections (default-deny); WI-02 follows WI-08b.
- ~~**R2. The drain writer can race a removal.**~~ **Resolved:** drains are persisted synchronously through the Manager, before the breaker is touched (see "Drain persistence" in section 5). The per-target map and periodic full write were dropped.
- ~~**R3. The proposed commit order puts database I/O under the Manager mutex and misses the expiry path.**~~ **Resolved** in section 4: prepare/commit split of `SwapConfig` so the in-memory commit cannot fail; persistence under `persistMu` with `m.mu` never held across I/O; expiry applied in memory first with best-effort persistence; `State()` read-only; stale overrides dropped at boot.
- ~~**R4. Versions and audit are not durable together.**~~ **Resolved** in section 4H: one `ControlBackend` with an atomic `Commit` (version, history row, audit entry, state change); the Manager's version is the single persisted authority; compare-and-set on the persisted version; audit atomic with state changes and best-effort for dry runs and rejections.
- ~~**R5. Backends do not see LRU evictions or expiry.**~~ **Resolved** in the "Retention, eviction and boot loading" part of section 3: retention in the backend (`expires_at`, `Prune` with a row cap), boot loading only the newest N rows, response states reading through on a miss while sessions do not, and sessions not persisted by default.

### Second review

A second independent review of the reworked design found further problems. Corrections of fact and stale text were applied directly: leftover wording from superseded designs, call sites and line numbers, `NewManager` not being a mutation path, `CommitSessionPin` needing a context, `breaker.Drain` stamping its own time (so the breaker gets `InstallDrain`), `HasProvider` having no caller, `SwapConfig` becoming a test helper, reload needing a `Commit`, and sizing (WI-08b is now L, 9 to 13 days, and owns a `ControlBackend` conformance suite). The design problems are written up in section 4I and are **proposed, awaiting your decision**:

- **S1.** The compare-and-set can wedge a healthy instance when memory and the database versions drift apart (expiry, a reload that dropped nothing, an ambiguous commit).
- **S2.** There is no recovery after a conflict, and `ErrVersionConflict` maps to HTTP 409, which clients retry forever.
- **S3.** A read-only `State()` and a timer that waits on `persistMu` leave the dashboard showing routes that disagree with its override list.
- **S4.** The response-state back-fill can overwrite a correct durable row; a failed boot commit is unspecified; boot checks override targets before discovery.
