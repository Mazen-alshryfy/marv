# Virtual providers and models

A **virtual model** is a name you invent (`virtual/coder`) that carries its own routing rules, fallbacks and, optionally, an LLM classifier. Clients call it like any other model; marv decides what actually serves the request. Virtual models can target real models *and* other virtual models, and `:local-only` rewrites the whole tree fail-closed ([privacy.md](privacy.md)).

## Configuration schema

The keys this page covers, with defaults. `<angle brackets>` are placeholders; this is a map of the schema, not a loadable config.

```yaml
virtual_providers:
  <namespace>:                     # clients address models as <namespace>/<name>
    dialects: [openai, anthropic, typesafe]   # optional default for its models
    models:
      <name>:
        type: simple | complex     # required
        dialects: [...]            # default: the provider's dialects, else every dialect all
                                   # targets can serve; narrows only; [] is an error
        response_model_mode: requested | upstream   # default: server.response_model_mode
        capabilities_from: <ref>   # advisory; simple: <provider>/<model>, default route.target
                                   # complex: <class> | catch_all | <provider>/<model>,
                                   # default none (inherits nothing)
        capabilities: {...}        # advisory overrides; see capabilities.md

        # type: simple
        route: &route              # required. A "route" is:
          target: <provider>/<model>   # required; a real or complex virtual model, never a simple one
          fallbacks:               # optional; each weight > 0, weights sum to exactly 100
            - {target: <provider>/<model>, weight: <1-100>}
          local_fallback: <provider>/<model>    # optional; must be a local: true provider

        # type: complex
        classifier: <route>        # required
        catch_all: <route>         # required
        classes:                   # at least two, declared smallest to largest
          - name: <string>         # required, unique; no "/"; "catch_all" and "bail_out" are reserved
            signals: [<string>, ...]   # at least one
            examples: [<string>, ...]  # at least one
            route: <route>         # required

server:
  max_nesting_depth: 3             # default 3: complex -> complex nesting
  timeouts: {classifier: 2s}       # default 2s
```

Virtual models live under `virtual_providers.<namespace>.models` and are addressed `<namespace>/<model>`. You can define as many namespaces as you like.

## Simple virtual models

A primary target, optional weighted fallbacks and an optional `local_fallback`:

```yaml
virtual_providers:
  virtual:
    models:
      reviewer:
        type: simple
        route:
          target: anthropic/claude-opus-5-5
          fallbacks:
            - target: openrouter/moonshotai/kimi-k3.1-pro
              weight: 100
          local_fallback: "vllm[yoshi]/qwen3.8-27b"
```

Fallbacks, weights and what triggers them are covered in [routing.md](routing.md); `local_fallback` in [privacy.md](privacy.md).

## Complex virtual models

A small **classifier** model reads the prompt and picks one of several **classes**; each class has its own route.

```yaml
      auto:
        type: complex
        classifier:
          target: "llamacpp[box]/qwen3.8-27b"      # a route: target, fallbacks, local_fallback
        catch_all:                                  # required
          target: "llamacpp[box]/qwen3.8-27b"
        classes:                                    # at least two
          - name: quick
            signals: ["One-line shell or git questions"]
            examples: ["What flag makes rsync skip existing files?"]
            route: {target: "llamacpp[box]/qwen3.8-27b"}
          - name: hard
            signals: ["Multi-file refactors", "Subtle concurrency bugs"]
            examples: ["Find the race in this worker pool"]
            route:
              target: anthropic/claude-opus-5-5
```

- **`classifier`** is a route like any other (target, optional fallbacks, optional `local_fallback`). It is called with a bounded projection of the prompt (a text excerpt plus modality and tool markers, so an oversized or image-heavy prompt cannot break a small classifier), a constrained enum output and a strict timeout (`server.timeouts.classifier`). A classifier may speak the TypeSafe dialect, see [typesafe.md](typesafe.md); its dialect never limits what clients can send.
- **`classes`** (`n > 1`): each has a `name`, `signals`, `examples` and a `route`. Class names cannot contain `/`, and `catch_all` and `bail_out` are reserved. Declaration order matters for [escalation](resilience.md#sticky-sessions-and-escalation): list classes from smallest and cheapest to largest.
- **`catch_all`** (required) takes the request when the classifier picks it or the phantom `bail_out` class, when the classifier fails or times out, and when pruning leaves no class. It is **never** capability-blocked: it is the terminal escape hatch (it still obeys `:local-only` and health/fallbacks), and the request is forwarded and any upstream error returned as-is.

## Pre-classification candidate pruning

Filters classes by primary-target capabilities (fail-open when metadata is unknown; structured-output needs are detected in both dialects from a JSON-schema output format or a `strict: true` tool, see [spec](spec.md)) and primary-or-capable-fallback health; skips classification on `0` surviving classes, runs 2-way classification (`sole_class` vs. `bail_out`) on `1`, and never capability-blocks `catch_all`.

Pruning in detail: a class is judged on its **primary target's** capabilities only, but if that primary is unhealthy the class survives only when a fallback that is both healthy *and* capable remains, so a class never dead-ends after classification. With `0` survivors the classifier is skipped and `catch_all` serves the request. With `1` survivor the classifier still runs, as a 2-way choice between that class and `bail_out`, so a specialised class (say the only vision model) stays reachable while the classifier can still say "this prompt doesn't fit".

## Composition

- **Nesting.** A complex model may route a class to another complex model, up to `server.max_nesting_depth` (default `3`). Eligibility is computed bottom-up per request.
- **Cycle detection** is mandatory: statically at config load and on every live control-plane change, and again at runtime with a per-request visited set and hop counter.
- **YAML anchors** keep it DRY. Anchor a simple model's `route:` (`&route_small`) and reuse it in classes, classifiers and catch-alls (`route: *route_small`, `catch_all: *route_medium`). A complex model's routes cannot name a simple virtual model as a `target` (that is a load error), which is why you reuse its `route` this way. [`configs/real-world.yaml`](../configs/real-world.yaml) is built like this.
- **Per-endpoint behaviour.** Virtual models serve only the client dialects their targets can. See [Virtual model dialects](dialects.md#virtual-model-dialects).

## Capabilities of a virtual model

Define simple weighted-fallback virtual models and complex LLM-classifier virtual models (with signals, examples, `catch_all`, and complex→complex DAG nesting with static + runtime cycle detection). For `/v1/models` and dashboard metadata (advisory only; routing always capability-checks concrete targets fail-open), simple virtual models inherit capabilities from `route.target` by default while complex virtual models opt in explicitly via `capabilities_from` (class name, `catch_all`, or `<provider>/<model>`); both support an optional `capabilities` override block.

Virtual-model capabilities are advisory: they describe one designated target (or what you declare), not the intersection of every reachable fallback, and `/v1/models` never exposes `capabilities_from` or the per-field sources to clients. See [capabilities.md](capabilities.md) for the capability schema and how values are resolved.

## Response `model` attribution

By default the response's `model` field echoes what the client asked for (`virtual/coder`), and the real route is reported in the `X-Marv-Model` and `X-Marv-Route` response headers. Set `response_model_mode: upstream` on `server`, or on a single virtual model, to report the upstream model instead. See [routing.md](routing.md#response-attribution).
