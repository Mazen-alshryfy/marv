# marv — Specification (v0.3)

> **Status:** v0.3 — Core design decisions locked in; ready for DSL test fixtures and Go implementation. Incorporates [configs/real-world.yaml](../configs/real-world.yaml), [docs/research/](research/), and adversarial hardening.

## 1. Overview & Vision

**marv** is a privacy-aware, local-first LLM model router built first and foremost to satisfy the author's real-world routing needs, with an expressive YAML configuration DSL. It takes inspiration from **Bifrost**, **LiteLLM**, **vLLM Semantic Router**, **OpenRouter**, and **llm-d**, while filling a gap none of them cover cohesively (see [market-survey.md](research/market-survey.md)).

### Killer Feature
- **Composable Virtual Models**: Define "virtual" models that carry their own routing rules, fallbacks, and LLM classifiers, with pre-classification capability/health pruning, fail-closed `:local-only` tree rewriting, and the ability to route to both **real models** and **other virtual models**.

---

## 2. Requirements & Features

### 2.1 Upstream Providers, Addressing & Real Models
- **Providers**: Define upstream model providers (e.g., `anthropic`, `openrouter`, `typesafe`, `strata[yoshi]`, `vllm[yoshi]`, `llamacpp[iapetus]`, etc.).
- **Canonical `<provider>/<upstream_id>` Addressing (Mandatory)**:
  - Every exposed model — local, non-local passthrough, aliased, or virtual — uses a mandatory `<provider>/` prefix (e.g., `openrouter/qwen/qwen3.8-27b`, `anthropic/claude-opus-5-5`, `llamacpp[iapetus]/ternary-bonsai-2.5-27b`, `virtual/coder`).
  - Provider IDs are parsed on the **first `/`** only, preserving multi-slash upstream model IDs (such as OpenRouter's `qwen/qwen3.8-27b` or HuggingFace-style vLLM IDs).
  - Legal provider ID characters include alphanumerics, `-`, `_`, `.`, `[`, `]`.
- **Keys & Keyless Providers**:
  - Configure **zero or more** upstream API keys per provider (supporting `${env.VAR}` interpolation).
  - Must support **keyless providers** (e.g., unauthenticated local `llama.cpp` / `vLLM` instances); downstream virtual-key headers are stripped before forwarding.
  - Multi-key providers support per-key `429` cooldown and `401`/`402` quarantine.
- **Data-Locality Flag (`local`)**:
  - Flag each provider as `local: true|false` to indicate whether data stays strictly on-prem / within the VPC.
- **Model Discovery, Capabilities & Caching**:
  - Actively discover models served by each `local` provider (`discover: true`) and maintain a queryable cache for downstream consumers.
  - **Native Capability & Limit Discovery**: Poll zero-cost upstream metadata endpoints where available (`llama.cpp` `/v1/models`, `/props` for runtime `n_ctx` + vision modalities + `total_slots`, `/slots` for live occupancy; `vLLM` `/v1/models` for `max_model_len` + `/metrics` for queue depth) combined with an **offline/embedded capability table** (never querying external APIs with private local model names). The table names exact model IDs and dated snapshots (no open-ended family wildcards), cites a vendor source per entry, carries token limits only for hosted vendor APIs (`max_input_tokens` only where the vendor publishes a maximum input separately from the context window, never derived), and is looked up by the upstream model ID only, never by an alias name. Precedence, lowest to highest: embedded table < provider `default_capabilities` < runtime discovery < per-model config. The table's token limits are dropped as a set for `local: true` providers and whenever a higher layer sets any token limit, so limits from different sources never mix. `embedded_capabilities: false` on a provider disables the table for it. Each resolved value keeps its provenance (`embedded_table` with the matched rule and its `source` URL, `provider_default`, `discovery`, or `model_config`; a later source such as a vendor model-metadata API is a new kind). Provenance never changes which requests are rejected. The client-facing capability-rejection text appends the kind of source (for the table: that it is marv's built-in table, overridable per model or with `embedded_capabilities: false`) but never the provider, upstream model or table rule, since for an aliased model the rule reveals the upstream ID; the decision record's `capability_rejections` (target, field, detail, source with rule and URL) and the dashboard carry the full provenance.
  - **Manual Metadata Overrides & Fail-Open Defaults**: Allow declaring/overriding capabilities and limits (`vision`, `tools`, `structured_outputs`, `reasoning`, `max_input_tokens`, `max_output_tokens`, `context_window`) in config at the provider or model level. **Capability checks fail open**: only filter out a model when a capability/limit is **known** (discovered, declared, or taken from the embedded table) to be insufficient — never artificially block a new or opaque model whose metadata is unknown (if the upstream rejects it at runtime, fall back or surface the upstream error).
  - **Capability-Aware Routing Guardrails**:
    - Never route a request with an image attachment to a model without vision support.
    - Never route a request that needs schema-constrained output to a model declared `structured_outputs: false`. A request needs it, in either dialect, when it carries a JSON-schema output format (OpenAI `response_format.type: "json_schema"`; Anthropic `output_config.format.type: "json_schema"`, or the deprecated beta top-level `output_format`) or any tool definition with `strict: true` (Anthropic and flat tools carry it on the tool, OpenAI Chat Completions on `tools[].function`). Deliberately **not** signals: forced tool use (Anthropic `tool_choice` `tool`/`any`, OpenAI `tool_choice` `"required"` or a named function) is a `tools` requirement only, so models that call tools well without schema-constrained decoding are not over-pruned; and OpenAI JSON mode (`response_format.type: "json_object"`) guarantees valid JSON but not schema adherence and is far more widely supported.
    - Never route a prompt whose `estimated_input_tokens + effective_max_output_tokens` exceeds a model's active context window (accounting for system prompts, tool schemas, image tile budgets, and a safety margin).
    - Use `github.com/infinigence/tokenestimate` (zero-allocation linear regression over character classes with sampling for huge prompts) plus multimodal image token budgets for fast, dependency-light token estimation.
