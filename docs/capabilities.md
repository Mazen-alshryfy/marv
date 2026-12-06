# Capability discovery, gaps and overrides

marv knows what each model can do (vision, tools, structured outputs, reasoning, token limits) and uses it to **prune** targets that cannot serve a request before sending anything. Where it learns this, how you correct it, and how to find what is still unknown are all here.

## Configuration schema

The keys this page covers, with defaults. `<angle brackets>` are placeholders; this is a map of the schema, not a loadable config.

```yaml
# Declared at provider or model level; every field is optional (unset = unknown = fail open)
providers:
  <name>:
    embedded_capabilities: true    # default true; false disables the built-in table for this provider
    default_capabilities: &caps
      vision: <bool>
      tools: <bool>
      structured_outputs: <bool>
      reasoning: <bool>            # "supports thinking at all"
      thinking_levels: [<none|minimal|low|medium|high|xhigh|max>, ...]
                                   # non-empty, with at least one level other than none;
                                   # unset: translation assumes low, medium, high
      context_window: <tokens>
      max_input_tokens: <tokens>
      max_output_tokens: <tokens>
      # request forms: shape translated requests only, never reject; unset: model-name rule
      thinking_form: adaptive | manual | none
      sampling_params: <bool>
      output_limit_field: max_tokens | max_completion_tokens
      # Responses API
      responses_api: <bool>        # unset: marv tries the route and remembers a 404/405
      hosted_tools: [<tool type>, ...]   # any type but function and custom; [] = none,
                                         # unset = unknown (upstream decides)
    models:
      <id or alias>:
        capabilities: *caps        # wins over everything else

virtual_providers:
  <ns>:
    models:
      <name>:
        capabilities_from: <ref>   # simple: <provider>/<model>, default route.target
                                   # complex: <class> | catch_all | <provider>/<model>,
                                   # default none
        capabilities: *caps
```

## Fail open

**Capability checks fail open.** A target is rejected only when a capability or limit is *known* (discovered, declared or taken from the embedded table) to be insufficient. A new or opaque model with unknown metadata is never blocked; if the upstream rejects the request at runtime, marv falls back or relays the upstream error. A virtual model's `catch_all` is never capability-checked at all. This is the opposite of `:local-only`, which fails closed ([privacy.md](privacy.md)).

Checks, applied to each concrete candidate:

- an image attachment never goes to a model without vision;
- schema-constrained output never goes to a model declared `structured_outputs: false`. A request *needs* it, in either dialect, when it carries a JSON-schema output format (OpenAI `response_format.type: "json_schema"`; Anthropic `output_config.format.type: "json_schema"` or the deprecated beta `output_format`) or any tool with `strict: true`. Forced tool use is a `tools` requirement only, and OpenAI JSON mode (`json_object`) is not a signal, so models that call tools well are not over-pruned;
- a prompt whose `estimated_input_tokens + effective_max_output_tokens` exceeds the model's context window never goes to it (estimated with `github.com/infinigence/tokenestimate`, plus image token budgets and a safety margin).

## The capability schema

Declared per model under `providers.<p>.models.<id>.capabilities`, or for the whole provider under `default_capabilities`:

| Field | Meaning |
|---|---|
| `vision`, `tools`, `structured_outputs`, `reasoning` | Booleans |
| `thinking_levels` | Ordered subset of `none < minimal < low < medium < high < xhigh < max` that the model accepts on the wire it speaks |
| `context_window`, `max_input_tokens`, `max_output_tokens` | Token limits |
| `thinking_form` | `adaptive`, `manual` or `none`: how translated requests ask an Anthropic upstream to think |
| `sampling_params` | `false` drops `temperature` and `top_p` from translated requests |
| `output_limit_field` | `max_tokens` or `max_completion_tokens` for OpenAI upstreams |
| `responses_api`, `hosted_tools` | Responses API support, see [responses-api.md](responses-api.md) |

```yaml
providers:
  "vllm[yoshi]":
    default_capabilities: {tools: true}
    models:
      qwen3.8-27b:
        capabilities:
          vision: false
          thinking_levels: [low, medium, xhigh]
          max_output_tokens: 147456
```

`reasoning: true` is the "supports thinking at all" gate; `thinking_levels` is never a routing reject signal, only a translation input. A configured set must include at least one level other than `none`.

## Where values come from

## Discovery and the embedded table

Polls `/v1/models` (plus `llama.cpp` `/props` & `/slots`, `vLLM` `max_model_len` + `/metrics` `vllm:num_requests_waiting`, Anthropic and OpenRouter model-list limits & capability flags — decoded leniently per entry so a foreign shape can never fail discovery — and `Ollaya` `/metrics` `ollaya_requests_queued`), merges an offline embedded capability table for well-known models (never querying external APIs; matched on the upstream model ID, never an alias name; overridden by provider defaults, runtime discovery, and per-model config, and its token limits are dropped for `local: true` providers or when any of those sets a limit; `embedded_capabilities: false` on a provider turns it off; its values count as *known*, so they can reject a request). marv records where each capability value came from (`embedded_table`, `provider_default`, `discovery` or `model_config`; for the table, the matched rule and its `source` URL): a capability rejection's error text says when the value is from marv's built-in table and how to override it (per-model `capabilities` or `embedded_capabilities: false`) without naming the provider, upstream model or rule, the decision record's `capability_rejections` lists each rejected target with the field, the check's message and that source, and the dashboard shows it per value. It also supports ordered glob aliasing and wildcard passthrough, handles `429` `Retry-After` backoff gracefully, never spends tokens on health probes, and keeps unhealthy models listed with status annotations.

