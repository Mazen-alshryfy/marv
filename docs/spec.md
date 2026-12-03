# marv — Specification (Draft)

> **Status:** v0.1 — Initial spec complete; ready for adversarial review, market/implementation research, and config DSL drafting.

## 1. Overview & Vision

**marv** is a model router built first and foremost to satisfy the author's real-world routing needs, with an expressive configuration DSL. It takes significant inspiration and direction from **Bifrost**, **LiteLLM**, and other AI gateways.

### Killer Feature
- **Composable Virtual Models**: Define "virtual" models that carry their own routing rules and classifiers, and can route to both **real models** and **other virtual models**.

## 2. Requirements & Features

### 2.1 Upstream Providers & Real Models
- Define upstream model providers (e.g., Anthropic, OpenAI, vLLM, llama.cpp, etc.).
- Configure **zero or more** upstream API keys per provider (must support **keyless providers**, e.g., unauthenticated local vLLM / llama.cpp instances).
- Curate the list of real models each provider exposes.
- **Data-locality flag (`local`)**: Flag each provider as `local` (boolean) to indicate that data sent to it does not leave the premises or VPC. *(Likely usable as a routing/privacy constraint — e.g., restricting sensitive requests to local providers.)*
- **Model Discovery, Capabilities & Caching**:
  - Periodically/actively discover models served by each `local` provider.
  - Maintain a cache of discovered models queryable by downstream consumers (e.g., via model-listing endpoints, mirroring how clients query vLLM directly).
  - **Capability & Limit Discovery**: Lean heavily into discoverability — automatically learn each model's capabilities and limits (e.g., vision / multimodal support, max input tokens / context window, max output tokens, tool calling, etc.) from upstream metadata endpoints and/or model registries.
  - **Manual Metadata Overrides**: Where a provider or model cannot automatically expose capabilities or limits (or when explicit overrides are desired), allow manually declaring/overriding them in the configuration at the provider or model level.
  - **Capability-Aware Routing Guardrails**: Automatically filter out incompatible targets during routing:
    - Never route a request with an image attachment to a model without vision support (no vision tower).
    - Never route a large prompt to a model whose `max_input_tokens` / context window cannot accommodate it (e.g., never route a huge prompt to a 16k max-input-token model; implies input token estimation/counting prior to target selection).
- **Non-Local Passthrough**:
  - Optionally expose/pass through non-local provider models so downstream consumers can both query and invoke them directly.
  - Support glob/wildcard patterns, e.g.:
    ```yaml
    anthropic:
      passthrough: ['claude-opus-5*']
    ```
- **Model Aliasing**:
  - Alias upstream model identifiers to canonical/friendly names, with wildcard support.
  - Example: mapping `qwen3.8-flash-next-iq3_xs-v31` from a llama.cpp host:
    ```yaml
    llamacpp_yoshi:
      alias:
        'qwen3.8-flash-next*': 'qwen3.8-flash-next'
    ```

### 2.2 Health Checks & Model Availability
- Perform health checks across **all** providers and models:
  - Local providers and their discovered/aliased models.
  - Non-local providers and their curated, passed-through, and/or aliased models.
  - Any models or model aliases referenced in routing rules (even if not already covered by discovery/passthrough).
- Health check signals:
  - Provider reachability / liveness on the configured endpoint.
  - Model presence and availability in `/v1/models` (or provider-equivalent model listing endpoint).
- Downstream visibility:
  - Models with failing health checks **still appear** in the list of models served to downstream consumers, annotated with their appropriate health/availability status (rather than vanishing silently).
- Operational constraints:
  - Handle HTTP `429` rate-limiting gracefully (e.g., backoff / `Retry-After` handling without hammering the upstream or falsely marking healthy providers down).
  - **Zero-cost guarantee**: Health checks must **not** incur API credit or token usage (no synthetic completion/inference probes).

### 2.3 API Dialects & Protocol Translation
- Speak **OpenAI-compatible** and **Anthropic-compatible** API dialects both **downstream** (client-facing) and **upstream** (provider-facing).
- Ideally **translate between OpenAI and Anthropic dialects** transparently as necessary (e.g., OpenAI client -> Anthropic upstream, or Anthropic client -> OpenAI/vLLM upstream).

