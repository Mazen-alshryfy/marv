# Market & Open-Source Landscape Survey for `marv` (2025–2026)

---

## 1. Executive Summary / Verdict

**Verdict: Nothing on the market today covers most of `marv`'s spec cohesively.** If you tried to assemble `marv` from off-the-shelf tools in late 2026, you would have to bolt together at least three separate systems (an API gateway + a semantic router + an inference-cluster load balancer) and still write custom glue for `marv`'s signature features.

### Why the Gap Exists (Three Non-Overlapping Silos)
The 2025–2026 AI routing landscape has matured rapidly in Go, Rust, and Envoy, but it bifurcated into three distinct categories:
1. **Multi-Provider API Gateways** (*Bifrost, LiteLLM, Portkey, Helicone, Kong, New API, Envoy AI Gateway/Agent Router, agentgateway*): Strong at OpenAI<->Anthropic translation, virtual keys, fallbacks, and OTEL/Prometheus telemetry. Weak on local inference servers—they treat `vLLM`/`llama.cpp` as static OpenAI-compatible URLs without probing native capability/slot endpoints, lack zero-cost health-annotated model catalogs, and do not support composable virtual-to-virtual classifier trees.
2. **Intent / Semantic Routers** (*vLLM Semantic Router, ArchGW/Plano, Not Diamond, Martian, RouteLLM, Aurelio*): Strong at prompt classification into domains or complexity tiers. Built around fixed/fine-tuned small encoders (ModernBERT, Arch-Router-1.5B, embeddings) or proprietary SaaS routers rather than user-authored, YAML-defined LLM-classifier virtual models with pre-classification capability+health pruning.
3. **Inference-Cluster & Local Runtime Routers** (*llm-d + GAIE, SGLang Router, vLLM Production Stack Router, llama-swap*): Strong at KV-cache/prefix locality, slot/queue saturation spillover, and local VRAM management. Scoped to homogeneous self-hosted clusters (or single-host GGUF process supervision) rather than hybrid local+cloud virtual models and privacy modifiers.

### The Specific Unfilled Gap (`marv`'s Differentiators)
No surveyed tool delivers the vertical integration of:
- **Asymmetric pre-classification candidate pruning** (filter classes by *primary-only* auto-discovered capabilities like vision/`max_input_tokens`, keep classes whose primary is unhealthy if *any* fallback is healthy, short-circuit to catch-all when <=1 class survives).
- **Composable virtual models + fail-closed `:local-only` tree rewriting** (pruning every non-local primary, fallback, catch-all, classifier, and nested virtual model from the routing tree before routing begins).
- **Local-first active capability & slot discovery** (combining `llama.cpp` `/v1/models`, `/props`, `/slots` and `vLLM` `/v1/models`, `/metrics` with glob `passthrough`/`alias` and zero-cost health checks that keep unhealthy models listed with status annotations).
- **Cross-model sticky sessions with graceful escalation + TTFT/slot-saturation spillover** spanning heterogeneous local and cloud models.
- **Agent-driven in-memory routing-table mutations via API/MCP** backed by bounded ring-buffer telemetry without requiring a database or web UI.

### Notable 2026 Market Shifts (Relevant to "Build vs. Adopt/Extend")
- **TensorZero** wound down operations and archived its GitHub repo read-only in **June 2026**.
- **Portkey** was acquired by **Palo Alto Networks** (April/May 2026, folded into Prisma AIRS).
- **ArchGW** (Katanemo) evolved into **Plano** (`katanemo/plano`, Apache-2.0 proxy + community-licensed router models), acquired/backed by **DigitalOcean**.
- **Envoy AI Gateway** transitioned to the Linux Foundation's Agentic AI Foundation (AAIF) and rebranded to **Agent Router** (alongside Solo.io's Rust **agentgateway**, also donated to AAIF).

---

## 2. Feature Comparison Matrix (Top 10 Closest Projects)

**Legend:** **Supported** (native/first-class) | **Partial** (subset or workaround) | **Plugin-possible** (extensible via plugin/ext-proc/custom code) | **Missing** (not supported)

