# Cloud providers and models

How marv talks to hosted APIs (Anthropic, OpenAI, OpenRouter, anything OpenAI-compatible) and how their models appear to clients. For self-hosted servers see [local-providers.md](local-providers.md).

## Configuration schema

The keys this page covers, with defaults. `<angle brackets>` are placeholders; this is a map of the schema, not a loadable config.

```yaml
providers:
  <name>:                          # anthropic | openai | openrouter | typesafe | any other ID
    endpoint:
      base_url: <url>              # default from the name for the four above (table below);
                                   # required otherwise; a trailing / or /v1 is dropped
      dialects: [<dialect>, ...]   # openai | anthropic | typesafe, primary first, no duplicates
                                   # default [openai]; name anthropic -> [anthropic];
                                   # name typesafe or engine ollaya -> [typesafe]
                                   # typesafe cannot be combined with another dialect
      dialect_base_urls:           # default none: every dialect uses base_url
        <non-primary dialect>: <url>
      dialect_auth:                # bearer | x-api-key | both; default inferred per dialect:
        <dialect>: <style>         # openai -> bearer; anthropic -> x-api-key, or both when
                                   # the primary dialect is not anthropic
    local: false                   # default false (cloud)
    keys: [<secret>, ...]          # default none (keyless); several rotate; ${env.VAR} expands
    discover_interval: 30s         # default 30s: how often the model list and health are polled
    passthrough: [<glob>, ...]     # default none: no upstream model is exposed to clients
    aliases:                       # default none; ordered, first match wins
      - {match: <glob>, as: <name>}
    default_capabilities: {...}    # for every model of the provider; see capabilities.md
    models:
      <upstream-id or alias>:
        capabilities: {...}        # per-model overrides; see capabilities.md
    embedded_capabilities: true    # default true; false disables the built-in capability table
```

## Providers

A provider is a named upstream under `providers:`. Wire settings live under `endpoint`; defaults follow the **provider name**:

| Provider name | `endpoint.dialects` | `endpoint.base_url` |
|---|---|---|
| `anthropic` | `[anthropic]` | `https://api.anthropic.com` |
| `openai` | `[openai]` | `https://api.openai.com` |
| `openrouter` | `[openai]` | `https://openrouter.ai/api` |
| `typesafe` | `[typesafe]` | `https://api.typesafe.ai` (see [typesafe.md](typesafe.md)) |
| anything else | `[openai]` | required |

```yaml
providers:
  anthropic:
    keys: ["${env.ANTHROPIC_API_KEY}"]
    passthrough: ["claude-*-5-5"]
  openrouter:
    keys: ["${env.OPENROUTER_API_KEY}"]
    passthrough: ["qwen/qwen3.8-27b"]
  together:                       # any other OpenAI-compatible host
    endpoint: {base_url: https://api.together.xyz}
    keys: ["${env.TOGETHER_API_KEY}"]
```

`local` defaults to `false`: a provider is non-local unless it says otherwise, which is what makes [`:local-only`](privacy.md) fail closed.

## Addressing

Every model marv exposes, whether real, aliased, passed through or [virtual](virtual-models.md), has a mandatory `<provider>/` prefix: `anthropic/claude-opus-5-5`, `openrouter/qwen/qwen3.8-27b`, `virtual/coder`. The provider is parsed at the **first `/`** only, so multi-slash upstream IDs (OpenRouter's `qwen/qwen3.8-27b`, HuggingFace-style IDs) survive intact. Provider IDs may contain alphanumerics and `-`, `_`, `.`, `[`, `]`.

## Keys

- List zero or more upstream `keys` per provider; `${env.VAR}` is expanded in any scalar, and an unset or empty variable fails startup (write `$${env.VAR}` for the literal text).
- With several keys marv rotates them, puts a key that gets a `429` into a cooldown (honouring `Retry-After` / `retry-after-ms`), and quarantines one that gets `401`/`402`.
- A provider with no `keys` is keyless (typical for local servers). The client's virtual-key header is always stripped before forwarding.

## Passthrough

Nothing from a cloud provider is exposed to clients unless you ask. `passthrough` lists glob patterns of upstream model IDs that clients may then call directly under `<provider>/<upstream_id>`:

```yaml
anthropic:
  passthrough: ["claude-*-5-5"]
```

A model that is not passed through but is referenced in a route, fallback, classifier or catch-all is still health-checked, it just is not listed to clients (for example `openrouter/moonshotai/kimi-k3.1-pro` used only as a fallback).

### Serving-tier variants (`base:tier`)

Aggregators, notably OpenRouter, list *variants* as separate IDs (`vendor/model:free`, `vendor/model:nitro`, ...) that select a different serving tier of the same model. marv treats a discovered `<model>:<suffix>` whose base is itself discovered on the same provider as a variant of it (stacked suffixes like `a:free:online` resolve transitively; the reserved modifier token `:local-only` is never a variant identity).

- **Exposure is glob-scoped.** Only a *wildcard* passthrough glob naming the base exposes its variants. An exact `passthrough:` entry stays a precise enumeration and never drags in every `:suffix` sibling upstream publishes (paid add-ons, fail-open tiers, different parameter sizes).
- Exposed variants carry `marv_variant_of` in [`GET /v1/models`](model-list.md), linking them to their exposed base model (never to an unexposed base, never for an aliased model whose upstream ID stays hidden, and suppressed for keys whose `allowed_models` cannot see the base).
- A variant routes as a plain passthrough to the raw upstream ID, may be used verbatim as a route, classifier or fallback target or in `allowed_models`, and inherits any capabilities override configured on its base.
- Capability *detection* is unchanged: known aggregator routing tags (`:free`, `:nitro`, ...) are stripped for the embedded-table lookup, and other suffixes stay capability-neutral (fail open).

## Aliasing

Ordered, first-match-wins glob aliases per provider (a list, so there is no map-ordering nondeterminism):

```yaml
"strata[yoshi]":
  aliases:
    - match: "qwen3.8-flash-next*"
      as: "qwen3.8-flash-next"
```

If several live upstream models on one provider collide onto the same alias, marv surfaces a warning and an ambiguity status instead of silently flipping targets. An aliased model's real upstream ID is never shown to clients.

## Health and rate limits

Hosted providers are health-checked without spending tokens (reachability and `/v1/models` presence; marv never sends a synthetic completion). Live traffic feeds passive health: `401`/`402`/`403` quarantine a key, `429` backs off per `Retry-After`, `5xx`/`529` count against the model. Unhealthy models stay listed with a status annotation, see [model-list.md](model-list.md). Breakers and spillover: [resilience.md](resilience.md).

## Capabilities of cloud models

marv ships an offline table of well-known hosted models (vision, tools, structured outputs, reasoning, token limits) and also reads vendor model lists (Anthropic's `/v1/models`, OpenRouter's) when it can. Anything it gets wrong can be overridden per provider or model. See [capabilities.md](capabilities.md).

## Cross-dialect use

A client speaking the OpenAI dialect can use an Anthropic-only provider and vice versa; marv translates. See [dialects.md](dialects.md). OpenRouter also documents an Anthropic Messages endpoint under the same base URL; `configs/real-world.yaml` keeps `endpoint.dialects: [openai, anthropic]` for it commented out, because it has not been tested against non-Anthropic models.