### 2.4 Virtual Keys (Downstream Access)
- Define virtual keys for downstream users/clients of the gateway.

### 2.5 Top-Level Routing Rules
- Define top-level routing rules that apply either globally (to all virtual keys) or scoped to a subset of virtual keys.

### 2.6 Virtual Models & Virtual Model Providers
- **Virtual Model Providers**:
  - Define one or more virtual model providers (namespaces), each containing one or more virtual models — e.g., `virtual/moe`.
  - Uses consistent `<provider>/<model>` addressing across both real and virtual models (e.g., `llamacpp_yoshi/qwen3.8-flash-next`, `anthropic/claude-sonnet-5-5`, `virtual/moe`).
- **Two Virtual Model Types**:
  1. **Simple Virtual Model**:
     - Routes to a primary target (e.g., `llamacpp_yoshi/qwen3.8-flash-next`) with zero or more fallbacks (e.g., `anthropic/claude-sonnet-5-5`).
     - Supports **weighted** fallbacks/targets with weights summing to `100`.
     - **Fallback triggers** include:
       - Upstream provider is unavailable / unhealthy.
       - Target model is not listed / not available on the provider.
       - Target model does not support the capabilities/limits required by the incoming request (e.g., missing vision support, insufficient context window).
  2. **Complex Virtual Model**:
     - **Classifier model target**: Specifies the model that performs classification (e.g., `typesafe/jev-latest`).
     - **Classes (`n > 1`)**: A list of at least two classes, each defining:
       1. A list of **signals** (routing cues/criteria for the classifier).
       2. A list of **examples** (few-shot examples illustrating the class).
       3. A **target model** with optional **fallbacks**.
     - **Catch-all target model (required)**: Every complex virtual model must define a clear catch-all target model, used when:
       - The classifier selects it directly, or selects a phantom, always-present **"bail out"** class.
       - The classifier fails (unhealthy, timeout, unparseable response, etc.).
       - Pre-classification class pruning leaves `0` or `1` eligible classes (see below).
     - **Pre-Classification Candidate Pruning (Key Feature)**:
       - Before calling the classifier, prune the candidate classes according to two distinct criteria:
         - **Capabilities (primary target only)**: Filter by the capabilities/limits of the class's **primary target** provider/model only (e.g., `max_input_tokens`, vision support) — do **not** factor in the capabilities of fallback provider/models during pre-classifier pruning.
         - **Health (primary or any fallback)**: A class whose primary target is failing its health check **remains eligible** for classification as long as **at least one** of its fallback provider/models is passing its health check. (If neither primary nor any fallback is healthy, prune the class.)
       - **Short-circuit**: If pruning reduces the eligible class list to **0 or 1** classes, skip calling the classifier entirely and route to the **catch-all** target model.
- **Nesting & Cycle / Loop Detection**:
  - **Simple virtual models as targets (tentative leaning: no)**: Author leans against allowing a simple virtual model to be referenced directly as a target inside another virtual model, suggesting config-level reuse (e.g., YAML anchors/splatting) could cover that pattern instead.
  - **Loop detection (required)**: Enforce cycle detection (at config load time and/or runtime) to prevent routing loops (e.g., complex virtual model -> simple/complex virtual model -> back to the same complex virtual model).

### 2.7 Privacy & Data-Locality Enforcement
- **Privacy as a core focus**: Requests must be able to guarantee data stays on-prem / within the VPC (`local: true` providers only).
- **Model-name privacy modifier (`:local-only`)**:
  - Downstream callers can append a modifier such as `:local-only` to a virtual model name — e.g., `virtual/larry:local-only` (where `virtual/larry` normally routes to local models with cloud fallbacks like Anthropic).
  - Before applying normal routing logic, `marv` **prunes all non-local providers/models from the entire routing tree** (primary targets, fallbacks, catch-alls, classifiers, and any nested virtual models).
  - Fail-closed guarantee: if pruning leaves no eligible local target (or removes a non-local classifier/catch-all), the request must never fall through to a non-local provider.

### 2.8 Sticky Sessions & Graceful Escalation
- Sessions should be **sticky** to the chosen model (preserving KV-cache locality / conversational consistency and avoiding needless re-classification), **while supporting graceful escalation**.
- Example lifecycle: a session may initially route to a small, fast non-thinking model, and later grow out of that model (e.g., increasing complexity, context size, or new modalities).
- Design tension to balance: avoid re-running the classifier on *every* turn of a session, while also not locking into the first-turn classification forever.