- **Non-Local Passthrough**:
  - Optionally pass through non-local provider models with glob/wildcard patterns so downstream consumers can query and invoke them directly under `<provider>/<upstream_id>`:
    ```yaml
    anthropic:
      passthrough: ['claude-*-5-5']
    ```
- **Model Aliasing**:
  - Ordered, first-match-wins glob aliases per provider (avoiding unordered-map nondeterminism):
    ```yaml
    "strata[yoshi]":
      aliases:
        - match: "qwen3.8-flash-next*"
          as: "qwen3.8-flash-next"
    ```
  - If multiple live upstream models on the same provider collide onto one alias, surface an explicit warning / ambiguity status rather than silently flipping targets.

### 2.2 Health Checks & Model Availability
- **Coverage**: Health-check all:
  - Local providers and their discovered/aliased models.
  - Non-local providers and their curated, passed-through, and/or aliased models.
  - Any models or aliases referenced anywhere in routing rules or virtual models (targets, fallbacks, classifiers, catch-alls) even if **not** passed through downstream (e.g., `openrouter/moonshotai/kimi-k3.1-pro` used only as a fallback).
- **Zero-Cost Active + Passive Signals**:
  - **Active (zero-cost guarantee)**: Endpoint reachability + `/v1/models` presence + provider-native zero-cost probes (`llama.cpp` `/health`/`/slots`, `vLLM` `/health`/`/metrics`). Health checks must **never** incur API credits or token usage (no synthetic completions).
  - **Passive (from live traffic)**: Feed `401`/`402`/`403` (key quarantine), `429` (respect `Retry-After` / `retry-after-ms`), and `5xx`/`529` into health & cooldown state.
  - Handle HTTP `429` gracefully during probes without hammering upstreams or falsely flapping healthy models.
- **Downstream Visibility**:
  - Models with failing health checks **remain listed** in downstream model-listing endpoints with their appropriate health/availability status annotated (with an optional config/query toggle for strict clients that ignore custom status fields).
  - `GET /v1/models` serves both dialects with one superset response rather than switching on request headers. Each model has the OpenAI fields (`id`, `object: "model"`, `created`, `owned_by`), the Anthropic fields (`type: "model"`, `display_name`, `created_at`, `lifecycle: "active"`, and the always-present nullable `capabilities`, `deprecated_at`, `retires_at`, `line`, `max_input_tokens` and `max_tokens`) and the `marv_status`, `marv_status_reason`, `marv_local`, `marv_virtual` and `marv_capabilities` annotations. The envelope has `object: "list"`, `data`, `has_more`, `first_id` and `last_id` (`null` when the page is empty). Both official SDKs ignore fields they do not declare.
  - marv has no model creation dates: `created` is `0` and `created_at` is the Unix epoch (`1970-01-01T00:00:00Z`), the value the Anthropic API documents for an unknown release date, so responses are deterministic. `display_name` is the model ID.
  - `max_input_tokens` is the model's `max_input_tokens` capability, falling back to `context_window` (input can never exceed the window); `max_tokens` is `max_output_tokens`. Either is `null` when unknown. `capabilities`, `deprecated_at`, `retires_at` and `line` are always `null`: marv does not synthesise Anthropic's `capabilities` object, whose shape differs from `marv_capabilities` and which the API fills for every known capability, so a partial object would mislead.
  - Only `Exposed` catalog entries that pass the key's `allowed_models` are listed; `healthy_only=true` then drops non-healthy models. Anthropic paging (`limit` 1–1000, `after_id`, `before_id`, the two cursors mutually exclusive) is applied after those filters, over the list sorted by ID; Anthropic returns newest first, marv returns ID order. A `limit` outside 1–1000, or both cursors together, is a `400` (earlier versions ignored these parameters). Cursors are compared by ID, so a cursor that has left the list resumes where it would have been. Without `limit` the whole list is one page with `has_more: false`, so OpenAI clients, which do not page, see every model. `has_more` reports whether more models exist in the paging direction.
  - `GET /v1/models/{id}` returns one model object. The ID may contain `/` and may be sent raw or percent-encoded. A model the list would not show to that key gets `404`, the same as one that does not exist.

