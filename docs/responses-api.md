# OpenAI Responses API

`POST /v1/responses` is served alongside Chat Completions. Because it is the one endpoint where the *upstream* can hold state (stored responses, conversations, built-in tools), it has more rules than the others.

## Configuration schema

The keys this page covers, with defaults. `<angle brackets>` are placeholders; this is a map of the schema, not a loadable config.

```yaml
providers:
  <name>:
    default_capabilities:          # or models.<id>.capabilities
      responses_api: true | false  # unset (default): marv asks the upstream and remembers
      hosted_tools: [web_search, ...]   # built-in tool types (web_search also covers
                                        # web_search_preview, ...); [] means none;
                                        # unset (default) means unknown
    keys: [<secret>, ...]          # follow-ups to stored state are pinned to the key that created it

server:
  response_model_mode: requested   # requested (default) | upstream; also applies to the
                                   # "model" inside response.* events
  allow_anonymous: false           # default false; anonymous callers share one state memory

# no other settings: state memory holds up to 50,000 entries for 30 days, in process
```

## Overview

Passed through unchanged, with the model rewritten, to servers that implement the route. A request that uses none of the API's server-held state or built-in tools is translated for any other upstream: to Chat Completions for an OpenAI-compatible server without the route, and to `/v1/messages` for an Anthropic provider. Request inspection reads `input` (a string or items, including images, tool calls and tool outputs), `instructions`, `max_output_tokens`, a `text.format` of type `json_schema` and `strict: true` tools, so virtual-model routing, capability pruning, `:local-only` and sticky sessions work as for Chat Completions. Limits:

## Translation

Passthrough is preferred wherever the route is served. Otherwise `input` items, `instructions`, function tools and their calls and outputs, `tool_choice`, `text.format`, `max_output_tokens`, sampling parameters and `reasoning.effort` are carried over, and the answer comes back as a Response object or `response.*` events, including function-call items and usage. Toward Anthropic the request goes through the same translator as Chat Completions, so its rules and the model's declared request forms apply. What only a Responses API server can do is never dropped silently:

- A request using `previous_response_id`, `conversation`, `item_reference`, an explicit `store: true`, or any tool type other than `function` (built-in tools and `custom` tools alike) is routed only to servers that implement the route.
- `tool_choice` of type `allowed_tools` sends only the allowed tools, with its mode, so the model cannot call a tool the request left out for that turn. One that allows anything but declared function tools is refused.
- A stored `prompt` template, files and images passed by `file_id`, `input_file` parts, and other input item types are refused with a `400` that names the feature.
- Reasoning items in `input` are left out: they are readable only by the model that wrote them. Reasoning text from the upstream is not returned either.
- A translated response is not stored. It reports `store: false`, and its ID cannot be used as a later `previous_response_id`. A request that leaves `store` out is still translated, because clients that never use stored state leave it out too; one that asks for `store: true` is not.
- When an answer is cut short (`max_output_tokens`, a content filter, or a stream that fails), the last output item is reported `incomplete`, not `completed`: a function call's arguments may stop mid-object.

## Finding out whether the route is served

Speaking `openai` does not imply it: many OpenAI-compatible servers serve only Chat Completions. Declare `responses_api: false` in the provider's `default_capabilities` (or a model's `capabilities`) and marv translates without asking; `responses_api: true` records that the route is served. Left unset, marv asks: a `404`/`405` from `/v1/responses` does not count against the model's health and logs a one-time `responses_endpoint_unsupported` warning per provider, and a translatable request is then retried on the same model as Chat Completions before any fallback. When that retry is served, marv skips the route for that model for the next 10 minutes, then asks again so an upgraded server is noticed. Whatever the Chat Completions request answers is handled as for any Chat Completions request, so a second `404` (an unknown model) is relayed, the same as for a model declared `responses_api: false`. A model declared `responses_api: true` is taken at its word and never retried in another form. A request that cannot be translated moves on to the next candidate instead, and with `responses_api: false` the model is pruned for it before dispatch (a request that names it directly gets a `400`).