### 2.9 Circuit Breaking & Load-Aware Spillover
- Support a **circuit-breaker** mechanism driven by live performance and saturation signals:
  - Rising **TTFT (Time to First Token)** and overall latency.
  - Request queuing / in-flight concurrency / waiting for available inference slots on a target (especially relevant for local servers with fixed slot counts like llama.cpp / vLLM).
- When a target trips its circuit breaker, **spill over to its fallback model** or optionally **trigger re-classification** (treating the saturated target as temporarily unavailable/degraded).

### 2.10 Observability, Logging & Metrics
- **No Web UI (for now)**: Configuration is loaded from a config file at startup; telemetry serves as the primary "output" surface.
- **Request/response & routing decision logging**:
  - Record structured request/response logs including routing decisions (virtual model path, candidate pruning, classifier choice/latency, fallback/circuit-breaker triggers, final upstream target).
  - Support capturing full **request and response bodies in debug mode** (disabled by default).
- **Bounded local retention**:
  - Keep recent logs/events in a finite store (e.g., a **ring buffer**) so local state remains bounded.
- **External telemetry export**:
  - Emit metrics and structured logs/traces in standard formats consumable by collectors such as **Grafana Alloy** (e.g., Prometheus `/metrics`, OTLP, structured JSON logs).

### 2.11 Dynamic Control Plane (API / MCP)
- Expose an **admin API and/or MCP layer** to inspect and tweak the **in-memory routing table** at runtime without editing the config file or triggering a full reload/restart.
- Primary motivating use case: an external agent monitoring live telemetry and making real-time routing adjustments (e.g., shifting weights, draining a struggling target, tuning thresholds, overriding targets).

### 2.12 Packaging & Deployment
- If implemented from scratch or by embedding an existing reverse proxy, the build system should produce **Docker/OCI images** and **Helm charts**.

## 3. Configuration DSL

*(To be populated as details arrive; emerging conventions: YAML-friendly with anchor/splat reuse, `<provider>/<model>` IDs with optional `:modifier` suffixes like `:local-only`, glob wildcards in `passthrough` and `alias`, weighted targets summing to 100.)*

## 4. Architectural Decisions & Open Questions

### Open Questions (To Clarify / Review Later)
- **Simple virtual model weights**: Clarify how weights summing to 100 interact with primary vs. fallback ordering (e.g., weighted load-balancing within the fallback pool, weighted primary pool + ordered fallback tiers, or strict priority when weights are omitted).
- **Virtual model nesting rules**: Finalize whether simple virtual models are disallowed as targets (favoring YAML splatting/anchors) while complex-to-complex nesting is permitted.
- **Pruning to 1 class**: Confirm whether the "0 or 1 eligible classes -> route to catch-all" rule assumes the catch-all is one of the classes or intentionally prefers catch-all over a single surviving specialized class (since the classifier didn't confirm the prompt actually matches that specialized class!).
- **`:local-only` edge cases**: Confirm exact behavior when `:local-only` prunes a complex model's classifier or catch-all (fail closed with a clear HTTP error vs. local fallback classifier), whether `:local-only` variants should also be advertised in `/v1/models`, and whether `local-only` can also be enforced via virtual keys or top-level rules.

### Initial Implementation Leanings (To Be Evaluated)
- **Option A — From scratch**: Single binary (leaning Go) with an embedded KV store for the initial implementation.
- **Option B — Extend/embed a reverse proxy**: e.g., HAProxy or Envoy.
- **Option C — Extend an existing AI gateway**: e.g., LiteLLM or Bifrost.

### Planned Next Steps (Once Spec Is Complete)
1. Launch three parallel research/review tracks:
   - Adversarial spec review (poke holes, find edge cases, ambiguities, failure modes).
   - Market / open-source survey (do any existing products/projects cover most of this spec?).
   - Implementation option analysis (Options A, B, and C above).
2. In parallel, draft a concrete config for the author's real-world use case.
3. Iterate additional mock configs exercising the full configuration DSL to drive a test suite.
