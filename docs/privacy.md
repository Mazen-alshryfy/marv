# Local-only routing and local fallbacks

marv's privacy model is **fail closed**. A provider is non-local unless it says `local: true`, and a request marked local-only can never be sent to a non-local provider. If no local target can serve it, the request fails; it does not leak.

## Configuration schema

The keys this page covers, with defaults. `<angle brackets>` are placeholders; this is a map of the schema, not a loadable config.

```yaml
providers:
  <name>:
    local: false                   # default false; the only thing that makes a provider eligible for :local-only
    endpoint:
      dialect_base_urls_allow_remote: false   # default false; lets a local provider's second dialect use another host

virtual_keys:
  <id>:
    force_local_only: false        # default false; true makes every request from this key :local-only

virtual_providers:
  <ns>:
    models:
      <name>:
        route:                     # also valid on classifier, catch_all and class routes
          target: <provider>/<model>
          local_fallback: <provider>/<model>   # default none; promoted under :local-only; must be local: true

telemetry:
  redact_local_only_bodies: true   # default true

# per request: append ":local-only" to the model name
```

This is the counterpart of capability checks, which **fail open**: marv rejects a target for capability reasons only when it *knows* the capability is missing ([capabilities.md](capabilities.md)).

## Requesting local-only

Two ways:

- **Per request:** append `:local-only` to the model name, `virtual/coder:local-only`, `anthropic/claude-opus-5-5:local-only`.
- **Per key:** `force_local_only: true` on a [virtual key](routing.md#virtual-keys) applies it to everything that key sends. Prefer this for sensitive workloads.

The modifier is parsed from the right against an explicit allowlist, so it does not collide with model tags such as `ollama/llama3:8b`, and an unrecognised `:` modifier is rejected rather than falling through to a passthrough glob or the catch-all. The rest of the name is then checked against the catalog, so `:local-only` composes with catalog-known colon-suffixed IDs (`openrouter/foo:free:local-only`).

## What happens

Before normal routing runs, marv **prunes the whole routing tree** of non-local targets: primaries, fallbacks, catch-alls, classifiers, and the targets of nested virtual models. Where a pruned route or classifier declares a `local_fallback`, that is promoted in its place.

```yaml
virtual_providers:
  virtual:
    models:
      chat:
        type: simple
        route:
          target: anthropic/claude-sonnet-5-5          # pruned under :local-only
          fallbacks:
            - {target: openai/gpt-5, weight: 100}      # pruned under :local-only
          local_fallback: "llamacpp[box]/qwen3.8-27b"  # promoted
```

- `chat` serves from Anthropic normally. `chat:local-only` serves from `llamacpp[box]`.
- `local_fallback` must itself point at a `local: true` provider; anything else is a load error. It is available on routes and on classifiers, so a complex model can keep classifying locally.
- If nothing local remains after pruning and substitution (or the local target is unhealthy), the request fails with `403`/`503`. It never touches a cloud provider.

`GET /v1/models` lists a synthesized `<id>:local-only` entry for every local model and every virtual model that still has a reachable local candidate ([model-list.md](model-list.md)). The dashboard marks these `LOCAL` and `LOCAL-CAPABLE` ([admin.md](admin.md)).

## Defense in depth

Appending `:local-only` (or setting `force_local_only: true` on a virtual key) prunes all non-local targets/fallbacks/classifiers, promotes explicit `local_fallback` entries, enforces a hard pre-egress transport guard, and redacts debug bodies.

In addition:

- `local_only` is part of the [sticky-session](resilience.md#sticky-sessions-and-escalation) key, so a local-only session never reuses a pin made by an ordinary one.
- A hard **pre-egress assertion** right before dialing upstream aborts any `:local-only` request headed for a non-local provider, whatever the router decided.
- Upstream HTTP redirects are disabled, remote `image_url`s are never fetched for `:local-only` requests, and request/response bodies are redacted from debug logs and external telemetry even with debug logging on (`telemetry.redact_local_only_bodies`, default on).
- `/v1/messages/count_tokens` and the OpenAI Responses API obey the same rules: hosted tools that make the upstream contact the network are refused with `403` on `:local-only` ([responses-api.md](responses-api.md#hosted-tools)), and follow-ups to state held by a non-local target are refused too.
- `endpoint.dialect_base_urls` on a `local: true` provider must share `endpoint.base_url`'s scheme and host (a different port is fine) unless `dialect_base_urls_allow_remote: true`, so `local` always names one vetted host.

## What it does not do

`local: true` is a claim you make about a provider; marv cannot verify that your llama.cpp box does not forward elsewhere. And the `:local-only` suffix is something the client has to send. Use `force_local_only` keys where forgetting would matter.
