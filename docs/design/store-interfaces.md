# Design: store interfaces for durable state (WI-08)

**Status:** draft for review. Covers WI-08 and prepares WI-09 (both in [work-items-now.md](../work-items-now.md)) (Postgres) and roadmap 15(c) (Valkey). Read from `internal/store` and its callers on 2026-12-05.

## 1. What the code does today

`internal/store` holds four memory-only interfaces. Its package comment says the interfaces are shaped so "a persistent or shared backend could be slotted in later without touching their call sites". Reading the call sites shows that is not true for three of the four.

| Store | Callers | How it is called | Problem for a network backend |
|---|---|---|---|
| `SessionStore` (sticky pins) | `router/router.go:535` (Get), `:701` (Set) | On **every** routed request, in the request path | A slow or failing backend would add latency to, or fail, every request. |
| `ResponseStateStore` | `proxy/responses_state.go:38` (Get, in `lookupResponsesState`, called from `proxy.go:319`) and `:169-190` (`rememberResponsesState`: six store calls in all, including a get-then-set read-modify-write) | Get on each `/v1/responses` continuation; the writes run **after the response has been relayed** and take no context today | Same as sessions, on the Responses path. |
| `DrainStore` | `router/breaker.go:259,267,274,285` | **Under the circuit breaker's mutex**, in the admission check (the file says this keeps "drain checks atomic with admission") | Network I/O while holding the breaker lock would stall every admission decision. |
| `OverrideStore` | `control/manager.go:216,245,364,507,537,579,581,592,662` | `Load` returns a shared map that callers must not mutate; `Replace` swaps the whole set, all under the manager's mutex | `Load` cannot do I/O; `Replace` can, but its position in the commit order matters (see section 4). |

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

// DrainStore is UNCHANGED (synchronous, no context). It is called under the breaker lock.
// Persistence is added around it, asynchronously (section 4).

type OverrideStore interface {
    Load() map[string]RouteOverride           // unchanged; served from memory
    Replace(ctx context.Context, next map[string]RouteOverride) error // durable write; admin path only
}