### 2.3 API Dialects & Protocol Translation
- Speak **OpenAI-compatible** (`/v1/chat/completions`, `/v1/models`, and `POST /v1/responses` as same-dialect passthrough only: no translation, no retrieve/cancel endpoints, and server-held state only on concrete models; see the README) and **Anthropic-compatible** (`/v1/messages`, `/v1/messages/count_tokens`, `/v1/models`) dialects both downstream and upstream.
- **Lossless Same-Dialect Passthrough**: When downstream and upstream share a dialect, pass the payload through with minimal rewriting (`model` and auth headers only) so vendor/beta fields (`cache_control`, extended thinking signatures, `reasoning_effort`, custom sampling params) survive intact.
- **Native Multi-Dialect Providers**: A provider may declare every dialect it serves natively (`dialects: [openai, anthropic]`, primary first). The declared list is the only source of truth: a request in any declared dialect is passed through losslessly to that dialect's endpoint, and an undeclared dialect is never sent. Native passthrough is always preferred over translation.
  - The primary dialect is used for discovery, health checks and classifier calls, all against `base_url`. `dialect_base_urls` may relocate only non-primary dialects; its values are normalised like `base_url`.
  - For a `local: true` provider every `dialect_base_urls` entry must share `base_url`'s scheme and host (the port may differ) unless `dialect_base_urls_allow_remote: true` is set, so `local` continues to identify a single vetted host for `:local-only` traffic.
  - Upstream auth style per dialect defaults to bearer on the OpenAI wire and `x-api-key` on the Anthropic wire, with a bearer token added when an OpenAI-primary provider is spoken to in Anthropic. `dialect_auth: {<dialect>: bearer | x-api-key | both}` overrides it.
  - Dialects are never probed. An upstream `404`/`405` to a declared non-primary dialect is relayed without fallback, logged once per provider and dialect (`declared_dialect_unsupported`) and counted in `marv_declared_dialect_unsupported_total`.
  - Circuit-breaker and drain state is per model and provider and is shared by all of a provider's dialects.
  - Decision records carry `client_dialect`, `upstream_dialect`, `translated`, and `upstream_host`.
- **Token Counting (`POST /v1/messages/count_tokens`)**: Authenticated, allow-listed and resolved exactly like `/v1/messages` (rules, `catch_all`, `:local-only` pruning and the pre-egress guard), with two differences: the LLM classifier is never invoked and no sticky-session pin is read or written.
  - A complex virtual model resolves to its `catch_all`, so its count comes from the `catch_all` target's tokenizer, which may differ from the class that later serves the real request. `X-Marv-Model` on an upstream answer names the model that answered.
  - The request, with only `model` rewritten, goes to the first plan candidate that speaks Anthropic natively and is not drained, saturated or circuit-broken, at `<anthropic base URL>/v1/messages/count_tokens`, bounded by `min(server.timeouts.ttft, 5s)` (`5s` if unset), since clients usually block on the count before sending the real request. There is no fallback to a second candidate.
  - An upstream `401`/`402`/`403` still falls back to the estimate but logs a `count_tokens_upstream_auth_failed` warning once per provider (provider, status and upstream host; never the key or body), so a broken key does not go unnoticed.
  - If no candidate qualifies, or the upstream answers anything other than `2xx` or `400`/`413`/`422` (for example `404`/`405` from a server without the route, `401`/`429`/`5xx`, a timeout or a malformed body), marv answers `200 {"input_tokens": N}` from its own `tokenest` estimate. `X-Marv-Token-Count` is `upstream` or `estimated`. Policy errors (`401`, `403` for `allowed_models` or `:local-only`, `404` for an unknown model, `400` for a bad modifier) are returned as on `/v1/messages`.
  - Count requests never feed circuit breakers, passive health, key quarantine or `declared_dialect_unsupported`, and are not routing decisions: they stay out of the ring buffer, `marv_requests_total` and the latency histograms, and are counted only in `marv_count_tokens_total{source,reason}`.
- **Cross-Dialect Translation**: Invoke bidirectional OpenAI <-> Anthropic translation (request, non-streaming response, and streaming SSE state machine including tool calls, vision, and reasoning) only when crossing dialects. A request that cannot be translated for a candidate moves on to the next candidate (`400` only if none can take it and none failed for a retryable reason, which otherwise keeps its own status). Malformed `2xx` bodies, in-band stream errors and streams without a terminal event are failures, never clean completions: pre-commit they fall back, post-commit the client receives a dialect-correct error event.
- **Pre-First-Byte Fallback Boundary**: Runtime retries/fallbacks (`429`, `5xx`, connect/TTFT timeout, context-overflow `400`) are permitted only **before** the first response byte/SSE chunk is flushed to the client. For streaming requests marv withholds its own status and headers until the first upstream SSE `data:` event, so the TTFT deadline (`server.timeouts.ttft` + `server.timeouts.ttft_per_1k_tokens` per 1k estimated input tokens) is a pre-commit failure that can fall back; exhausting all candidates on it returns `504`. Upstream SSE comment keepalives do not extend the deadline.
- **Client Cancellation Propagation**: Immediately cancel upstream HTTP contexts when the downstream client disconnects so local `llama.cpp`/`vLLM` GPU slots are freed immediately.