| Spec Dimension | **Bifrost** (Go) | **vLLM Semantic Router** (Go+Rust+Envoy) | **LiteLLM Proxy** (Python) | **Plano / ArchGW** (Rust+Envoy) | **Envoy AI GW / Agent Router** (Go+Envoy) | **llm-d + GAIE** (Go+Envoy) | **agentgateway** (Rust, AAIF) | **Helicone AI GW** (Rust) | **Portkey GW** (Node/TS) | **New API / One API** (Go) |
|---|---|---|---|---|---|---|---|---|---|---|
| **1. Composable Virtual Models (Simple + LLM Classifier + Nesting)** | Partial (CEL rules + `chain_rule` + complexity router; no virtual->virtual classifier trees) | Partial (Signal-Decision recipes + MoM; encoder-based, no recursive virtual models) | Partial (`auto_router` + model groups; flat, not composable trees) | Partial (Domain/Action policies via Arch-Router-1.5B; flat) | Missing (weighted/fallback routes only) | Missing (single-model pool routing) | Missing (static/weighted routes) | Missing (weighted/latency/cost LB) | Partial (JSON fallback/LB/conditional configs; no LLM classifier) | Partial (multi-channel weighted failover; no classifier) |
| **2. Pre-Classification Candidate Pruning (Caps + Health)** | Missing | Partial (context-window tokenizer & rules; not asymmetric primary-caps / any-fallback-health) | Partial (reactive `context_window_fallbacks` & enterprise modality routing; no pre-classifier pruning) | Missing | Missing | Missing | Missing | Missing | Missing | Missing |
| **3. Local Discovery, Capabilities, Glob Alias/Passthrough, Zero-Cost Health** | Partial (model sync; passive live-traffic health; no `/props`/`/slots` caps or glob alias) | Partial (manual YAML backends; active `/health` check; no auto cap discovery) | Partial (`provider/*` wildcards; **health checks send synthetic completions that cost tokens**; static model_info) | Missing (manual YAML backends) | Missing (K8s CRD backends) | Partial (K8s pod/KV-event discovery for vLLM; not llama.cpp/cloud) | Missing (manual/K8s backends) | Missing (static registry) | Missing (manual targets) | Partial (channel model sync + mapping; no cap discovery) |
| **4. Fail-Closed `:local-only` Modifier & Tree Pruning** | Plugin-possible (CEL on custom header/model; no native tree pruning) | Partial (privacy/PII rules can steer to local; no model suffix tree-pruner) | Plugin-possible (custom pre-call hook; no native modifier) | Missing | Missing | Missing (local cluster only) | Missing | Missing | Missing | Missing |
| **5. Sticky Sessions + Graceful Escalation** | Partial (session-aware high-water-mark tier stickiness; no mid-session modality/context escalation) | Partial (cookie/header sticky LB; no graceful escalation) | Partial (`deployment_affinity` session pinning; no graceful escalation) | Missing | Missing | Supported* (KV-cache prefix stickiness within same model pool; no cross-model escalation) | Missing | Missing | Missing | Missing |
| **6. TTFT / Latency / Slot-Saturation Circuit Breaking** | Partial (Enterprise header-based circuit breaker & adaptive latency; no local slot inspection) | Partial (Envoy `consecutive_5xx` outlier ejection + `least_request`; no TTFT/slot) | Partial (cooldowns on 429/5xx, `lowest-latency` / `least-busy`; no llama.cpp slot awareness) | Partial (Envoy retries/cutovers) | Partial (Envoy circuit breaking; no slot awareness) | Supported (queue depth + KV-cache saturation spillover via EPP) | Partial (upstream health/timeouts) | Partial (PeakEWMA latency LB + circuit breaker; no slots) | Partial (429/5xx failover) | Partial (channel disable on errors) |
| **7. Bidirectional OpenAI <-> Anthropic Translation** | Supported (OpenAI & Anthropic SDK drop-in both ways) | Supported (`listeners: [openai, anthropic]` + internal neutral translation) | Supported (`/v1/chat/completions` & `/v1/messages` bidirectional) | Partial (unified OpenAI proxy to Anthropic; limited reverse) | Supported (`/v1/chat/completions` & `/anthropic/v1/messages` cross-translation) | Missing (OpenAI/vLLM only) | Partial (multi-LLM backends; evolving Anthropic shim) | Partial (OpenAI-compatible client -> Anthropic upstream) | Partial (OpenAI-compatible client -> Anthropic upstream) | Supported (OpenAI <-> Anthropic/Gemini conversion) |
| **8. Runtime In-Memory Routing Mutations (API / MCP)** | Partial (REST/UI config updates + MCP gateway for tools, not router-mutation MCP) | Supported* (ETag/CAS `config plan/apply/rollback` hot-reload + experimental in-router MCP) | Partial (`/model/new`, `/router/settings` DB-backed API; heavy DB/UI model) | Missing (YAML reload) | Partial (K8s CRD reconciliation, not lightweight in-memory API) | Missing (K8s CRDs) | Partial (xDS/K8s control plane) | Missing (config/dashboard) | Partial (per-request JSON config headers; control plane is SaaS/enterprise) | Partial (DB-backed Web UI/API) |
| **9. Ring-Buffer Logs + Alloy/OTEL/Prom Telemetry (No Required UI/DB)** | Partial (OTEL + Prom + content logging; ships Web UI/SQLite/Postgres) | Supported (OTEL + Prom + structured logs; optional dashboard) | Partial (OTEL/Prom/callbacks; heavily assumes Postgres + Redis + UI) | Supported (OTEL traces/metrics, Envoy logs) | Supported (Envoy/OTEL/Prom native) | Supported (Prom/OTEL native) | Supported (OTEL/Prom native) | Partial (OTEL; full logging expects ClickHouse/SaaS) | Partial (OSS gateway has minimal logging; analytics in SaaS/Enterprise) | Missing (MySQL/SQLite + Web UI centric) |
| **10. Single Binary / Docker / Helm Packaging** | Supported (Go single binary, Docker, Helm) | Partial (multi-component: Envoy + Go ext-proc + Rust/Candle weights; Docker/Helm) | Partial (heavy Python container + Postgres/Redis; Helm) | Partial (Envoy + Rust + 1.5B model; Docker/Helm) | Partial (K8s-native CRDs + `aigw` standalone CLI; Helm) | Missing (K8s + Envoy + vLLM cluster stack) | Supported (Rust binary, Docker, Helm) | Supported (Rust binary, Docker) | Supported (Node/Workers/Docker) | Supported (Go binary + embedded UI, Docker) |

