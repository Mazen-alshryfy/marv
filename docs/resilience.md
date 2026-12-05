# Sticky sessions, model escalation and circuit breakers

Three mechanisms keep conversations on a good model and keep traffic off a struggling one.

## Configuration schema

The keys this page covers, with defaults. `<angle brackets>` are placeholders; this is a map of the schema, not a loadable config.

```yaml
sessions:
  enabled: false                   # default false: sticky sessions are opt-in
  ttl: 45m
  max_entries: 10000
  escalation_policy: high_water_mark   # high_water_mark (default) | reclassify_on_trigger

circuit_breakers:
  default:                         # every value shown is the default
    ttft_threshold: 5s
    ttft_per_1k_tokens: 500ms
    slot_utilization_open: 0.90    # llama.cpp slots busy / total
    slot_utilization_close: 0.70
    queue_depth_open: 8            # vLLM / Ollaya requests waiting; 0 disables
    queue_depth_close: 4           # default open / 2; must be < open
    consecutive_errors: 3
    cooldown: 30s
  pools:                           # default none
    <gpu_pool name>:               # any subset of the keys above, for providers with that gpu_pool;
      queue_depth_open: 0          # each key set here overrides the default, the rest inherit
                                   # (a pool that sets only queue_depth_open gets half of it as close)

server:
  timeouts:                        # every value shown is the default
    ttft: 30s                      # first upstream SSE event, streaming requests
    ttft_per_1k_tokens: 500ms      # extra allowance per 1k estimated input tokens
    stream_idle: 60s
    non_stream: 10m
    dial: 5s
    health_check: 3s

providers:
  <name>:
    gpu_pool: <name>               # default none: the provider has its own breaker scope
    discover_interval: 30s         # default 30s; queue/slot readings stay valid for 2x this
                                   # plus the probe timeout
```

## Sticky sessions and escalation

Sticky sessions are **opt-in** (`sessions.enabled`, default `false`). Once on, a session sticks to the target it was first routed to. That preserves KV-cache locality on local servers and avoids classifying every turn. A session moves only when it has to, and only upward.

```yaml
sessions:
  enabled: true
  ttl: 45m
  max_entries: 10000
  escalation_policy: high_water_mark   # or reclassify_on_trigger
```

### Identifying a session

marv looks for, in order: an explicit `X-Marv-Session-ID` header, `prompt_cache_key`, `metadata.session_id`, a session component embedded in Anthropic `metadata.user_id`, `metadata.user_id` plus the first user turn, and finally a prefix hash of a multi-turn conversation (at least 2 user turns, mixing the system prompt and first user turn). Whatever is found is hashed to a fixed size and scoped by `(virtual_key, requested_model, local_only)`.

- **Claude Code and other Anthropic clients** that send `metadata.user_id` are pinned from the first turn. Claude Code embeds a per-conversation session ID in it, either as a JSON object (`{"device_id":…,"account_uuid":…,"session_id":…}`, current) or as a legacy `user_<hash>_account_<id>_session_<uuid>` string. Only the session component is hashed; the device and account parts are shared by all of that user's conversations and are ignored.
- **Any other non-empty string `user_id`** is hashed with the first user turn's text. It pins from the first turn and stays stable for the conversation, because the system prompt is deliberately excluded. Residual risk: the same user opening two conversations with an identical first message shares one pin, and a client that sends one constant `user_id` for all its end users degrades this to a first-message-only hash.
- `user_id` is client-controlled: non-string, empty and blank values are ignored, and values over 1 KiB are never parsed for a session component (they are still usable, hashed, as a plain user ID).
- **Other clients**, especially ones that inject volatile content (timestamps, per-turn reminders) into the system prompt, should send `X-Marv-Session-ID` for reliable pinning.

### Escalation

Hard triggers escalate a session immediately and re-run classification: the context budget is exceeded, a new modality appears (an image), or the pinned target is unhealthy, drained or circuit-broken. Between triggers the session stays pinned. `sessions.escalation_policy` decides which classes that classification may pick:

- **`high_water_mark`** (default) prunes classes declared *before* the class the session last reached in that complex model (its floor, kept per model for the life of the session). No ping-pong back down to smaller models. This treats the order of `classes` in YAML as ascending capability: **list classes from smallest and cheapest to largest.**
- **`reclassify_on_trigger`** offers every eligible class, so a trigger can move a session to a smaller model and a later trigger back up.

A turn served by a complex model's `catch_all` reaches no class: the next turn reclassifies, and under `high_water_mark` the floor still applies.

## Circuit breakers and load-aware spillover

marv is "sticky until saturated": it tracks live saturation and latency per provider and, when a target trips, spills to a fallback (or, for a complex model, re-classifies without the saturated target).

```yaml
circuit_breakers:
  default:
    ttft_threshold: 5s
    slot_utilization_open: 0.90      # llama.cpp slots busy / total
    slot_utilization_close: 0.70
    queue_depth_open: 8              # vLLM / Ollaya requests waiting; 0 disables
    queue_depth_close: 4
    consecutive_errors: 3
    cooldown: 30s
  pools:
    yoshi-gpu-0:                     # providers sharing gpu_pool: yoshi-gpu-0
      slot_utilization_open: 0.95
      queue_depth_open: 0
```

- **Signals:** llama.cpp slot occupancy (`/slots`), vLLM and Ollaya queue depth (`vllm:num_requests_waiting`, `ollaya_requests_queued`), marv's own per-provider in-flight count, token-normalized time-to-first-token (so a legitimate long-context prefill does not trip it), upstream `Retry-After`, and consecutive errors.
- **Scopes:** per model, or shared across a `gpu_pool` so a spillover never lands on the same saturated GPU. Hysteresis (`open`/`close` thresholds) prevents flapping, and recovery goes through a single canary request (half-open).
- **Queue depth is a preference, not a gate.** A saturated vLLM or Ollaya is demoted behind every other candidate but is still used when nothing else is eligible, so queue saturation alone never causes a `503` or `403`. A sticky pin on it escalates. `queue_depth_open` defaults to `8` and `queue_depth_close` to `4` (half of open); `0` disables. A reading stays valid for `2 × discover_interval` plus the probe timeout.
- **Context-overflow `400`s** fall back to the next candidate without counting against health or breakers.
- Breaker and drain state is keyed by model and provider, **not** by dialect: an error on one dialect opens the breaker for the other, and draining one drains both.
- Operators can drain a provider or model live through the [control plane](admin.md#control-plane-rest-and-mcp).

`marv_circuit_breaker_state{scope,provider,model,pool,state}`, `marv_provider_slots*`, `marv_provider_queue_*` and friends are in [observability.md](observability.md).

## First-token deadline

For streaming requests, `server.timeouts.ttft` (default `30s`, plus `server.timeouts.ttft_per_1k_tokens`, default `500ms`, per 1k estimated input tokens) bounds the wait for the first upstream SSE `data:` event. marv holds its own response until that event arrives, so a slow target can still fall back; if every candidate times out the client gets `504`. Upstream SSE comment keepalives do not extend the deadline, repeated timeouts open that model's circuit breaker for the cooldown, and clients see no response headers until the first event. Raise `ttft` for reasoning models that stay silent for longer than the default.
