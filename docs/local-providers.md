# Local engines, providers and models

marv is local-first: a provider marked `local: true` is treated as a server whose data stays on your own hardware or VPC, and is the only kind of target a [`:local-only`](privacy.md) request may reach. For hosted APIs see [cloud-providers.md](cloud-providers.md).

## Configuration schema

The keys this page covers, with defaults. `<angle brackets>` are placeholders; this is a map of the schema, not a loadable config.

```yaml
providers:
  "<engine>[<instance>]":          # the bracketed instance name is just part of the ID
    local: true                    # default false
    discover: true                 # default false; true exposes every model the server lists
                                   # (local providers only); every provider is polled either way
    discover_interval: 30s         # default 30s: period of model-list, health and engine probes
    gpu_pool: <name>               # default none; providers sharing a GPU share breaker state
    endpoint:
      engine: llamacpp | vllm | ollaya     # default none (generic server, no engine probes)
      base_url: <url>                      # required
      dialects: [openai, anthropic]        # what the server speaks natively, primary first
                                           # default [openai]; engine ollaya -> [typesafe]
      dialect_base_urls:                   # default none: every dialect uses base_url
        anthropic: <url>                   # non-primary only; same scheme and host as base_url
      dialect_base_urls_allow_remote: false   # default false; true lifts the same-host check
      dialect_auth: {anthropic: bearer}    # bearer | x-api-key | both; see cloud-providers.md
    keys: [<secret>, ...]          # default none (unauthenticated server)
    passthrough: [<glob>, ...]     # default none; only needed without discover: true
    aliases:                       # default none; ordered, first match wins
      - {match: <glob>, as: <name>}
    default_capabilities: {...}    # see capabilities.md
    models:
      <id or alias>:
        capabilities: {...}
    embedded_capabilities: true    # default true; its token limits never apply to local providers

circuit_breakers:
  pools:
    <gpu_pool name>: {...}         # overlays circuit_breakers.default; see resilience.md
```

```yaml
providers:
  "llamacpp[box]":
    local: true
    discover: true
    endpoint:
      engine: llamacpp
      base_url: http://box.lan:8095
      dialects: [openai, anthropic]
```

Provider IDs may carry a bracketed instance name (`llamacpp[box]`, `vllm[yoshi]`), which keeps the model address readable: `llamacpp[box]/qwen3.8-27b`. Quote them in YAML.

## Provider settings

| Key | Meaning |
|---|---|
| `local` | `true` only when data never leaves your network. Defaults to `false`. |
| `discover` | Expose every model the server lists to clients, without a `passthrough` list. Only takes effect on a `local: true` provider. marv polls every provider's model list regardless (`discover_interval` sets the period, default `30s`). |
| `endpoint.engine` | `llamacpp`, `vllm` or `ollaya`. Turns on engine-specific metadata and capacity probes. Omit it for generic servers. |
| `endpoint.base_url` | Required for any provider that is not a well-known hosted name. |
| `endpoint.dialects` | What the server speaks natively, primary first. See [dialects.md](dialects.md). |
| `keys` | Optional; omit for an unauthenticated server. |
| `gpu_pool` | Name shared by providers on the same GPU so their [circuit breakers](resilience.md) trip together instead of spilling onto the same saturated card. |
| `aliases` | Ordered glob renames, e.g. `qwen4-35b-a3b-unsloth-ud-iq4_xs` to `qwen4`. |
| `models` / `default_capabilities` | Manual capabilities for what discovery cannot learn. See [capabilities.md](capabilities.md). |
| `embedded_capabilities` | `false` turns off the built-in capability table for this provider, for example when fine-tunes are served under their base model's name. |

## Engines

| Engine | What marv polls (all free of tokens) | Used for |
|---|---|---|
| `llamacpp` | `/v1/models`, `/props` (`n_ctx`, vision modalities, `total_slots`), `/slots` (live occupancy), `/health` | Context window and vision discovery, slot-utilization circuit breaking |
| `vllm` | `/v1/models` (`max_model_len`), `/metrics` (`vllm:num_requests_waiting`), `/health` | Context window discovery, queue-depth spillover |
| `ollaya` | `/v1/models` (TypeSafe shape), `/metrics` (`ollaya_requests_queued`, `ollaya_requests_in_flight`) | Self-hosted TypeSafe-wire models, queue-depth spillover. See [typesafe.md](typesafe.md) |

Servers that already speak both wire formats can declare `endpoint.dialects: [openai, anthropic]` and are called without translation. The versions known to serve both on one base URL (llama.cpp `llama-server` from January 2026, vLLM from v0.11.1, Strata 0.2.x) are listed in [dialects.md](dialects.md).

## Models

`GET /v1/models` on the server is the source of truth for what a local provider has. A discovered model is exposed as `<provider>/<id>` (after aliasing). Discovery also learns what it can about each model, and you declare the rest:

```yaml
"vllm[yoshi]":
  local: true
  discover: true
  endpoint: {engine: vllm, base_url: "http://yoshi.lab:8000"}
  models:
    qwen3.8-27b:
      capabilities:
        vision: false
        tools: true
        structured_outputs: true
        reasoning: true
        thinking_levels: [low, medium, xhigh]
        max_output_tokens: 147456
```

The model key is the alias if there is one. Declare what a request of each kind actually got back from your server; marv rejects a request only for a capability it *knows* is missing, so leaving something undeclared is safe.

## Health, load and spillover

- Active checks are zero-cost: reachability, `/v1/models` presence, and the engine's own endpoints. A `429` during a probe never flaps a healthy model.
- A local server that is busy is demoted rather than refused. For vLLM and Ollaya, `circuit_breakers.*.queue_depth_open` / `queue_depth_close` (default `8` / `4`, `0` disables) demote a saturated server behind every other candidate; with no other candidate it is still used. For llama.cpp, slot utilization (`slot_utilization_open` / `slot_utilization_close`) and marv's own in-flight count do the same. Details in [resilience.md](resilience.md).
- A client disconnect cancels the upstream request at once, so the GPU slot is freed immediately.
- Unhealthy models remain in `/v1/models` with a status ([model-list.md](model-list.md)).

## Keeping traffic local

Pair local providers with cloud ones through [virtual models](virtual-models.md) and `local_fallback`, then use `:local-only` or `force_local_only` on a virtual key to guarantee nothing leaves the LAN. See [privacy.md](privacy.md) and [`configs/examples/local-first.yaml`](../configs/examples/local-first.yaml).