### Other Surveyed Projects (Brief Notes)
- **TensorZero** (Rust, Apache-2.0): Great function/variant A/B testing & fallback patterns, ClickHouse-backed observability, OpenAI-compat endpoint — **archived read-only in June 2026**; no Anthropic downstream, no local discovery, no classifier routing.
- **OpenRouter** (Commercial SaaS): Gold standard for model-name suffix modifiers (`:nitro`, `:floor`, `:online`, `:exacto`), provider `order`/`only`/`ignore`/`sort`, and `zdr: true` (Zero Data Retention), plus `openrouter/auto` and `openrouter/auto-code`. Cloud-only SaaS — cannot route to private local `vLLM`/`llama.cpp`.
- **Not Diamond** & **Martian** (Commercial SaaS): Learned meta-routers optimizing cost/quality/latency across frontier models. Neither is an open-source self-hosted local-first gateway with discovery, protocol translation, or local slot-awareness.
- **RouteLLM** (LMSYS, Python) & **Aurelio Semantic Router** (Python): **Libraries**, not production gateways. RouteLLM does binary weak-vs-strong cost routing; Aurelio does sub-ms embedding similarity branching for app flow/guardrails. Both lack gateway features (health, translation, circuit breakers, telemetry).
- **llama-swap** (Go): Excellent single-host local `llama-server` process supervisor with VRAM hot-swapping, TTL unloading, OpenAI+Anthropic endpoints, and peer spillover — not a multi-provider cloud+local semantic router.
- **Kong AI Gateway** & **Gloo AI Gateway**: Heavy enterprise API-management/service-mesh platforms (IdP/OAuth, RBAC, enterprise licensing) focused on governance rather than composable virtual-model LLM classification or local `llama.cpp` discovery.
- **SGLang Router (`sgl-router`)** & **vLLM Production Stack Router (`vllm-router`)**: Outstanding Rust/Python GPU-cluster routers (RadixAttention prefix-cache routing, PD disaggregation, LMCache, sleep-mode wake) — tightly coupled to homogeneous SGLang/vLLM clusters, no cloud fallback/Anthropic translation/virtual-model classifier DSL.
- **Claude Code Router**: Lightweight workstation proxy emulating `/v1/messages` with cost cascading (escalating on test failures/stalls) for coding agents — desktop/CLI-focused, not a server-grade multi-tenant router.
- **aisix (API7)** & **Sentinel**: Emerging 2025–2026 Rust AI gateways (MCP/A2A proxy; local PII-redacting OpenAI proxy with SQLite/DashMap) — early-stage, missing virtual models, discovery, and semantic routing.