Precedence, lowest to highest: **embedded table < provider `default_capabilities` < runtime discovery < per-model config.** Each resolved value keeps its provenance (`embedded_table` with the matched rule and `source` URL, `provider_default`, `discovery`, `model_config`). Provenance never changes which requests are rejected.

What each source can supply:

- **llama.cpp:** `/props` for runtime `n_ctx`, vision modalities and `total_slots`.
- **vLLM:** `max_model_len` from `/v1/models`.
- **Anthropic:** `max_input_tokens` and `max_tokens` from `/v1/models` (cursor pagination followed), plus its `capabilities` object: `image_input`, `structured_outputs`, `thinking` and the thinking `types` it accepts, and `effort` levels. `thinking_form` is derived from those types (`adaptive` when accepted, otherwise `manual` when `enabled` is accepted, `none` when both are stated unsupported).
- **OpenRouter:** the model-wide `context_length` (deliberately not `top_provider.max_completion_tokens`, which is endpoint-scoped and often synthesized), input modalities, supported parameters and `reasoning.supported_efforts`. Recognized per entry, never by sniffing the list's overall shape.
- **The embedded table:** exact model IDs and dated snapshots (no open-ended family wildcards), each citing a vendor source; token limits only for hosted vendor APIs. It is looked up by the *upstream* model ID, never an alias, and never queries an external API with your private model names. Its token limits are dropped as a set for `local: true` providers and whenever a higher layer sets any token limit, so limits from different sources never mix.
- Optional vendor fields are decoded leniently, one entry at a time: a foreign value under a key degrades that field only and can never fail a provider's discovery.

## Overriding

- **Per model or provider:** set the field in config (above). Per-model config wins over everything.
- **`embedded_capabilities: false`** on a provider turns the table off for it, the right move for fine-tunes served under their base model's name.
- **Virtual models** may carry a `capabilities` block and `capabilities_from` (a simple model inherits from `route.target` unless it names another `<provider>/<model>`; a complex model inherits only when it names a class, `catch_all` or a `<provider>/<model>`). See [virtual-models.md](virtual-models.md#capabilities-of-a-virtual-model). Setting any token limit there drops inherited table token limits as a set, narrowing `context_window` below an inherited `max_input_tokens` drops the stale `max_input_tokens`, and an override that exceeds an inherited limit logs a deduplicated warning.
- **Request forms** (`thinking_form`, `sampling_params`, `output_limit_field`) only shape *translated* requests: they never reject one and never touch same-dialect passthrough. Unset keeps the name-based rule (adaptive thinking on Claude 4.6 and later, Fable and Mythos; `temperature`/`top_p` dropped for Claude Opus 4.7 and later and every Claude 5 model; `max_completion_tokens` for `o`-series and `gpt-5`), which a deployment name, gateway alias or private fine-tune would not match.

## Thinking levels

Cross-dialect translation maps a requested thinking level the target does not accept to the **nearest supported level, ties rounded up** (`high` on a model supporting `{medium, xhigh}` becomes `xhigh`; `xhigh` on an undeclared model still becomes `high`). `none` is never a mapping source or target. With no declared set, `low`/`medium`/`high` are the guaranteed defaults in both directions. Every mapping is recorded as `thinking_mapping` (`requested->effective`) on the routing decision and in the debug log. Details in [dialects.md](dialects.md#cross-dialect-translation).

## Seeing why something was rejected

- The client-facing error says when a value came from marv's built-in table and how to override it (per-model `capabilities` or `embedded_capabilities: false`), without naming the provider, upstream model or table rule, since for an aliased model the rule would reveal the upstream ID.
- The routing decision's `capability_rejections` lists each rejected target with the field, the check's message and the source (including rule and URL).
- The [dashboard](admin.md#capability-gaps) shows the source of every value.

## Gaps

A **gap** is a capability attribute that is still unknown for a model. The dashboard's capability-gaps view classifies them as **auto-discoverable** (llama.cpp `/props`: vision, `n_ctx`; vLLM `max_model_len`) or **manual-config-only** (`tools`, `structured_outputs`, `reasoning`, `max_output_tokens`, ...). Values filled by the embedded table count as known (they can reject requests), so they are listed separately as **from table**, with the matched rule and a link to its source. The request forms and the Responses API fields are never listed as gaps: the first fall back to a name rule, the second matter only to providers that serve `/v1/responses`.

Because unknown means "fail open", gaps cost you pruning accuracy, not correctness. Fill the ones that matter for models you route to through classifiers.