// Implemented by Postgres (WI-09) and, later, Valkey. May fail.
type SessionBackend interface {
    Get(ctx context.Context, key SessionKey) (SessionPin, bool, error)
    Set(ctx context.Context, key SessionKey, pin SessionPin) error
    Delete(ctx context.Context, key SessionKey) error
}
type ResponseStateBackend interface { /* same shape */ }
type DrainBackend interface {
    LoadAll(ctx context.Context) ([]DrainEntry, error)
    Save(ctx context.Context, e DrainEntry) error
    Remove(ctx context.Context, target string) error
    // ReplaceAll makes the backend hold exactly this set (atomically, in one transaction
    // for Postgres), deleting anything not in it. Used by the periodic reconcile.
    ReplaceAll(ctx context.Context, all []DrainEntry) error
}
type OverrideBackend interface {
    Load(ctx context.Context) (map[string]RouteOverride, error)
    Replace(ctx context.Context, next map[string]RouteOverride) error
}
```

Adapters, one per store:

| Adapter | Reads | Writes |
|---|---|---|
| Sessions, response states | Memory first. On a miss, ask the backend with a short timeout (default 50 ms, configurable) **only when the backend is shared (Valkey)**. Backend error or timeout is a miss. | Memory immediately; backend write is asynchronous through a bounded queue. A full queue drops the oldest write and counts it (decided). |
| Drains | Memory only, always. | `Put` and `Delete` update memory synchronously (so the breaker lock is never held across I/O) and record the pending operation per target for a single writer goroutine. The writer also reconciles the whole set every `state.drain_reconcile_interval` (default 60 s) using `ReplaceAll`. |
| Overrides | `Load` from memory. | `Replace` is synchronous: it writes the backend, then updates memory, and returns an error to the admin caller on failure. |

A single-replica deployment with Postgres never needs the read-through path: memory is the full working set, loaded at boot, and the backend is only a durable copy. Read-through is the Valkey and multi-replica case, so it can be added later without changing the call sites.

## 4. Commit order in the control plane

`control/manager.go` currently does: validate, `catalog.ApplyConfig`, `router.SwapConfig`, then `overrides.Replace`. With a durable `Replace` that can fail, a failure after the swap would leave the running router and the stored set disagreeing.

**Proposed order:** `overrides.Replace` (durable, can fail) first, then `ApplyConfig` and `SwapConfig`. If `Replace` fails, nothing has changed and the request returns an error. If `SwapConfig` then fails (it re-validates, so this should be rare), the manager calls `Replace` with the previous set and writes an audit entry. This keeps the existing rollback and version history behaviour; the version counter is bumped only after both succeed.

## 5. Failure policy

One table, implemented only in the adapters.

| Store | Backend read fails or times out | Backend write fails | Backend down at boot |
|---|---|---|---|
| Sessions | Miss: routed as a new session (may reclassify). Never an error to the client. | Dropped, counted. | Start empty; retry in the background. |
| Response states | Miss: the request is routed as if no state were known, which is the existing behaviour for an unknown ID. | Dropped, counted, retried once by the writer. | Start empty; warn loudly, since losing these breaks continuations; retry in the background. |
| Drains | n/a (memory only) | Retried with backoff by the writer, and healed by the periodic full write; memory is already correct. | **Refuse to start.** A drain is a safety control, so it must not silently come back empty. |
| Overrides | n/a (memory only) | **Returns an error to the admin caller**; nothing applied. | **Refuse to start.** Starting empty would drop live route overrides. |

Every adapter exports `marv_store_errors_total{store,op}` and `marv_store_queue_dropped_total{store}` (labels are fixed enums, so bounded). A store that fails repeatedly is skipped for a cooldown rather than retried on every request.

**Boot policy (decided): fail closed only for drains, overrides and keys.** If `state.postgres` is configured and Postgres is unreachable at startup, marv retries the connection and the initial load for a bounded window (`state.connect_timeout`, default 30 s, so a database that starts a few seconds after marv in Kubernetes does not cause a crash loop). It then exits non-zero with an error naming the DSN host, **if any of drains, overrides or database-mode keys depend on it**, because starting with those empty would silently lift drains, drop route overrides or reject every key. Sessions, response states and the ledger never block startup: they start empty or in memory, retry in the background and catch up when the database returns (`marv_store_up{store}` shows which are degraded). There is no global `degrade` mode in v1. A deployment with no `state.postgres` is unaffected and stays memory-only.

**Consequence to know about.** When `state.postgres` is set, drains and overrides persist there by default, so an unreachable database at boot still stops marv, `:local-only` traffic included. *Suggested, not decided:* a per-store selection (`state.stores.drains|overrides|sessions|response_states|ledger: postgres|memory`) so an operator who prefers availability over durable drains can keep those in memory, and only database-mode keys, which cannot work without Postgres, are unconditionally fail-closed.

**Runtime policy.** The decision above covers boot. After marv is serving, a Postgres outage does not stop it: stores keep serving from memory, the table's read and write rules apply, and `marv_store_up{store}` goes to 0. **Decided: `/readyz` keeps returning ready during a runtime outage.** On a single replica, failing readiness would take the whole gateway out of rotation whenever the database blips. The outage is visible instead through `marv_store_up{store}`, a `store_degraded` field in the `/readyz` body (status code unchanged; `/readyz` is unauthenticated and served on both the data and admin listeners, so the field appears **only on the admin listener** and the data listener's body stays `{"status":"ready"}`), and a warning log on each transition. `/readyz` still reports not-ready before the initial discovery sweep and initial load complete, as it does today.

**Overflow policy (decided): drop the oldest write.** For sessions and response states a dropped write only loses a pin, which is a miss later. **Drains need extra care:** a dropped `Remove` would let a drain that an operator lifted reappear after a restart and block a healthy target, and a dropped `Save` would lose a drain. **Decided mitigation:** the drain writer keeps the *latest pending state per target* in a map (a pending save, or a pending removal), not a FIFO, so it is bounded by the number of distinct targets and a newer operation replaces an older one for the same target instead of overflowing. It also **writes the full drain set at a fixed interval** (default 60 s, `state.drain_reconcile_interval`), which makes the backend equal to memory by replacing its contents, so any lost or failed write, including a lost removal, self-heals within one interval. Overrides do not use a queue at all: `Replace` is synchronous and returns an error.

**Privacy (P1).** The four stores hold routing metadata only: target IDs, class names, floors, key fingerprints (never keys), drain reasons. They carry no prompts or responses, so they may live in a non-local Postgres or Valkey under the store-locality rule in the roadmap. Required tests: (1) a session pin naming a non-local target is refused for a `:local-only` request, even if the backend returned it; (2) a response-state target outside the requested model's route tree is not honoured; (3) a backend failure never makes a `:local-only` request route to a non-local target.

## 6. Conformance suite

Add `internal/store/storetest`, a table of behavioural tests that any implementation of each backend interface must pass: TTL and expiry, overwrite, delete, bounded size, concurrent access under `-race`, and context cancellation. The memory implementations run it now; the Postgres backend runs the same suite in WI-09, and Valkey later. A `FaultyBackend` test double (configurable latency, errors, hangs) drives the adapter tests.

## 7. Call-site changes

| File | Change |
|---|---|
| `router/router.go:535,701` | Pass the request context to `Get` and `Set`. |
| `proxy/responses_state.go:38,169-190` | `lookupResponsesState` passes the request context. `rememberResponsesState` takes no context today and runs after the response is relayed, so it receives a context detached from the request (own timeout), or a client disconnect would cancel the write. |
| `router/breaker.go` | **None.** `DrainStore` is unchanged. |
| `control/manager.go` | `Replace` takes a context and returns an error; reorder the commit as in section 4; `Len` becomes `Approx`. |
| `router/metrics.go:144`, `dashboard/snapshot.go:60`, `control/manager.go:669` | `Len()` becomes `Approx()`. |
| `store/store.go` | `Store` gains the adapters and a constructor taking optional backends; `NewMemory` still builds the pure-memory store, so every existing test and the default deployment are unchanged. |

About a dozen non-test call sites change, all mechanical, and the breaker does not change.

## 8. Alternatives considered

- **Context and error on every interface, as in the roadmap.** Rejected: I/O under the breaker lock, and error handling repeated at every call site.
- **Never read through; backends only persist and hydrate at boot.** Simplest, and enough for Postgres on one replica. Rejected as the *only* design because it would force a rewrite of the hot-path interfaces when Valkey and multiple replicas arrive. The adapters here make read-through an addition, not a change.
- **Persist the session store at all?** Sessions expire after 45 minutes, so durability only helps across restarts. Response states (30 days) and overrides and drains matter more. Suggest persisting sessions last, behind the same switch, because the code is nearly free once the adapter exists.

## 9. Phasing inside WI-08

1. **Pure refactor.** Add contexts, `Approx`, the `Backend` interfaces, the adapters wrapping memory-only (no backend), and the conformance suite. No behaviour change; all existing tests pass.
2. **Reorder the control-plane commit** (section 4) with a fault-injecting test.
3. **Failure-policy tests** with `FaultyBackend`, including the three P1 tests above and the drain tests: a pending operation for a target is replaced by a newer one (coalescing), the pending map never exceeds the number of distinct targets, and a lost removal is corrected by the next full write.

No new dependency, so WI-09 is where the Postgres driver and migrations first appear.

**Revised size: M (4 to 6 days)**, up from S, because of the adapters, the conformance suite and the commit reorder. The call-site changes themselves remain small.

## 10. Open questions

1. Is a 50 ms read-through timeout the right default, and should it be per store?
2. ~~Writer queue overflow.~~ **Decided:** drop the oldest queued write and count it (`marv_store_queue_dropped_total{store}`); never block the producer. See the drain caveat in section 5.
3. ~~`state.on_unavailable` setting.~~ **Decided:** no setting. At boot marv fails closed only for drains, overrides and database-mode keys (30 s bounded retry); sessions, response states and the ledger degrade and catch up. See the suggested per-store selection under the boot policy.
4. Is persisting sessions worth the extra rows (and the churn from a write per turn), given a 45-minute TTL?
5. ~~Should a runtime Postgres outage fail `/readyz`?~~ **Decided: no.** `/readyz` stays ready; the outage is exposed through `marv_store_up{store}`, a `store_degraded` field in the body, and a log on each transition.

## 11. Review findings awaiting decision

An independent review of this PR found these design problems. Each was confirmed against the source. None is resolved yet; the suggested fixes are the reviewer's, lightly edited.

- **R1. Reload must go through the Manager** (WI-02). The control plane builds every effective config from its own startup copy (`m.baseCfg`) plus the overrides (`internal/control/manager.go`). A reload that swaps the router directly drops live overrides, and the next override, rollback or expiry rebuilds from the old base and undoes the reload. Rollback history stores only override sets. *Suggested:* replace `baseCfg` under `m.mu`, re-apply the overrides, store the base config per version, and define the outcome for an override that names a virtual model the new file removed.
- **R2. The drain writer can race a removal.** If the periodic full write takes its snapshot at t0 and an `Undrain` is written at t1, a `ReplaceAll` at t2 restores the lifted drain in Postgres; a crash then brings it back at boot. The reverse order loses a new drain. Drains are also acknowledged before they are durable (up to 60 s). *Suggested:* one writer goroutine applies pending operations and snapshots in order (or per-target sequence numbers), and the adapter's lock must never take `cb.mu` while held. The reviewer prefers persisting drains synchronously in `Manager.Drain` and `Undrain` before the breaker is called, which keeps the breaker unchanged; that would replace the per-target map and full write that were chosen earlier, so it needs your decision.
- **R3. The proposed commit order puts database I/O under the Manager mutex and misses the expiry path.** `State()` also calls `purgeExpiredOverridesLocked`, and a timer does too, so a plain state read could do a database write, and the expiry path has no admin caller to return an error to. `catalog.ApplyConfig` runs before `SwapConfig` and is never undone if the swap fails, and the compensating `Replace(previous)` can itself fail. *Suggested:* state a lock and I/O budget for `Replace`; give expiry its own policy (apply in memory, persist asynchronously with retry); restore the catalog too; say what happens when the compensating write fails.
- **R4. Versions and audit are not durable together.** At boot `m.version` comes from the router snapshot and history starts empty, so a persisted audit log would repeat version numbers, and a client holding a pre-restart `expected_version` could match a different state. Nothing says how persisted overrides are re-applied at boot. *Suggested:* an audit and version backend, a persisted version counter, and a boot step (build the effective config, `SwapConfig`, schedule expiry).
- **R5. Backends do not see LRU evictions or expiry.** Sessions (10,000) and response states (50,000) are capped by LRU and TTL in memory, but no backend operation deletes expired rows, so Postgres grows without bound and holds entries nothing can read. *Suggested:* a TTL purge in the backend contract, and boot loads only the most recent N entries.
