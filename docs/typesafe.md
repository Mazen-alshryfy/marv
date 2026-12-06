# TypeSafe and Ollaya

marv speaks TypeSafe's question-answering API as a third dialect, `typesafe`, alongside `openai` and `anthropic` ([dialects.md](dialects.md)). It is the natural fit for the classifier of a [complex virtual model](virtual-models.md#complex-virtual-models), and `POST /v1/systemone` can also be served by ordinary chat models.

## Configuration schema

The keys this page covers, with defaults. `<angle brackets>` are placeholders; this is a map of the schema, not a loadable config.

```yaml
providers:
  typesafe:                        # the name defaults the two settings below
    endpoint:
      dialects: [typesafe]         # cannot be combined with other dialects
      base_url: https://api.typesafe.ai
    keys: [<secret>]
    passthrough: [<glob>]          # default none: models clients may send to /v1/systemone
                                   # (not needed for a classifier target)

  "ollaya[<instance>]":            # self-hosted TypeSafe-wire server
    local: true
    discover: true                 # default false; exposes every installed model to clients
    endpoint:
      engine: ollaya               # implies dialects: [typesafe]; default port 11435
      base_url: http://<host>:11435

virtual_providers:
  <ns>:
    models:
      <name>:
        classifier:                # a typesafe model may classify for any complex model
          target: <typesafe provider>/<model>

circuit_breakers:
  default: {queue_depth_open: 8, queue_depth_close: 4}   # defaults; Ollaya queue depth feeds these

server:
  response_model_mode: requested   # requested (default) | upstream: the answer's "model"
```

```yaml
providers:
  typesafe:                          # base_url and dialects default from the name
    keys: ["${env.TYPESAFE_API_KEY}"]
```

## Declaring a TypeSafe provider

[TypeSafe](https://api.typesafe.ai/docs) is not a chat API. Its dialect, `typesafe`, is `GET /v1/models` listing `models[].name` and `POST /v1/systemone`, which answers a choice question about a piece of content. Name the provider `typesafe` (which defaults `endpoint.dialects: [typesafe]` and `endpoint.base_url: https://api.typesafe.ai`) or declare `endpoint.dialects: [typesafe]` explicitly, and use one of its models as a complex virtual model's `classifier` target or call it through marv.

## How it classifies

One `choice` question. The prompt excerpt is the content; each surviving class is a criterion described by its signals and examples, plus `bail_out`. The chosen criterion is the class; `bail_out`, an unknown choice or an error goes to the `catch_all`, as with any classifier. marv takes the top choice and does not yet read the answer's confidence.

## Passthrough (`POST /v1/systemone`)

List a model in the provider's `passthrough` (or, for a `local: true` provider such as Ollaya, set `discover: true`) and clients can send TypeSafe requests to marv with `model: typesafe/jev-latest`. The body is relayed unchanged apart from `model` and the upstream key, with virtual keys, key rotation, breakers, metrics (including token usage) and the decision log as for any request. There is no streaming and no classifier call, and with `response_model_mode: requested` (the default) the answer's `model` is the name the client sent.

## Translated for chat models, one way

A `POST /v1/systemone` request can also be served by an OpenAI- or Anthropic-compatible model, named directly or as a fallback of a virtual model.

- marv asks the chat model to rate every option of every question from 0 to 100, with the content as the user message. The prompt asks for a JSON answer; a JSON schema is sent as well only for a model known to enforce one (`structured_outputs: true`, declared or discovered), because a server that does not support it would answer `400`. Empty or missing `state` is sent as the placeholder `(empty)`, since a chat request needs a non-empty user message.
- The answer is built from the ratings: `probabilities` are the ratings normalised to sum to 1, `choice` is the highest rating, compared before rounding (a tie goes to the option that sorts first), and `confidence` is its probability. These are the model's own ratings, not calibrated probabilities as a TypeSafe model gives.
- An option the model left out counts as 0 and one it made up is ignored. A question with no usable rating, or an answer that is not the requested JSON, fails that candidate, so the next one is tried instead of a guess being relayed.
- Only `choice` questions can be translated; another question type is refused with a `400` naming it. Upstream errors reach the client as `{"detail": ...}`, and the decision record shows `translated: true`.

## Never a chat target

The translation does not run the other way, so an OpenAI or Anthropic request is never sent to a TypeSafe model, which only answers questions. Naming one directly gets a `400` (dialect mismatch) without the provider being contacted. On a provider, `typesafe` cannot be combined with other entries in `dialects`.

## Self-hosted: Ollaya

Ollaya serves open decision models behind the same wire. Declare it with `endpoint.engine: ollaya` and a `base_url` (default port `11435`); the engine implies `dialects: [typesafe]` and adds a `/metrics` poll of `ollaya_requests_queued` / `ollaya_requests_in_flight`, which feeds the same queue-depth preference as vLLM (`circuit_breakers.*.queue_depth_open`). Its `/v1/models` lists the models installed, loaded or not, so a healthy model can still pay a load on its first request.

## Discovery

A provider declared `typesafe` whose server answers `/v1/models` in another shape is marked unhealthy with the reason, rather than read as having no models.