---

## 3. Deep Dives on the Top 4 Closest Contenders

### 1. Bifrost (`maximhq/bifrost` — Maxim AI)
- **Stack & License:** Go single binary; **Apache-2.0 core** with a proprietary **Enterprise license** tier.
- **What it does really well:**
  - Microsecond-level Go proxy overhead, clean modular `PreRequestHook` plugin pipeline, native Docker/Helm packaging.
  - Genuine **bidirectional OpenAI <-> Anthropic SDK compatibility** (including system prompts, tool calls, thinking blocks, streaming).
  - Expressive **CEL routing plugin** (`plugins/routing`) with hierarchical scope precedence (`VirtualKey -> Team -> Customer -> Global`), `chain_rule` re-evaluation, and a built-in complexity router (`SIMPLE`/`MEDIUM`/`COMPLEX`) plus **high-water-mark session stickiness** (pinning a conversation to the highest complexity tier reached for up to 24h).
  - Native Prometheus/OTEL telemetry and MCP gateway support.
- **Where it falls short of `marv`'s spec:**
  - **Enterprise gating hits core `marv` needs:** Adaptive latency/error routing, header-driven circuit breaking, clustering, and advanced log exports live behind Bifrost Enterprise.
  - **No composable virtual-model classifier trees or pre-classification pruning:** Its router classifies into flat complexity tiers rather than arbitrary per-virtual-model classes with custom signals/examples, primary-only capability pruning, and catch-all short-circuiting.
  - **Weak local inference discovery:** Supports registering vLLM/llama.cpp as custom providers and syncing model lists, but does not discover capabilities (`max_input_tokens`, vision) from `/props` or `max_model_len`, does not inspect `/slots` for saturation, lacks wildcard aliasing (`qwen*` -> `qwen`), and relies on passive live-traffic health rather than zero-cost `/v1/models` health-annotated listings.
  - **No `:local-only` tree-pruning modifier** or agent-focused MCP for mutating the in-memory routing table.

### 2. vLLM Semantic Router (`vllm-project/semantic-router` / `vllm-sr`)
- **Stack & License:** Go control plane + Envoy `ext_proc` data plane + Rust (`Candle`) ML inference core; **100% Apache-2.0**.
- **What it does really well:**
  - Closest architectural cousin to `marv`'s intent-routing vision: clean **Signal -> Projection/Rule -> Decision** YAML model supporting boolean logic across modality, complexity, privacy/PII, and domain signals.
  - **Bidirectional OpenAI & Anthropic listeners** (`apis: [openai, anthropic]`) via an internal protocol-neutral representation.
  - Strong operational control plane: ETag-protected CAS hot-reload (`config plan/apply/versions/rollback`), experimental in-router MCP server, Envoy outlier ejection (`consecutive_5xx`, `base_ejection_time`), sticky sessions, and proxy-side context-window tokenization.
