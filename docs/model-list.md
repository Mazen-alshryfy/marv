# The model list

`GET /v1/models` returns one superset that the OpenAI, Anthropic and TypeSafe SDKs all read, so no client has to say which it is, and marv does not switch on request headers.

## Configuration schema

The keys this page covers, with defaults. `<angle brackets>` are placeholders; this is a map of the schema, not a loadable config.

```yaml
# no dedicated configuration; the list is shaped by:
virtual_keys:
  <id>:
    allowed_models: [<glob>, ...]  # filters both lists and GET /v1/models/{id}

providers:
  <name>:
    passthrough: [<glob>, ...]     # default none: what a provider exposes
    discover: true                 # default false; local providers: expose everything listed
    aliases: [...]                 # an aliased model is listed under its alias

virtual_providers:
  <ns>:
    dialects: [...]                # decides whether a model appears in data, models or both

# query parameters on GET /v1/models:
#   healthy_only=true   drop non-healthy models
#   limit=1..1000, after_id=<id>, before_id=<id>   Anthropic-style paging
```

## One list for every SDK

`GET /v1/models` returns a single superset that the OpenAI, Anthropic and TypeSafe SDKs all read, so no client has to say which it is.

- **`data`** (OpenAI and Anthropic) lists the models a chat client can use. A model that only answers `POST /v1/systemone` is not in it.
- **`models`** (TypeSafe: `name`, `description`, `release_date`) lists the models meant for `POST /v1/systemone`: TypeSafe models, virtual models that serve only `typesafe`, and virtual models that declare `typesafe` in `dialects`. It is always present (empty when there are none) and is not paginated, so every page carries all of it. `description` and `release_date` are relayed from the upstream's own list where it gives them, and are otherwise empty and the Unix epoch. Any other chat model can be named on `/v1/systemone` too, but is not listed a second time.
- **`marv_dialects`** on each `data` entry and on `GET /v1/models/{id}` says which client dialects can use the model.
- The key's `allowed_models`, `healthy_only=true` and the `:local-only` variants apply to both lists.

## Details of `data`

  Details of `data`: Each model carries the OpenAI fields (`id`, `object`, `created`, `owned_by`), the Anthropic fields (`type`, `display_name`, `created_at`, `lifecycle`, `max_input_tokens` and `max_tokens` from the model's known limits, and `capabilities`, `deprecated_at`, `retires_at` and `line`, which are always `null`) and marv's `marv_status`, `marv_status_reason`, `marv_variant_of` (variants only), `marv_local`, `marv_virtual`, `marv_capabilities` and `marv_dialects`; the envelope carries `object: "list"` plus `has_more`, `first_id` and `last_id`. Exposed local models and local-capable virtual models also appear as synthesized `<id>:local-only` entries (`marv_local: true`, `marv_variant_of: <id>`); literal upstream IDs ending in `:local-only` are suppressed, since that suffix is a reserved request modifier stripped before catalog lookup. `marv_local` means "requests for this ID are guaranteed to stay on `local: true` providers": false on a virtual model's base entry (ordinary requests may leave the LAN), true on its `:local-only` variant. marv has no creation dates, so `created` is `0` and `created_at` is `1970-01-01T00:00:00Z`; `display_name` is the model ID. Without `limit` the whole list comes back as one page. Models come back in ID order, not newest first as Anthropic returns them. Anthropic paging (`limit` 1–1000, `after_id` or `before_id`) walks that order, after the key's `allowed_models` and `healthy_only=true` have been applied; a `limit` outside 1–1000, or both cursors together, is a `400`. `GET /v1/models/{id}` returns one model (the ID may be sent raw or percent-encoded) and gives `404` for any model the list would not show that key.

## Health and status

Models with failing health checks **stay listed**, annotated with `marv_status` and `marv_status_reason`, so clients can see what is down instead of guessing. Pass `healthy_only=true` to drop them (for strict clients that ignore custom fields). Only models that pass the calling key's `allowed_models` are listed, and `GET /v1/models/{id}` answers `404` for any model the list would not show to that key.

## `:local-only` variants

For every local real model and every virtual model that still has a statically reachable local candidate after `:local-only` pruning, the list also carries a synthesized `<id>:local-only` entry with `marv_local: true`, `marv_variant_of: <id>` and the base entry's capabilities and status. `marv_local` is `true` exactly when requests for that ID are guaranteed to stay on `local: true` providers: true for models of a local provider and for every `:local-only` variant, false on a local-capable virtual model's base entry (ordinary requests may leave the LAN). Pure cloud models, models that are not local-capable, and unexposed models never emit one. See [privacy.md](privacy.md).

## Capabilities in the list

`max_input_tokens` is the model's `max_input_tokens` capability, falling back to `context_window` (input can never exceed the window); `max_tokens` is `max_output_tokens`. Either is `null` when unknown. Virtual models take these from their inherited target or their own `capabilities` override. The effective thinking levels appear in `marv_capabilities.thinking_levels`. Anthropic's own `capabilities` object is deliberately left `null`: its shape differs from `marv_capabilities`, and a partial one would mislead. See [capabilities.md](capabilities.md).
