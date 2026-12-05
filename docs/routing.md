# Routing rules and fallbacks

How a request's `model` becomes a concrete upstream target.

## Configuration schema

The keys this page covers, with defaults. `<angle brackets>` are placeholders; this is a map of the schema, not a loadable config.

```yaml
routing:
  rules:                           # evaluated in order; first match wins
    - name: <string>               # optional; shown in logs and X-Marv-Route
      scope: all                   # default all; or <key id>, or [<key id>, ...] ([] matches none)
      when: <CEL expression>       # required; model, virtual_key, headers, local_only, dialect
      target: <provider>/<model>   # required; any real or virtual model
  catch_all: <provider>/<model>    # default none: an unknown model gets 404
                                   # only for unknown models that no rule matched

virtual_keys:
  <id>:                            # the ID used by scope and CEL; "all" is reserved
    name: <string>                 # display name only
    key: <secret>                  # required, unique; ${env.VAR}
    allowed_models: [<glob>, ...]  # default none = every model; matched against the model
                                   # the client asked for
    force_local_only: false        # default false
    debug_logging: false           # default false

server:
  allow_anonymous: false           # default false; must be true if virtual_keys is empty
  response_model_mode: requested   # requested (default) | upstream
  timeouts: {ttft: 30s, ttft_per_1k_tokens: 500ms}   # defaults

# fallbacks live on routes: see virtual-models.md
```

## Resolution order

1. **Authenticate** the virtual key and strip a trailing `:local-only` modifier ([privacy.md](privacy.md)).
2. **`allowed_models`** for the key is checked against the model the client asked for, before any rewriting.
3. **Routing rules** are evaluated in order, first match wins.
4. **`catch_all`** applies only when no rule matched *and* the model is not a known model.
5. The resulting model is resolved: a real model is used as-is; a [virtual model](virtual-models.md) runs its route (classifying first if it is complex), pruning candidates by capability and health.
6. Candidates are tried in order until one answers; see [Fallbacks](#fallbacks).

## Rules

`routing.rules` is an ordered list. Each rule has an optional `name`, a `scope` (`all`, the default, or a list of virtual-key IDs, the keys under `virtual_keys:`), a [CEL](https://github.com/google/cel-go) `when` expression, and a `target`:

```yaml
routing:
  rules:
    - name: route-reviewer
      scope: all
      when: 'model.matches(r"\breview$")'
      target: virtual/reviewer

    - name: ci-fast-path
      scope: [ci-bot]
      when: 'model == "fast"'
      target: virtual/fast

    - name: typesafe-default
      scope: all
      when: 'dialect == "typesafe" && model == "default"'
      target: answers/triage
```

Variables available to `when`:

| Variable | Type | Value |
|---|---|---|
| `model` | string | The model name the client sent (without `:local-only`) |
| `virtual_key` | string | The calling key's ID (its key under `virtual_keys:`, not its `name`); `anonymous` for an anonymous caller |
| `headers` | map(string, string) | Request headers, e.g. `headers["x-task-type"] == "vision"` |
| `local_only` | bool | Whether the request is `:local-only` |
| `dialect` | string | `"openai"`, `"anthropic"` or `"typesafe"`, so one model name can route differently per endpoint |

Expressions are compiled at load, so a typo is a startup error, not a runtime surprise.

## Catch-all

```yaml
routing:
  catch_all: virtual/coder
```

The catch-all exists so a client can send any model name (`gpt-4`, `default`, a harness's hard-coded default) and land somewhere sensible. It fires **only** when no rule matched and the requested model is not explicitly known (discovered, passed through, aliased or virtual), so a direct request for `anthropic/claude-opus-5-5` or `virtual/large` is never hijacked. An unknown model on an endpoint the catch-all cannot serve (say `/v1/systemone` with a complex catch-all) gets a `404` instead of falling into it.

A `:local-only` modifier typo such as `virtual/coder:locl-only` is rejected rather than matching the catch-all; a colon-less slip (`virtual/coder-local-only`) is indistinguishable from an unknown model and does reach it, so use `force_local_only` keys for sensitive workloads ([privacy.md](privacy.md)).

## Fallbacks

A route is a primary `target` plus optional weighted `fallbacks`:

```yaml
route:
  target: anthropic/claude-opus-5-5
  fallbacks:
    - {target: openai/gpt-5, weight: 70}
    - {target: openrouter/moonshotai/kimi-k3.1-pro, weight: 30}
```

- Weights in one route sum to `100`. Fallbacks are tried after the primary in a weighted-random order, so a heavier fallback is tried first more often.
- Targets and fallbacks are real models or *complex* virtual models (see [nesting](virtual-models.md#composition)). A route inside any virtual model cannot name a simple virtual model; reuse its `route:` with a YAML anchor instead. Each fallback `weight` must be greater than `0`.
- **What triggers a fallback:** the provider is unhealthy or the model unlisted; the request is known not to fit the model (capability or context mismatch); a circuit breaker is open or the target is drained; or a runtime failure before the first response byte: `429`, `5xx`, connect error, first-token timeout, a context-overflow `400`, a malformed `2xx`, an in-band stream error.
- **Pre-first-byte boundary.** Retries and fallbacks happen only before anything is flushed to the client. For streaming requests marv withholds its own status line and headers until the first upstream SSE `data:` event, so even a slow target can still fall back. After the first byte a failure is reported to the client (a dialect-correct error event for streams). The first-token deadline is described in [resilience.md](resilience.md#first-token-deadline).
- **Context-overflow `400`s** fall back without poisoning health or breakers. The overflow `400` is returned only when every attempted candidate overflowed; otherwise the retryable failure is reported.
- **Exhaustion:** all candidates timing out gives `504`; otherwise the client gets the usual status of the last retryable failure; a `:local-only` request with no eligible local target gives `403`/`503` ([privacy.md](privacy.md)).
- A request that cannot be expressed for a candidate's dialect also moves on to the next candidate, see [dialects.md](dialects.md#cross-dialect-translation).

## Response attribution

`server.response_model_mode` (or per virtual model) is `requested` (default, the response `model` is what the client asked for) or `upstream`. Either way, response headers say what happened:

- `X-Marv-Model`: the model that answered.
- `X-Marv-Route`: a compact summary of the decision (matched rule, catch-all use, and so on). It never contains upstream error bodies or internal URLs.
- `X-Marv-Request-ID` correlates with the decision log ([observability.md](observability.md)).
- `X-Marv-Local-Only: true` on `:local-only` requests.

## Virtual keys

Clients authenticate with a named virtual key, sent as `Authorization: Bearer` or `x-api-key`:

```yaml
virtual_keys:
  ci-bot:
    name: CI Bot (Restricted)
    key: ${env.CI_BOT_KEY}
    allowed_models: ["virtual/*", "llamacpp[yoshi]/*"]
  private-agent:
    name: Strictly Local Agent
    key: ${env.PRIVATE_AGENT_KEY}
    force_local_only: true
  dev:
    name: Developer
    key: ${env.DEV_KEY}
    debug_logging: true
```

- At least one key is required unless `server.allow_anonymous: true` (opt-in; every unauthenticated caller then shares one identity).
- `allowed_models` globs match the model the client *asked for*, before rules or the catch-all rewrite it. It also filters `GET /v1/models` ([model-list.md](model-list.md)).
- `force_local_only: true` makes every request from the key `:local-only`.
- `debug_logging: true` opts the key into request/response body capture ([observability.md](observability.md)).