- **Where it falls short of `marv`'s spec:**
  - **Heavyweight deployment footprint:** Requires Envoy + Go `ext_proc` + bundled Rust/Candle ModernBERT/mmBERT weights (32K encoder models) rather than a lean single binary calling a configured classifier model (like `typesafe/jev-latest`).
  - **Encoder-centric, not user-defined LLM-classifier virtual models:** You don't define composable virtual models with arbitrary per-class natural-language signals + few-shot examples + nested virtual->virtual routing + asymmetric pre-classification pruning.
  - **No local capability/slot auto-discovery or `:local-only` suffix rewriting:** Backends, `api_format`, and endpoints are statically declared in YAML; health checks are Envoy HTTP `/health` probes without health-annotated `/v1/models` passthrough, glob aliasing, or `llama.cpp` `/slots` saturation awareness.

### 3. LiteLLM Proxy (`BerriAI/litellm`)
- **Stack & License:** Python (FastAPI/uvicorn, with experimental Rust core components); **MIT core** with **Enterprise license** (`LITELLM_LICENSE`) for governance/SSO/route-gating/audit compliance.
- **What it does really well:**
  - Widest provider/dialect matrix (100+ providers) and mature **bidirectional OpenAI <-> Anthropic** translation (widely battle-tested with Claude Code).
  - Feature breadth touches many `marv` concepts: unified **Auto Router v2** (complexity/semantic/external-classifier tiers), `provider/*` wildcards, `context_window_fallbacks`, `deployment_affinity` sticky sessions, runtime REST API (`/model/new`, `/router/settings`), and proactive background health checks with an "all-unhealthy safety net".
- **Where it falls short of `marv`'s spec:**
  - **Violates `marv`'s zero-cost health check requirement:** LiteLLM's health checks send synthetic completion requests (`max_completion_tokens: 1+`), burning tokens/credits on paid providers and consuming inference slots on local GPUs.
  - **Runtime & ops mismatch:** Heavy Python runtime (GIL/memory overhead under concurrent streaming), operationally assumes PostgreSQL + Redis + Web UI for dynamic state rather than a single Go binary with an embedded KV store and bounded ring-buffer telemetry.
  - **Reactive rather than pre-classification capability pruning:** `context_window_fallbacks` historically trigger on `ContextWindowExceededError` (or enterprise auto-router heuristics), and there is no composable virtual-model DAG, cycle detection, `:local-only` fail-closed tree pruning, or `llama.cpp` `/props`+`/slots` auto-discovery.