## Only `POST /v1/responses` is served

`GET /v1/responses/{id}`, cancel and the input-items endpoints are not, so `background: true` is refused with `400`.

## Server-held state goes back to where it was created

`previous_response_id`, `conversation` and `item_reference` refer to state the upstream holds under the account of the key that created it. marv remembers, per virtual key, which target and provider key served each stored response and conversation it relays, and sends a request that continues one back there:

- **Same key.** On a provider with several `keys`, the follow-up uses the key that created the state, even while that key is cooling down, and no other key is tried. The state belongs to the key, not the model, so a follow-up that names another model of the same provider is pinned too.
- **Virtual models.** A follow-up that asks for a virtual model (or that a rule or `routing.catch_all` sends to one) goes straight to the target that holds its state: no classification, no fallbacks, and the sticky session is neither read nor written. This happens only when that virtual model is configured to route to the target (as a primary, fallback or local fallback of its route, `catch_all` or classes, or of a virtual model those name). State therefore never reaches a target the requested model could not, so removing a model from a key's `allowed_models` also ends follow-ups to its targets through other models, and switching mid-conversation to a virtual model without that target gets the `400` below instead of being sent back. `allowed_models`, `:local-only`, and the capability checks on the target still apply.
- **No other target can serve it.** When that target is unhealthy or its key is rate limited, the client gets that failure rather than another target's answer. A `:local-only` follow-up to state held by a non-local target is refused with `403`. These errors do not name the target.
- **What marv does not know.** The memory holds up to 50,000 entries for 30 days, in process, and is lost on restart. It is learned only from answers marv relayed (a response's ID, unless the response was not stored or failed; its conversation; and a `previous_response_id` or `conversation` an upstream accepted), and never from an `item_reference`. A request that continues state marv does not know is handled as it always was: on a virtual model it is refused with `400` (as is state whose target the virtual model does not route to), and on a concrete model it goes out with the provider's keys in rotation, so keys of a provider used that way should belong to one upstream account/project.
- **Anonymous access.** With `allow_anonymous: true` every unauthenticated caller is the same virtual key, so they share one memory: any of them that knows a response ID is routed by it.
- **First-token deadline.** marv's token estimate cannot see the stored history. When the upstream reported the size of the state being continued, that size is added to the visible estimate. Otherwise the deadline assumes the target's input window when that is known, capped at 128k tokens (at most 64s more at the default `ttft_per_1k_tokens`, so a stalled model still falls back), or the visible estimate if that is larger.

## Streaming

OpenAI opens a stream with `response.created`/`response.in_progress` before generating. marv keeps holding its response through those, so the first-token deadline and pre-commit fallback still apply to a model that stalls after them. A `response.failed` (or `error`) event before any output falls back like any other model error; one after output has been relayed is recorded as a failure, not a success. A non-streaming `2xx` whose body has `status: "failed"` falls back the same way and is relayed only if nothing else succeeds. Content TTFT is measured on the first non-empty `.delta` event.

## Hosted tools

`web_search*` and `mcp` tools make the upstream itself contact the network, so `:local-only` requests that carry them are refused with `403`. Outside `:local-only`, `capabilities.hosted_tools` lists the built-in tool types a model supports on its provider (every tool `type` other than `function` and `custom`, which the client runs itself), and a `/v1/responses` request using a type outside the list is pruned from that model. An entry also covers the spellings that extend it with an underscore, so `web_search` covers `web_search_preview` and `web_search_2025_08_26`. `hosted_tools: []` means none are supported; leaving it unset means unknown, and the upstream's own error is relayed. Hosted tools also count as plain tool use for the `tools` capability.

## Response model

Also rewrites the `model` nested in `response.*` SSE events.

## Audit

Decision records carry `endpoint`, so Responses and Chat Completions traffic (both `client_dialect=openai`) can be told apart. A request steered by server-held state carries `state_pin`: `key`, `target` or `target+key`.
