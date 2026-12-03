# `marv` Implementation Options Analysis (2025–2026 Verified)

---

## 1. Executive Recommendation

**Ranked Recommendation:**

1. **Option A (Modified) — Build from scratch in Go, *in-memory first* (skip embedded KV store in v1), with Apache-2.0 translation patterns adapted from Bifrost / Agent Router.** *(Strongest Recommendation)*
2. **Option C — Extend or embed Bifrost (`maximhq/bifrost`, Go, Apache 2.0)** *(Distant second; LiteLLM is a poor fit; TensorZero archived in June 2026).*
3. **Option B — Extend/embed a reverse proxy (Caddy > Envoy `ext_proc` >> HAProxy)** *(Worst architecture fit for `marv`'s core features).*

### Why Option A (Go from scratch, pure in-memory v1) Wins Decisively
Every single differentiating requirement in [docs/spec.md](../spec.md) is **application-layer LLM routing logic**, not generic L4/L7 reverse proxying:
- Composable virtual models with recursive DAG resolution and cycle detection.
- Pre-classification candidate pruning with asymmetric rules (primary-only capabilities vs. primary-or-fallback health) and short-circuiting to catch-all.
- `:local-only` fail-closed tree pruning across primaries, fallbacks, classifiers, catch-alls, and nested virtual models.
- Async sub-requests to a classifier LLM before deciding upstream routing.
- Sticky sessions with graceful escalation and llama.cpp/vLLM slot/TTFT-aware circuit breaking.
- Bidirectional OpenAI <-> Anthropic SSE streaming translation *plus* lossless same-dialect passthrough.
- Live runtime mutations of an in-memory routing table via an MCP control plane.

In Go, `net/http` already gives you production-grade HTTP/1.1+2 reverse proxying, connection pooling, TLS, context cancellation, and chunk-by-chunk SSE flushing in the standard library. Building directly in Go means **zero framework impedance**, a **~15–25 MB static binary**, **<30 MB idle RAM**, **sub-millisecond routing overhead**, and **stateless Helm deployments**. By adapting Apache-2.0 OpenAI<->Anthropic translation edge-case logic from Bifrost and Agent Router (matching `marv`'s own Apache 2.0 `LICENSE`), you avoid reinventing the one genuinely gnarly subsystem without inheriting `fasthttp` or Kubernetes CRD baggage.

---

## 2. Deep-Dive Evaluation

### Option A — Build from Scratch in Go

#### Subsystem-by-Subsystem Assessment (2025–2026 Ecosystem)

| Subsystem | Go Ecosystem Assessment | Notes / Recommendations |
|---|---|---|
| **HTTP Proxy & SSE Streaming** | **Excellent (`net/http`)** | Use `http.NewResponseController(w).Flush()` and `rc.SetWriteDeadline(time.Time{})` (disabling server write timeout on streaming routes so long reasoning pauses don't sever SSE). `r.Context()` propagates client disconnects straight into upstream `http.NewRequestWithContext`, immediately freeing local llama.cpp/vLLM GPU slots. Disable response compression for `text/event-stream`. |
| **OpenAI <-> Anthropic Translation** | **No standalone clean Go library; build slim IR + same-dialect passthrough** | No lightweight, `net/http`-native, standalone Go translator library exists (Bifrost's is coupled to `fasthttp` + 20+ providers; Agent Router's lives under `internal/translator`). **Crucial architecture call:** implement a **passthrough fast-path** when `downstream_dialect == upstream_dialect` (only rewriting `model` and auth headers) so vendor-specific fields (`cache_control`, extended thinking signatures, `reasoning_effort`, provider headers) survive losslessly. Only invoke the translator when crossing dialects. |
| **Storage (Embedded KV vs. In-Memory)** | **Skip embedded KV store in v1; use pure in-memory behind a small interface** | Audit what `marv` actually stores: Discovery & health cache (rebuilt in <2s on startup), sticky sessions (bounded TTL/LRU map), recent logs/routing decisions (fixed-size in-memory ring buffer, O(1) append, zero disk I/O), runtime routing overrides (`atomic.Pointer[RoutingSnapshot]`, optional JSON overlay snapshot). **If persistence is needed later:** **`bbolt`** (pure Go, ACID, single-file, zero compaction) for small state/overrides, or **`modernc.org/sqlite`** (pure Go, zero CGO, SQL queryability) for filterable persistent debug logs. Avoid `BadgerDB` (value-log GC overhead) and `Pebble` (RocksDB-level complexity). Staying pure in-memory keeps the Helm chart a stateless `Deployment` with no PVC! |
| **Fast Token Estimation** | **Mature pure-Go offline options** | Use a **2-tier estimator** to avoid tokenizing multi-MB prompts unnecessarily: Tier 1 (O(1) heuristic: `byte_len / 3.5` + fixed image token budget ~1,000–1,600 tokens/image + JSON overhead) decides in microseconds when well below (<65%) or well above (>130%) a target's limit; Tier 2 exact BPE via **`github.com/tiktoken-go/tokenizer`** (pre-embedded `cl100k_base`/`o200k_base`, 100% offline, ~70–110us, ~4 MB binary) or **`github.com/pkoukk/tiktoken-go`** offline loader when near the boundary. Avoid calling llama.cpp `/tokenize` on the hot path. |
| **Dynamic Routing Table & YAML DSL** | **Idiomatic Go; note YAML v3 archival!** | Lock-free hot swaps via immutable `RoutingTable` snapshots held in `atomic.Pointer[RoutingTable]`. Reads are zero-lock; MCP/admin edits clone-mutate-validate (including cycle detection)-CAS. **Important:** `gopkg.in/yaml.v3` was officially archived in April 2025 — use the community-maintained successor **`go.yaml.in/yaml/v3`** (drop-in stable) or **`go.yaml.in/yaml/v4`** over `goccy/go-yaml`. Note YAML `<<: *anchor` is *shallow* by spec. |
| **Telemetry (Grafana Alloy)** | **First-class** | Structured JSON logs via stdlib **`log/slog`** -> stdout -> Alloy (Loki); Prometheus metrics via **`github.com/prometheus/client_golang`** on `/metrics` -> Alloy `prometheus.scrape`; optional traces via **`go.opentelemetry.io/otel`** (OTLP/HTTP) -> Alloy (Tempo). |
| **MCP Control Plane** | **Official Go SDK is ready** | Use **`github.com/modelcontextprotocol/go-sdk`** (official Linux Foundation Tier-1 Go SDK, supports Streamable HTTP, SSE, and Stdio). Prefer over `mark3labs/mcp-go` for greenfield work. Mount directly on an admin HTTP mux alongside REST admin endpoints. |
| **Local Discovery & Saturation** | **Native HTTP polling** | For `llama.cpp` (`llama-server`): poll `GET /v1/models`, `GET /props` (`modalities.vision`, `default_generation_settings.n_ctx`, `total_slots`, `model_path`), and `GET /slots` (live per-slot busy/idle state — note recent llama.cpp hardening may require auth or `--slots`). For `vLLM`: `GET /v1/models` (`max_model_len`) + optional Prometheus `/metrics` (`vllm:num_requests_waiting`). |
| **Packaging** | **Trivial** | `CGO_ENABLED=0 go build`, multi-arch `gcr.io/distroless/static-debian12:nonroot` (or `scratch`), standard Helm chart with `ConfigMap` + `Secret` (env var interpolation) + `ServiceMonitor`/Alloy annotations. |

- **Pros:** Exact 1:1 fit with `docs/spec.md`; tiny footprint (<30 MB RAM, ~20 MB image); zero vendor/open-core risk; trivial testing of routing DAGs/pruning/fail-closed invariants; clean stateless Kubernetes deployment.
- **Cons:** You own OpenAI<->Anthropic translation maintenance as both APIs evolve (thinking blocks, new tool formats, OpenAI Responses API `/v1/responses`).
- **Hidden Gotchas:**
  1. **Anthropic SSE state machine:** Translating OpenAI `choices[0].delta` (interleaved `reasoning_content` + `content` + parallel `tool_calls`) into Anthropic's strictly indexed `content_block_start` / `content_block_delta` / `content_block_stop` sequence requires careful block-index tracking and `stop_reason` mapping.
  2. **Debug body logging memory safety:** Cap per-entry body bytes and strip/truncate base64 image payloads so a 1,000-entry ring buffer cannot OOM the pod.
  3. **Fallback after streaming starts:** Fallback/spillover must happen *before* flushing headers/first byte downstream.
  4. **Auth header polymorphism:** Accept downstream virtual keys via either `Authorization: Bearer` (OpenAI) or `x-api-key` (Anthropic) and strip before forwarding to keyless local providers.
- **Estimated MVP Effort:** **3–5 weeks** solo focused engineering (~2 weeks core router, DSL, discovery, pruning, `:local-only`, passthrough, telemetry, MCP; +1.5–2 weeks rock-solid bidirectional OpenAI<->Anthropic streaming + tool-calling translation + golden test suite).

---

### Option B — Embed or Extend an Existing Reverse Proxy

#### 1. HAProxy (Lua + SPOE) — **Disqualified**
- **Why it fights `marv`:** `tune.bufsize` (default **16 KB**) hard-caps body inspection; rewriting multi-MB multimodal LLM JSON payloads in Lua buffers entire bodies in Lua heap; SPOE breaks down on unbounded SSE streams (`text/event-stream`), making chunk-by-chunk OpenAI<->Anthropic SSE translation practically impossible; async classifier sub-requests, recursive virtual-model DAGs, and MCP cannot live cleanly in HAProxy.
- **Verdict:** Structurally incompatible with LLM payload inspection and streaming translation.

#### 2. Envoy (`ext_proc` in Go / Agent Router) — **Heavyweight & Redundant**
- **Current Landscape:** `envoyproxy/ai-gateway` moved to the Linux Foundation's AAIF in September 2026 and rebranded as **Agent Router** (`theagentrouter/agent-router`, Apache 2.0).
- **Why it fights `marv`:** You still write 90% of `marv` in Go inside the `ext_proc` gRPC server, pay double-hop gRPC serialization on every multi-MB prompt and every SSE token chunk, fight Envoy's static xDS route/retry tables when doing dynamic classifier-chosen fallbacks and slot-saturation spillover, and take on Envoy + Envoy Gateway + K8s CRD operational bloat.
- **Estimated MVP Effort:** **5–7 weeks** (all of Option A's Go logic *plus* Envoy xDS/`ext_proc` plumbing).

#### 3. Caddy (Go-Native Custom HTTP Module) — **Least Bad of Option B, Still Unnecessary Overhead**
- **Why it fights `marv`:** In Docker/Helm deployments, Kubernetes Gateway API / Cilium / Ingress already terminates TLS, so automatic ACME adds little value; custom modules require `xcaddy` builds and fighting Caddy middleware quirks (e.g., `encode` buffering SSE); and because Caddy's `reverse_proxy` doesn't model `marv`'s classifier/pruning/fallback tree, your module ends up bypassing `reverse_proxy` and doing its own `http.Transport` calls anyway.
- **Estimated MVP Effort:** **4–6 weeks** (Option A + Caddy module lifecycle friction).

---

### Option C — Extend an Existing AI Gateway

#### 1. Bifrost (`maximhq/bifrost`) — **Best of Option C, Worth Borrowing From, Awkward to Extend Directly**
- **Verified Status:** Go, **Apache 2.0 core** with commercial Enterprise tier (clustering/HA, RBAC/OIDC, Vault, signed audit logs, adaptive/complexity routing). Built on **`valyala/fasthttp`** (~11–200us overhead), supports OpenAI & Anthropic `/v1/messages` translation, CEL routing, virtual keys, keyless custom providers.
- **Extension Points & Gotchas:** Go `.so` plugins (`-buildmode=plugin`) require exact compiler/dependency graph parity and are notoriously fragile in Docker/CI; embedding `bifrost/core` pulls in `fasthttp` (no HTTP/2 upstream, awkward `net/http` bridge) and 20+ providers; forking risks open-core rebase friction against Bifrost's Enterprise features.
- **Estimated MVP Effort (Forking Bifrost):** **4–6 weeks**.

#### 2. LiteLLM (`BerriAI/litellm`) — **Poor Fit**
- **Verified Status:** Python (FastAPI/Uvicorn/Pydantic), **MIT core** with open-core Enterprise paywall.
- **Why it's a poor fit:** ~150–300 MB idle RAM per worker, production state expects PostgreSQL + Redis, Python asyncio event-loop latency on large JSON bodies, flat `model_group -> deployments[]` router abstraction that fights recursive virtual models / `:local-only` / asymmetric pruning / MCP control plane, plus high upstream release churn.
- **Estimated MVP Effort:** **3–5 weeks** to hack together, high ongoing maintenance burden.

#### 3. Other Notable Bases Checked
- **TensorZero (Rust, Apache 2.0):** Wound down operations in **June 2026** and archived read-only. Do not build on it.
- **Agent Router / Envoy AI Gateway (`theagentrouter/agent-router`, Apache 2.0):** Great reference for Go OpenAI<->Anthropic translation (`internal/translator`), too Envoy/K8s-heavy as a runtime base.

---

## 3. The Hybrid Angle: Best of Both Worlds

| Hybrid Approach | Pros | Cons | Verdict |
|---|---|---|---|
| **1. Import `github.com/maximhq/bifrost/core` as a Go dependency** | Instant OpenAI/Anthropic converters + 20+ providers, Apache 2.0. | Pulls in `valyala/fasthttp` (no HTTP/2 upstream, awkward `net/http` bridge), 20+ provider SDKs, and Bifrost's lifecycle interfaces. | **Not recommended** — too much transitive bloat for a 2-dialect router. |
| **2. Adapt Apache-2.0 translation logic from Bifrost & Agent Router into `marv`'s own `internal/dialect` package** | Both are **Apache 2.0** (matching `marv/LICENSE`). Gives battle-tested edge-case mappings while staying 100% pure `net/http`, zero extra deps, and cleanly supporting same-dialect lossless passthrough. | Own ~1,500–2,500 LOC of translator code + golden-fixture tests. Include Apache 2.0 attribution in `NOTICE`. | **Recommended!** Best velocity, cleanliness, and long-term ownership. |
| **3. Import official `openai-go` / `anthropic-sdk-go` for wire structs** | Official up-to-date structs. | `param.Opt[T]` wrappers drop unknown/beta fields when round-tripping. | **Reference only**, not wire proxy structs. |

---

## 4. Concrete Tech Stack Proposal (Option A + Hybrid Dialect Reference)

### Core Runtime & Dependencies (Pure Go, `CGO_ENABLED=0`, Apache-2.0 / MIT / BSD)

| Layer | Choice | Rationale |
|---|---|---|
| **Language & Runtime** | **Go 1.24+** | Static binary, low RAM, `net/http` + `log/slog` + `atomic.Pointer` in stdlib. |
| **HTTP Server & Proxy** | **`net/http` (stdlib)** | Go 1.22+ routing, `http.NewResponseController` for SSE flushing & deadline control, tuned `http.Transport` per provider, client-cancel propagation to free GPU slots. |
| **Config DSL & Validation** | **`go.yaml.in/yaml/v3`** (or `v4`) + custom validator | Actively maintained successor to archived `gopkg.in/yaml.v3`. Anchor/alias/merge support + strict DFS cycle detection, weight checks, and `:local-only` validation. |
| **Routing State & Hot Swap** | **`atomic.Pointer[RoutingSnapshot]`** | Zero-lock hot-path reads; atomic copy-on-write updates for MCP/admin tweaks. |
| **Dialect Layer** | **`internal/dialect`** (informed by Apache-2.0 Bifrost & Agent Router) | Lossless passthrough when `client_dialect == upstream_dialect`; slim IR + SSE state machine for cross-dialect OpenAI <-> Anthropic. |
| **Token Estimation** | **2-tier heuristic + `github.com/tiktoken-go/tokenizer`** | Microsecond fast path + offline BPE fallback near boundaries + image tile budget. |
| **Glob Matching** | **`github.com/gobwas/glob`** | Fast compiled globs for `passthrough` and `alias`. |
| **Local State & Logs (v1)** | **Pure in-memory** behind `internal/store` interface | Zero disk I/O, stateless Helm `Deployment`, bounded byte-capped ring buffer. Plug in `go.etcd.io/bbolt` or `modernc.org/sqlite` later only if restart persistence is needed. |
| **Observability (Alloy)** | **`log/slog`** + **`github.com/prometheus/client_golang`** + optional **`go.opentelemetry.io/otel`** | Native Grafana Alloy ingestion for Loki, Prometheus/Mimir, and Tempo. |
| **Admin & MCP Control Plane** | **`github.com/modelcontextprotocol/go-sdk`** + JSON REST on separate admin port | Official Linux Foundation Go MCP SDK (Streamable HTTP + SSE), network-isolated from data plane (`:8080` data, `:9090` admin/metrics/MCP). |
| **Packaging** | Multi-stage `Dockerfile` (`gcr.io/distroless/static-debian12:nonroot`) + Helm chart | Stateless `Deployment`, `ConfigMap` for YAML config, `Secret` env vars for keys, `/healthz` + `/readyz` + `/metrics`. |

### Suggested Package Layout
```text
marv/
├── cmd/marv/                  # Entrypoint, flags, graceful shutdown
├── internal/
│   ├── config/                # YAML parsing (go.yaml.in/yaml), env expansion, DAG cycle & schema validation
│   ├── catalog/               # Discovery (/v1/models, llama.cpp /props & /slots, vLLM), aliasing, capabilities, health probes (429-aware)
│   ├── router/                # Snapshot (atomic.Pointer), :local-only tree pruning, simple/complex virtual models, pre-classifier pruning, classifier client, sticky sessions, circuit breaker
│   ├── dialect/               # OpenAI & Anthropic wire types, same-dialect passthrough, bidirectional request/response & SSE stream translators
│   ├── tokenest/              # 2-tier fast heuristic + offline tiktoken-go estimator + image token budget
│   ├── proxy/                 # net/http data plane, virtual key auth, TTFT tracking, fallback-before-first-byte, client cancel propagation
│   ├── telemetry/             # slog structured decision logs, bounded ring buffer (body-capped in debug mode), Prometheus metrics, optional OTel
│   └── control/               # Admin REST API + official Go MCP server (inspect state/logs/health, mutate weights/drains/overrides)
├── charts/marv/               # Helm chart
└── Dockerfile                 # Static Go build -> distroless nonroot
```

### Recommended Build Phases
1. **Phase 1 (Core Router + Passthrough):** YAML DSL + validation/cycle detection, keyless & keyed OpenAI/Anthropic providers, discovery + 429-safe health checks, virtual keys, simple + complex virtual models, pre-classifier pruning, `:local-only`, same-dialect passthrough, Prometheus `/metrics` + `slog` + ring buffer.
2. **Phase 2 (Resilience + Control Plane):** Sticky sessions & escalation, TTFT/slot-aware circuit breaking, Admin API + official Go MCP server for live routing table tweaks.
3. **Phase 3 (Cross-Dialect Translation):** Full OpenAI <-> Anthropic request/response/SSE/tool-call/vision/thinking translation backed by comprehensive golden-stream fixture tests.
4. **Phase 4 (Optional Persistence):** Only if real-world usage requires surviving restarts for sticky sessions or MCP overrides, plug in `bbolt` behind `internal/store`.