### 4. Envoy AI Gateway (`Agent Router`) + `llm-d` / GAIE (and `agentgateway`)
- **Stack & License:** Go + Envoy (Agent Router, llm-d) or Rust (agentgateway); **100% Apache-2.0** (CNCF / K8s SIG / AAIF).
- **What they do really well:**
  - **Best-in-class saturation & KV-cache routing (`llm-d`):** Tracks live `KVEvents` and queue depths across vLLM pods, implementing **"Sticky Until Saturated"** (prefix-cache affinity that spills over cleanly once a pod's queue/token load crosses a bottleneck threshold) — slashing p50 TTFT dramatically.
  - **Best-in-class K8s-native protocol & MCP proxying (`Agent Router` / `agentgateway`):** Native Kubernetes Gateway API CRDs (`AIGatewayRoute`, `AIServiceBackend`, `MCPRoute`), OpenAI<->Anthropic translation, token-aware rate limiting, and zero-trust secret handling.
- **Where they fall short of `marv`'s spec:**
  - **Wrong abstraction layer for `marv`'s DSL:** Configured via verbose Kubernetes CRDs (heavy control-plane ceremony even with `aigw` standalone CLI), with **no** composable virtual models, **no** LLM classifier routing, **no** pre-classification pruning, **no** `:local-only` modifier, **no** `llama.cpp` discovery/aliasing, and **no** lightweight in-memory runtime mutation API/MCP.

*(Also noteworthy: **Plano/ArchGW** proves that small preference-aligned domain+action routers like Arch-Router-1.5B work well in front of Envoy, but it is bound to Katanemo's community-licensed router weights and lacks `marv`'s capability discovery, pre-classifier pruning, bidirectional Anthropic support, and dynamic control plane.)*

---

## 4. Patterns Worth Borrowing for `marv`

1. **OpenRouter's `:modifier` Suffix Grammar & Strict ZDR Semantics**
   - `marv`'s `:local-only` modifier mirrors OpenRouter's proven suffix UX (`model:nitro`, `:floor`, `:exacto`, `:online`), which works seamlessly across *every* OpenAI/Anthropic client without custom headers.
   - Borrow OpenRouter's strict privacy posture: make `:local-only` **fail-closed** with an explicit HTTP error (e.g., `422` or `503` with a structured routing-decision reason) rather than silently degrading, and design the suffix parser as an extensible modifier chain in case `marv` later adds `:fast` or `:no-cache`.

2. **`llm-d`'s "Sticky Until Saturated" (Bottleneck-Matched Spillover)**
   - In 2025–2026 `llm-d` moved *away* from fragile multi-signal weighted blending toward a clean rule: **prefer the sticky/warm target until a hard saturation threshold trips, then spill over**.
   - Directly maps to `marv` §§2.8–2.9: keep a session pinned to its chosen local target until TTFT p95, queue depth, or `llama.cpp` busy-slot ratio crosses a crisp threshold, then spill over to fallback or re-classify.

3. **Exploit Zero-Cost Native Local Metadata Endpoints (`llama.cpp` & `vLLM`)**
   - Almost no gateway does this today, yet the endpoints already exist:
     - **`llama-server`**: `GET /v1/models` (loaded IDs), `GET /props` (`n_ctx`, chat template, `architecture.input_modalities` / `--mmproj` vision flag), and `GET /slots` (exact total vs. processing slots and per-slot KV usage — gold for §2.9 slot-saturation circuit breaking).
     - **`vLLM`**: `GET /v1/models` (`max_model_len` and model metadata) + `/metrics` (Prometheus `vllm:num_requests_waiting`, `vllm:gpu_cache_usage_perc`, TTFT histograms).
   - Polling these gives `marv` zero-token health checks, automatic capability/context discovery, *and* real saturation metrics in one loop.

4. **vLLM Semantic Router's ETag / CAS Control Plane (`plan / apply / versions / rollback`)**
   - For `marv` §2.11 (an external agent mutating the in-memory routing table via API/MCP), borrow `vllm-sr`'s **optimistic concurrency (ETag/revision) + dry-run validation (`plan`) + versioned instant rollback**. That prevents a misbehaving tuning agent from introducing routing cycles, breaking `:local-only` invariants, or stomping concurrent changes—and gives it a one-call `rollback` escape hatch.

5. **Bifrost's High-Water-Mark Session Stickiness + Header-Driven Circuit Breaking**
   - **Monotonic escalation for sticky sessions (§2.8):** Bifrost pins multi-turn sessions to the *highest* complexity tier reached (with an inactivity TTL). Combining this with deterministic escalation triggers—context token count exceeding the current model's `max_input_tokens`, a new image attachment requiring vision, or repeated tool-call/error stalls (as in **Claude Code Router**)—solves the "sticky vs. graceful escalation" tension without re-running the classifier on every turn.
   - **Header-driven circuit breaking (§2.2 & §2.9):** React immediately to upstream `Retry-After` / `retry-after-ms` and `x-ratelimit-remaining-*` headers (Bifrost's approach) rather than waiting for rolling latency averages to lag behind a 429 storm.

6. **Gateway Streaming Failover & Error-Classification Hygiene (TensorZero / LiteLLM)**
   - **Pre-first-token failover only:** Never attempt mid-stream fallback after the first SSE token has been flushed to the client.
   - **Retryable vs. Terminal error split:** Fall back on `429`, `5xx`, connect/TTFT timeouts, and capability mismatches; do *not* burn fallback quota on `400` malformed payloads or explicit content-policy refusals (unless configured).
   - **LiteLLM's all-unhealthy safety net (with a `:local-only` carve-out):** If a transient network blip marks every candidate unhealthy simultaneously, optionally allow a controlled probe/bypass *except* never bypass `:local-only` or hard capability guardrails (vision/context).

7. **Bifrost's Hierarchical Rule Scope Precedence (`VirtualKey -> Group -> Global`)**
   - Clean mental model for `marv` §2.5 (top-level routing rules scoped globally or to virtual keys), paired with first-match-wins semantics and explicit loop-bounded chaining.
