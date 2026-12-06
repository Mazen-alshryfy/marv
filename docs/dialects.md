# Dialects and translation

marv speaks three client dialects on its data plane:

| Dialect | Endpoints |
|---|---|
| `openai` | `POST /v1/chat/completions`, `POST /v1/responses` ([responses-api.md](responses-api.md)), `GET /v1/models` |
| `anthropic` | `POST /v1/messages`, `POST /v1/messages/count_tokens`, `GET /v1/models` |
| `typesafe` | `POST /v1/systemone`, `GET /v1/models` ([typesafe.md](typesafe.md)) |

Providers speak them too, in both directions. The rule that keeps requests lossless: **when the client and the upstream share a dialect, the payload passes through with only `model` and the auth headers rewritten**, so vendor and beta fields (`cache_control`, thinking signatures, `reasoning_effort`, custom sampling parameters) survive intact. Translation happens only when it has to, and native passthrough is always preferred.

## Configuration schema

The keys this page covers, with defaults. `<angle brackets>` are placeholders; this is a map of the schema, not a loadable config.

```yaml
providers:
  <name>:
    endpoint:
      dialects: [openai, anthropic]        # native dialects (openai | anthropic | typesafe),
                                           # primary first; default [openai], or from the name
                                           # (anthropic, typesafe) or engine ollaya;
                                           # typesafe cannot be combined with another
      base_url: <url>                      # used for the primary dialect, discovery, health and classifiers
      dialect_base_urls: {anthropic: <url>}   # default none; non-primary dialects only
      dialect_base_urls_allow_remote: false   # default false; local providers: allow another host
      dialect_auth: {anthropic: bearer}       # bearer | x-api-key | both; default inferred:
                                              # openai -> bearer; anthropic -> x-api-key, or
                                              # both when the primary dialect is not anthropic
    default_capabilities:                  # or models.<id>.capabilities; shape translated requests
      thinking_form: adaptive | manual | none            # unset: chosen from the model name
      sampling_params: <bool>              # unset: from the model name (Anthropic), else sent
      output_limit_field: max_tokens | max_completion_tokens   # unset: from the model name
      thinking_levels: [<none|minimal|low|medium|high|xhigh|max>, ...]
                                           # unset: low, medium, high assumed

virtual_providers:
  <ns>:
    dialects: [openai, anthropic, typesafe]   # default for its models
    models:
      <name>:
        dialects: [...]                       # default: every dialect all targets can serve;
                                              # narrows only; [] is an error

server:
  timeouts: {ttft: 30s, classifier: 2s}       # defaults; count_tokens caps ttft at 5s
```

```yaml
"vllm[yoshi]":
  local: true
  endpoint:
    engine: vllm
    base_url: "http://yoshi.lab:8000"
    dialects: [openai, anthropic]   # primary first
```

## Native multi-dialect providers

Many servers speak both wire formats. Declare `endpoint.dialects: [openai, anthropic]` on a provider (primary first) and marv passes requests in either dialect straight through with no translation.

- **Only list dialects your server version really serves.** marv does not probe for them. If the server does not serve one, requests in that dialect fail with the upstream's `404` and do not fall back; marv logs a one-time `declared_dialect_unsupported` warning per provider and dialect and counts each occurrence in `marv_declared_dialect_unsupported_total`.
- **Where the version claims come from** (all serve both dialects on one base URL): llama.cpp `llama-server` from January 2026 (project docs); vLLM from v0.11.1 (release notes; confirmed against a live v0.34.0); Strata 0.2.x (project docs); OpenRouter at `/api/v1/messages` (its docs; not tested with non-Anthropic models, so it is left commented out in `configs/real-world.yaml`).
- **Different URL for the second dialect**: add `endpoint.dialect_base_urls: {anthropic: <url>}`. It is normalised like `endpoint.base_url` (a trailing `/` or `/v1` is dropped) and may not override the primary dialect, because discovery, health checks and classifier calls always use `endpoint.base_url`. On a `local: true` provider it must share `endpoint.base_url`'s scheme and host (another port is fine), since `:local-only` requests are sent there; `endpoint.dialect_base_urls_allow_remote: true` lifts that check.
- **Auth headers**: OpenAI wire uses a bearer token. Anthropic wire uses `x-api-key`, and for an OpenAI-primary provider the bearer token as well (vLLM accepts only bearer); an Anthropic-primary provider gets `x-api-key` only. Override per dialect with `endpoint.dialect_auth: {anthropic: bearer}` (`bearer`, `x-api-key` or `both`).
- **Shared health state**: circuit breakers and drains are keyed by model and provider, not by dialect. Errors on one dialect open the breaker for the other, and draining one drains both. That suits a single-process local server; on a gateway such as OpenRouter it means an outage of one endpoint takes the model out for both.
- **Audit**: every routing decision records `client_dialect`, `upstream_dialect`, `translated`, and `upstream_host`, so the log shows where a request was sent and whether cross-dialect translation ran.

## Cross-dialect translation

When a client sends `/v1/chat/completions` to an Anthropic-only provider or `/v1/messages` to an OpenAI-only provider, marv translates the request, non-streaming response, error envelope, and SSE stream (text, vision, tool calls/results, thinking/reasoning blocks, and JSON-schema structured outputs) to and from the provider's primary dialect while keeping native passthrough preferred whenever the provider speaks the client's dialect. Limits and failure handling:

- A request that cannot be expressed in the target dialect (PDF `document` blocks, `file`/`input_audio` parts, server-tool history, a `tool_choice` naming a dropped tool, no non-empty messages) moves on to the next candidate. The client gets `400` only if no candidate could take it and none failed for a retryable reason; otherwise it gets that failure's usual `502`/`503`/`504`. The `400` names the dialect pair and the unsupported feature, not the provider or model.
- A `2xx` body that is not a completion (an error envelope, no `choices`), an in-band stream error before any content, and a stream that ends without its terminal event (`finish_reason`/`[DONE]`, or `message_delta`/`message_stop`) count as failures: before the response is committed marv falls back; after, the client gets a dialect-correct error event instead of a fabricated clean finish.
- OpenAI `reasoning_effort` becomes adaptive thinking with `output_config.effort` on Claude 4.6 and later, and a `budget_tokens` budget on earlier or unrecognised models (dropped there when `tool_choice` forces a tool or the request continues a tool loop, which manual thinking rejects). Which named thinking levels a model accepts is declared per model via `capabilities.thinking_levels` (canonical scale `none < minimal < low < medium < high < xhigh < max`); a requested level the target does not accept maps to the nearest supported one, ties rounded up (so `high` on a model supporting only `medium`/`xhigh` becomes `xhigh`, while `xhigh` on an undeclared model still becomes `high`). Every such mapping is recorded on the routing decision (`thinking_mapping`) and debug log. Anthropic `output_config.effort` toward OpenAI dialects follows the same rule, defaulting to the `low`/`medium`/`high` set `reasoning_effort` accepts everywhere unless the model declares wider levels. OpenAI reasoning text is not returned to Anthropic clients as `thinking` blocks, because those would be unsigned and break later native Anthropic turns. Requests to `o`-series and `gpt-5` models use `max_completion_tokens`.
- **Request forms.** Three choices above are read from the upstream model name: the thinking form (adaptive on Claude 4.6 and later, Fable and Mythos), whether `temperature` and `top_p` are sent (dropped for Claude Opus 4.7 and later, every Claude 5 model, Fable and Mythos, which reject non-default values), and the output-limit field. A deployment name, gateway alias or privately named fine-tune is not recognised by name, so each can be declared in `capabilities`, per model or as a provider `default_capabilities`: `thinking_form` (`adaptive`, `manual` or `none`, which never sends a thinking configuration), `sampling_params` (`false` drops `temperature` and `top_p` from requests translated to either dialect; only Anthropic upstreams have a name rule, so an OpenAI-dialect upstream is sent both unless this is declared) and `output_limit_field` (`max_tokens` or `max_completion_tokens`). A declared value overrides the name rule; unset keeps it. Anthropic's Models API states which thinking types a model accepts, so `thinking_form` is discovered for an Anthropic provider. These settings only shape translated requests: they never reject one and do not touch same-dialect passthrough.
- Upstream SSE comment keepalives keep `stream_idle` alive and are forwarded as client keepalives (`ping` events for Anthropic clients, `:` comments for OpenAI clients); they do not count as a first token.

## Virtual model dialects

A virtual model serves the client dialects that all of its targets can serve, so no target is ever dead weight.

- **What a target can serve**: a chat model serves `openai`, `anthropic` and `typesafe` (the chat dialects translate into each other, and a `POST /v1/systemone` request is translated for a chat model). A TypeSafe model serves `typesafe` only.
- **What follows**: a simple virtual model over chat targets serves all three; one with a TypeSafe target serves `typesafe` only, and may fall back to chat models; a complex virtual model never serves `typesafe`, because a `/v1/systemone` request has no prompt to classify. A classifier's dialect does not count: it is called by marv, not by the client.
- **`dialects`** on a virtual model, or on its virtual provider as the default for its models, narrows that to the dialects the model is meant for, for example `dialects: [typesafe]` for a question-answering model over chat targets, or `dialects: [openai]`. It cannot add a dialect: declaring one that a target cannot serve is a load error, as is a virtual model left with no dialect at all (a TypeSafe target in a complex model, or next to one). An empty list (`dialects: []`) is also an error; leave the key out to use the default.
- **Live route overrides** are validated the same way. An override that points a virtual model at one serving fewer dialects narrows the first model too, or is refused if that model declares a dialect it would lose.
- **At request time** a request in a dialect the virtual model does not serve gets a `400` dialect mismatch, as for a concrete model. An unknown model on an endpoint the top-level `routing.catch_all` cannot serve gets a `404`, instead of falling into it.
- **Routing rules** see the request's dialect as `dialect` (`"openai"`, `"anthropic"` or `"typesafe"`), so one model name can route differently per endpoint: `when: 'model == "default" && dialect == "typesafe"'`.
- The dashboard marks a virtual model that does not serve both chat dialects, and `/v1/models` reports `marv_dialects`.

## Token counting

`POST /v1/messages/count_tokens` follows the same key, `allowed_models` and `:local-only` rules as `/v1/messages`, but never calls a classifier and never touches sticky sessions. For a complex virtual model the count therefore comes from its `catch_all` target's tokenizer, which may differ from the class that later serves the real request; `X-Marv-Model` on the response names the model that answered. It is passed to the first Anthropic-speaking candidate; when there is none, or that server lacks the route, fails or does not answer within `server.timeouts.ttft` capped at 5s, marv answers `200` with its own estimate. The `X-Marv-Token-Count` header says `upstream` or `estimated`. An upstream `401`/`402`/`403` (a broken provider key) also logs one `count_tokens_upstream_auth_failed` warning per provider. Count requests leave circuit breakers, health state and inference metrics alone and are counted in `marv_count_tokens_total`.