### 2.4 Virtual Keys (Downstream Access)
- Define named virtual keys for downstream consumers (accepting keys via either `Authorization: Bearer` or `x-api-key` depending on client SDK).
- Require at least one `virtual_keys` entry unless `server.allow_anonymous: true` is explicitly opted in (fail closed against accidental unauthenticated relays).
- Support optional per-key policies (e.g., `allowed_models`, forced `local_only`, debug-logging opt-in). `allowed_models` is evaluated against the client's requested base model name (prior to CEL routing rule or `routing.catch_all` rewriting) and also filters `GET /v1/models` responses.

### 2.5 Top-Level Routing Rules & Catch-All
- **CEL Routing Rules**: Ordered list of top-level routing rules (first match wins) evaluated via CEL (`github.com/google/cel-go`), scoped globally (`all`) or to a subset of virtual keys.
  - Example: `model.matches("\\bs(?:ystem)?-?(?:1|one)$")` -> `virtual/system-1`.
- **Top-Level `catch_all`**: Optional default target (e.g., `virtual/coder`) that applies **only** when no routing rule matched **and** the requested model is **not** an explicitly known model (discovered, passed-through, aliased, or virtual). This ensures direct requests to known models like `anthropic/claude-opus-5-5` or `virtual/large` are never hijacked by the default catch-all.

### 2.6 Virtual Models & Virtual Model Providers
- **Virtual Model Providers**: Define one or more virtual model namespaces, each exposing virtual models under `<virtual_provider>/<model>` (e.g., `virtual/coder`, `virtual/small`).
- **Two Virtual Model Types**:
  1. **Simple Virtual Model**:
     - Wraps a `route:` block containing a primary `target`, optional weighted `fallbacks` (weights summing to `100`), and an optional **`local_fallback`** (used when `:local-only` prunes non-local targets/fallbacks without complicating normal weights).
     - Fallback triggers: provider unavailable/unhealthy, model unlisted, capability/context mismatch, circuit breaker open, or pre-first-byte runtime errors (`429`, `5xx`, connect/TTFT timeout, context-overflow `400`).
  2. **Complex Virtual Model**:
     - **`classifier`**: Classifier route (target + optional `local_fallback`, e.g., `typesafe/jev-latest` with `local_fallback: llamacpp[iapetus]/ternary-bonsai-2.5-27b`). Invoked with bounded input projection (text summary/truncation + modality/tool markers so oversized/image prompts don't break a small classifier) and constrained enum output + strict timeout.
     - **`classes` (`n > 1`)**: Each class defines `name`, `signals`, `examples`, and a `route` (target + optional fallbacks + optional `local_fallback`).
     - **`catch_all` (required)**: Route (supporting fallbacks & `local_fallback`) used when the classifier selects it or a phantom `"bail out"` class, when the classifier fails/times out, or when pre-classification pruning leaves `0` eligible classes. **`catch_all` is never filtered/blocked by capability checks** — it is the terminal escape hatch (still respecting `:local-only` privacy pruning and health/fallbacks); the request is forwarded and any upstream error is returned downstream as-is.
     - **Pre-Classification Candidate Pruning (Key Feature)**:
       - Filter candidate classes before invoking the classifier:
         - **Capabilities**: Checked against the class's **primary target** only (do not factor in fallback capabilities during pruning), *plus* ensure that if the primary is unhealthy, at least one fallback that keeps the class alive is **both healthy AND capability-compatible** (preventing post-classification dead-end classes).
         - **Health**: A class whose primary target is failing health checks remains eligible if at least one capable fallback is passing its health check.
       - **Short-circuit & 2-way classification**:
         - If pruning reduces the eligible class list to **`0`** classes: skip the classifier entirely and route directly to `catch_all`.
         - If pruning reduces the eligible class list to **`1`** class: still invoke the classifier as a **2-way classification** (`sole_surviving_class` vs. `bail_out` -> `catch_all`), ensuring specialized classes (e.g., a sole vision model) remain reachable while allowing the classifier to bail out when the prompt doesn't actually fit that class.
- **Nesting, YAML Reuse & Cycle Detection**:
  - **YAML anchor/alias splatting**: Anchoring a simple virtual model's `route:` block (`&route_small`) lets complex classes, classifiers, and catch-alls reuse it cleanly (`route: *route_small`, `classifier: *route_system_1`, `catch_all: *route_medium`) without needing simple virtual models as direct references.
  - **Complex -> Complex nesting**: Supported up to a configurable `max_nesting_depth` (default `3`), using request-scoped bottom-up DAG reachability for eligibility.
  - **Mandatory Cycle Detection**: Enforced both statically on config load / every dynamic control-plane mutation (DFS over the routing graph) AND defensively via a per-request visited-set / hop counter at runtime.

### 2.7 Privacy & Data-Locality Enforcement
- **Privacy as a core invariant**: Guarantee requests marked local-only never transmit data off-prem / outside the VPC (`local: true` providers only).
- **Model-Name Modifier (`:local-only`)**:
  - Downstream callers can append `:local-only` to a model name (e.g., `virtual/coder:local-only`, `virtual/system-1:local-only`).
  - Parsed strictly from the right against an explicit modifier allowlist (preventing collisions with model tags like `ollama/llama3:8b` and rejecting unrecognized `:` modifier typos rather than letting passthrough globs or `routing.catch_all` match them). Note: in-band modifier typo detection keys on the `:` delimiter (colon-less slips like `virtual/coder-local-only` are indistinguishable from unknown model names and reach `routing.catch_all`); for sensitive workloads, issue dedicated virtual keys with `force_local_only: true`.
  - **Tree Pruning & `local_fallback` Activation**: Before normal routing runs, prune all non-local providers/models from the entire routing tree (primaries, fallbacks, catch-alls, classifiers, nested virtual models). Where a pruned route/classifier defines a `local_fallback` (which must itself be `local: true`), promote it.
  - **Fail-Closed Guarantee**: If no eligible local target or local classifier remains after pruning (and `local_fallback` substitution), fail closed with an explicit HTTP error (`403`/`503`).
  - **Defense-in-Depth**:
    - Include `local_only` in sticky-session keys.
    - Enforce a hard **pre-egress transport assertion** (`if req.LocalOnly && !provider.Local { abort }`) right before dialing upstream.
    - Disable upstream HTTP redirects, never auto-fetch remote `image_url`s on `:local-only` (and guard against SSRF), and redact request/response bodies from external telemetry exports on `:local-only` requests even in debug mode.

### 2.8 Sticky Sessions & Graceful Escalation
- Sessions are **sticky** to the chosen target (preserving KV-cache locality and avoiding per-turn classification), while supporting **graceful escalation** as a session outgrows its initial model.
- **Session Identification**: Deterministic hierarchy — explicit `X-Marv-Session-ID` header -> `prompt_cache_key` -> `metadata.session_id` -> session component embedded in Anthropic `metadata.user_id` -> `metadata.user_id` + first user turn -> fallback multi-turn prefix hash (`>= 2` user turns, mixing system prompt + first user turn), always hashed to fixed size and scoped by `(virtual_key, requested_model, local_only)`. Note: clients that inject volatile content (e.g., timestamps or per-turn reminders) into the system prompt should pass an explicit `X-Marv-Session-ID` header for reliable pinning.
  - *Embedded session*: Claude Code puts a per-conversation session ID inside `metadata.user_id`, either as a JSON-encoded object (`{"device_id":…,"account_uuid":…,"session_id":…}`, current) or as a legacy `user_<hash>_account_<id>_session_<uuid>` string. Only the session component is hashed, so the hint is as strong as `metadata.session_id`: stable from the first turn and independent of the system prompt. The device/account parts are ignored because they are shared by all of that user's conversations.
  - *User + first turn*: any other non-empty string `user_id` is hashed together with the first user turn's text, which pins from the first turn and stays stable for the life of the conversation. The system prompt is deliberately excluded so volatile system prompts do not break the pin. Residual risk: the same user opening two conversations with an identical first message shares one pin (acceptable: same user, same opening); a client that sends one constant `user_id` for all its end users degrades this to a first-message-only hash.
  - `user_id` is client-controlled: non-string, empty or blank values are ignored, and values over 1 KiB are never parsed for a session component (they are still usable, hashed, as a plain user ID).
- **Escalation**: Hard triggers (context budget exceeded, new modality/vision, unhealthy/drained/circuit-broken pin) escalate immediately and re-run classification; between triggers a session stays pinned. `sessions.escalation_policy` sets which classes that classification may pick: `high_water_mark` (the default) prunes classes declared before the class the session last reached in that complex model (its floor, kept per model for the life of the session), preventing ping-pong oscillation back down to smaller models; `reclassify_on_trigger` offers every eligible class, so a trigger can move a session to a smaller model and a later trigger back up again. A turn served by a complex model's `catch_all` reaches no class: the next turn reclassifies, and under `high_water_mark` the floor still applies. Note: `high_water_mark` treats complex virtual model `classes` declaration order in YAML as ascending capability/size tier order (order classes from smallest/cheapest to largest/most capable).

### 2.9 Circuit Breaking & Load-Aware Spillover
- **"Sticky Until Saturated" spillover**: Track live saturation and latency signals:
  - Local server slot occupancy / queue depth (`llama.cpp` `/slots`, `vLLM` `/metrics` `num_requests_waiting`, and `marv`'s own in-flight concurrency).
  - Token-normalized TTFT / inter-token latency (avoiding false trips on legitimate long-context prefills) + upstream `Retry-After` / error rates.
  - Support both per-model and shared host/provider circuit-breaker scopes (preventing spillover onto the same saturated GPU) with hysteresis and single-canary Half-Open recovery.
- When tripped, spill over to fallback (or trigger a bounded re-classification excluding the saturated target).
  - vLLM queue depth (`circuit_breakers.*.queue_depth_open` / `queue_depth_close`, default `8` / `open/2`, `0` disables) is a preference, not a gate: a saturated provider is ordered after every other candidate and is still used when none of them serves the request, so queue saturation alone never rejects a request. A sticky pin on it escalates. A reading stays valid for `2 x discover_interval` + the probe timeout.

### 2.10 Observability, Logging & Metrics
- **No Web UI in the core spec**: Config file at startup + telemetry as primary output. The opt-in read-only admin dashboard (§2.13) is an additive inspection surface on the isolated admin listener; it changes no routing/privacy semantics.
- **Structured Logging & Routing Decisions**: Record structured JSON logs (`log/slog`) covering every routing decision (rule match, virtual model traversal, pruning reasons, classifier outcome/latency, fallback/circuit-breaker triggers, final upstream target).
- **Debug Body Logging (Memory-Safe & Redacted)**: Optional capture of request/response bodies in debug mode, strictly scrubbing auth headers (`Authorization`, `x-api-key`), stripping/truncating base64 image blobs, and excluding `:local-only` bodies from external export.
- **Trace Spans (optional OTLP)**: A server span per request, a client span per classifier call and per upstream attempt (key try or fallback candidate), routing metadata only, outcomes as fixed `error.type` codes. Sampling is parent-based: a caller `traceparent` decides by its sampled flag; a request without one is sampled by `telemetry.otlp.sample_ratio` (trace-ID ratio, default 1).
- **Bounded Local Retention**: Fixed **byte-capped** in-memory ring buffer so RAM remains strictly bounded even under multimodal traffic.
- **Grafana Alloy Export**: Native Prometheus `/metrics` (TTFT, token counts, circuit breakers, pruning/fallbacks, slot utilization), JSON stdout logs (Loki), and optional OTLP traces (Tempo). Implemented: TTFT, pruning/fallbacks, circuit-breaker state (`marv_circuit_breaker_state`), llama.cpp slot utilization with marv's per-provider in-flight count, and vLLM queue depth (`marv_provider_*`), the gauges read from live state at scrape time; and token counts (`marv_tokens_total{upstream_provider,upstream_model,direction}`) taken from the upstream's reported `usage` of each relayed response (non-streaming bodies and the final usage events of streams, in all three API shapes, translated or not), never estimated. Responses that report no usage are counted in `marv_token_usage_missing_total`. Cached and reasoning sub-counts are not split out: input includes cached tokens and output includes reasoning tokens.

### 2.11 Dynamic Control Plane (API / MCP)
- Expose an **Admin REST API** and **MCP server** (`github.com/modelcontextprotocol/go-sdk`) on a **network-isolated admin listener/port** with dedicated admin credentials (separate from inference Virtual Keys).
- Allows agents monitoring live telemetry to inspect state/ring-buffer logs and tweak the **in-memory routing table** atomically (`atomic.Pointer[RoutingSnapshot]`) without editing config files or restarting.
- **Safety Guardrails**:
  - **Immutable security/privacy boundaries**: Provider URLs, upstream API keys, `local` flags, and `:local-only` enforcement are **config-immutable** (cannot be altered via API/MCP).
  - **CAS + Dry-Run + Rollback**: Support ETag/version optimistic concurrency, `plan` (dry-run validation including full cycle detection and weight checks), optional TTL-bounded overrides (e.g., "drain `vllm[yoshi]` for 15m"), and 1-call rollback.
  - **Audit Log**: Record all runtime mutations in a structured audit stream.

### 2.12 Packaging & Deployment
- Produce multi-arch **Docker/OCI images** (`CGO_ENABLED=0` static Go binary on `distroless/static:nonroot`) and **Helm charts** (stateless `Deployment` in v1 with `ConfigMap` + `Secret` env vars + `/healthz`/`/readyz`/`/metrics` + Alloy annotations).

### 2.13 Read-Only Admin Dashboard (GitHub SSO)
- **Opt-in & isolated**: `dashboard.enabled` (default `false`). The dashboard is mounted on the **isolated admin listener** under `/dashboard/` — never on the data plane, never through the control-plane admin key. It is strictly **read-only** (no mutation endpoints; the only non-`GET` route is `POST /dashboard/logout`) and exposes **no secrets**: upstream API keys, virtual key secrets, the admin key, the session secret, and request/response bodies are never surfaced. Because the admin listener also serves unauthenticated `/metrics`, `/healthz` and `/readyz` plus the admin-key-gated control plane, any public route to the dashboard must be restricted to `/dashboard/` — and since that listener defaults to loopback, publishing the dashboard means changing `server.admin_listen` (which then requires `server.admin_key`).
- **Authentication — GitHub SSO**:
  - GitHub OAuth **authorization-code flow with PKCE** (S256) + one-time `state` nonce sealed in a short-lived (10 min) `HttpOnly` pending-auth cookie (CSRF-safe callback).
  - Successful login sets a **stateless `HttpOnly` session cookie**: an AES-256-GCM sealed payload (`login`, validated `https://` GitHub avatar/profile URLs, `iat`/`exp`, a random `jti`, and the authorizing source/org) keyed by HKDF from the decoded bytes of `dashboard.session_secret` — survives pod restarts, needs no shared state, and carries **no GitHub token**. `dashboard.session_secret` is required, base64-encoded, and must decode to >= 32 random bytes: `/dashboard/login` hands sealed ciphertext to unauthenticated callers, so a low-entropy secret is offline-guessable. `dashboard.session_ttl` defaults to `12h` and is bounded to `1s`–`7d`. The pending-auth and session cookies derive **separate keys with separate cryptographic purposes**, so neither can be replayed as the other.
  - **Fail-closed allow-list**: at least one of `dashboard.allowed_users` (GitHub logins, case-insensitive) or `dashboard.allowed_orgs` is required; no allow-list entry ⇒ 403. Org membership is checked with `GET /user/memberships/orgs/{org}` per configured org — **not** `GET /user/orgs`, which is paginated at 30 entries per page and would silently deny operators in many orgs. `read:org` is requested only when `allowed_orgs` is set; if GitHub answers 403 (missing scope or app approval) the login fails with a 502 that says so rather than guessing. Only `state: active` membership authorizes; `pending`/`inactive` do not.
  - **Revocation**: a user authorized via `allowed_users` is re-checked against that list on every request, so editing the list cuts a session off immediately **even when `allowed_orgs` is also configured**. A session authorized only via an org is not re-checked per request but is bounded to 1 hour (org sessions older than that are refused) and dies when `allowed_orgs` no longer names the authorizing org. Logout adds the cookie's `jti` to a denylist, so a stolen cookie is revoked server-side instead of merely being cleared from one browser. Session cookies are additionally rejected when `iat` is older than `dashboard.session_ttl`.
  - `dashboard.base_url` is **required** when the dashboard is enabled and drives the OAuth `redirect_uri` and the `Secure` cookie flag; the request `Host` / `X-Forwarded-Proto` are never trusted, so a spoofed `Host` cannot poison the `redirect_uri` GitHub validates and a dashboard reachable over plain HTTP cannot silently issue a session cookie without `Secure`. It must be an origin with no path/query/fragment, and `http://` is accepted only for loopback hosts (an unencrypted dashboard would carry a high-privilege authenticated session).
- **Views** (single embedded SPA, no build step, no external assets other than the session avatar fetched from GitHub’s CDN, which the CSP allows by host; 10 s auto-refresh; expanded rows, filter focus, selection and scroll survive a refresh):
  - **Global routing rules**: ordered CEL `routing.rules` (scope/when/target), top-level `catch_all`, `max_nesting_depth`, `response_model_mode`, sticky-session config, and virtual-key policies (allowed_models globs, flags — secrets excluded).
  - **Providers & discovered models**: provider cards (type/dialect/local/discover, key count, aliases, passthrough, slots, probe status) and a model table with badges — `LOCAL` (served by a `local: true` provider), `LOCAL-CAPABLE` (a virtual model with at least one local target *somewhere* in its rules — i.e. a `:local-only` request still has a candidate, even though ordinary requests may leave the LAN; evaluated with the router's own `:local-only` pruning rules, including complex models' classifier requirements, over a cycle-safe traversal), `VIRTUAL`, health (`FAILED`/`RATE-LIMITED`/`AMBIGUOUS`/`UNKNOWN`), and visibility-class markers (`ALIASED`/`PASSTHROUGH`/`HEALTH-CHECKED`). **Default visibility**: local-discovered, aliased, passthrough, and routing-referenced (health-checked) models; everything else (e.g. discovered-but-never-surfaced upstream models) is hidden behind a “show all” toggle.
  - **Health failures**: failing providers/models with reasons + last-checked, circuit-breaker scopes/states, active drains, live route overrides.
  - **Capability gaps**: models with unknown (nil) capability attributes, classified **auto-discoverable** (llama.cpp/strata `/props`: vision, `n_ctx`; vLLM `max_model_len`) vs **manual-config-only** (`tools`, `structured_outputs`, `reasoning`, `max_output_tokens`, …). Values filled from the embedded capability table count as known, so they are not *unknown*, but the view lists them as **from table** with the matched rule and a link to its source, since they can reject requests and an operator may need to override them. The models view marks table-filled values `†` and gives every value's source in its tooltip.
  - **Metrics**: per-model requests/errors (counting both HTTP 4xx/5xx and transport/timeout `status="0"` failures, without double-counting absorbed raw upstream rows behind aliases), duration p50/p95, TTFT p50/p99 (interpolated from the Prometheus histograms), fallback counts; plus overview counters (versions, sessions, ring buffer). Histograms are shaped for the workload marv actually proxies (long local completions): duration buckets to 10 m, TTFT buckets to 5 m. A quantile landing in the implicit `+Inf` bucket is reported as a **lower bound** (rendered `> value`) instead of being dropped — silently losing the latency columns of exactly the slow models an operator is looking for is worse than an imprecise number.
  - **Rendered routing rules**: clicking a virtual model expands its effective routing (base config + live control-plane overrides, flagged) — target, weighted fallbacks, `local_fallback`, classifier, classes (signals/examples), and catch_all — plus its `:local-only` (local-capable) evaluation.
  - **Hardening**: `Cache-Control: no-store` plus `X-Frame-Options`/`X-Content-Type-Options`/`Referrer-Policy` and a per-response CSP nonce (`default-src 'none'`, `script-src 'nonce-…'`, `connect-src 'self'`, `frame-ancestors 'none'`, `form-action 'self'`) wrapped once around the dedicated `/dashboard` sub-mux so every dashboard response — including mux-generated 404/405/redirects — carries the baseline security headers; the single inline script is nonce-bearing and the UI escapes every interpolated upstream-controlled string (model IDs, probe reasons, class examples). Exact route matching (`GET /dashboard/{$}`, `GET /dashboard` → 302 `/dashboard/`) rejects unknown paths with 404 and unknown `/dashboard/api/*` paths with JSON 404s; `POST /dashboard/logout` is the dashboard's only non-`GET` route (405 with `Allow: POST` for other methods, and guarded against cross-origin POSTs via `http.CrossOriginProtection`). `/dashboard/api/session` returns a dedicated `SessionView` DTO (`login`, `avatar`, `html_url` only). Provider `base_url`s are surfaced for triage with any userinfo/query stripped; upstream keys, virtual key secrets, the admin key, and the session secret never appear in the state document (covered by test).

---

## 3. Configuration DSL

See the living reference config at [configs/real-world.yaml](../configs/real-world.yaml). Key DSL conventions:
- **YAML 1.2** parsed via `go.yaml.in/yaml/v3` (actively maintained successor to archived `gopkg.in/yaml.v3`).
- **`${env.VAR}`** interpolation for upstream keys and virtual keys. Any scalar value is expanded, and an unset or empty variable fails startup; write `$${env.VAR}` for the literal text `${env.VAR}` (for example in a classifier example that mentions the syntax).
- **Standard YAML anchors/aliases** (`route: &route_small` -> `route: *route_small`, `classifier: *route_system_1`, `catch_all: *route_medium`) for zero-duplication reuse across simple and complex virtual models.
- **CEL expressions** (`github.com/google/cel-go`) for top-level `routing.rules`.
- **Mandatory `<provider>/<upstream_id>`** model IDs + strict right-hand `:local-only` modifier.

---

## 4. Architectural Decisions & Open Questions

### Decisions Locked In (v0.3)
- **Implementation Path — Option A (Go from scratch, pure in-memory v1 + hybrid Apache-2.0 dialect reference)**: See [implementation-options.md](research/implementation-options.md). Single static Go binary, `net/http`, `atomic.Pointer` snapshots, pure in-memory store behind an `internal/store` interface, lossless same-dialect passthrough + cross-dialect translator informed by Apache-2.0 Bifrost & Agent Router.
- **Deployment Topology (v1)**: Single-replica stateless Helm `Deployment` (pure in-memory state; MCP overrides and sticky sessions reset on restart; `bbolt` or shared Redis state deferred to a future phase if ever needed).
- **Mandatory `<provider>/` prefix** across all providers (including OpenRouter: `openrouter/qwen/qwen3.8-27b`).
- **Top-level `routing.catch_all`** fires only when no rule matched AND the requested model is not an explicitly known model.
- **`local_fallback` + fail-closed**: Supported on both simple routes and complex classifiers (must reference a `local: true` provider); when `:local-only` leaves no healthy local target/classifier, fail closed.
- **Fail-Open Capabilities vs. Fail-Closed Privacy (Core Principle)**:
  - **Capability checks fail open**: Prune/reject a target only when a capability or token limit is *known* (discovered or configured) to be insufficient; unknown metadata passes through, and `catch_all` is never capability-checked.
  - **`:local-only` checks fail closed**: A provider is non-local unless explicitly `local: true`; if `:local-only` pruning (plus `local_fallback`) leaves no healthy `local: true` target or classifier, abort with `403`/`503` — never leak data off-prem.
- **Pre-classification pruning & `catch_all` semantics**:
  - `0` surviving classes -> skip classifier, route to `catch_all`.
  - `1` surviving class -> always run 2-way classification (`sole_class` vs. `bail_out` -> `catch_all`).
  - `catch_all` is **never** capability-checked; it forwards the request and returns any upstream error downstream.
- **Fallback weights (v1)**: Single weighted fallback pool per route (weights summing to `100`), extensible to multi-tier ordered pools later.
- **Response `model` attribution**: Echo the requested model (e.g., `virtual/coder`) in the JSON response `model` field by default, and expose actual routing metadata in `X-Marv-Model` / `X-Marv-Route` response headers (configurable per virtual model or globally).
