# marv

**marv** is a privacy-aware, local-first LLM model router written in Go. It sits between your clients (OpenAI, Anthropic and TypeSafe SDKs, coding agents, CI jobs) and your models (cloud APIs and your own llama.cpp, vLLM and Ollaya servers), and decides per request where each one goes, with composable virtual models, LLM-classifier routing with capability pruning, and fail-closed `:local-only` enforcement.

## Features

- **Virtual models.** Name a route once (`virtual/coder`) and give it a primary, weighted fallbacks, a local fallback, or an LLM classifier that picks among classes. They nest, and cycles are rejected. → [virtual-models.md](docs/virtual-models.md), [routing.md](docs/routing.md)
- **Local-first, fail-closed privacy.** Append `:local-only` to a model name, or set `force_local_only` on a key, and nothing leaves your network: non-local targets are pruned, local fallbacks promoted, and a hard transport guard backs it up. → [privacy.md](docs/privacy.md)
- **Cloud and local providers side by side.** Passthrough, aliasing and multi-key rotation for hosted APIs; discovery, slot and queue awareness for llama.cpp, vLLM and Ollaya. → [cloud-providers.md](docs/cloud-providers.md), [local-providers.md](docs/local-providers.md)
- **One endpoint, three dialects.** OpenAI Chat Completions and Responses, Anthropic Messages and TypeSafe, passed through losslessly when client and upstream agree and translated (including streaming, tools, vision and thinking) when they do not. → [dialects.md](docs/dialects.md), [responses-api.md](docs/responses-api.md), [typesafe.md](docs/typesafe.md)
- **Capability-aware, fail-open.** marv prunes targets that are *known* not to fit (no vision, too small a window) before sending, never because it does not know. Discovery, an offline embedded table and per-model overrides, with provenance. → [capabilities.md](docs/capabilities.md)
- **Sticky sessions, escalation, circuit breakers.** Conversations stay on one model until they outgrow it; saturated or failing servers are routed around; first-token deadlines let slow targets fall back. → [resilience.md](docs/resilience.md)
- **Observable.** Structured routing-decision logs, Prometheus metrics, optional OTLP traces. → [observability.md](docs/observability.md)
- **Operable.** A read-only GitHub-SSO dashboard, and an opt-in REST and MCP control plane to drain targets and re-route live. → [admin.md](docs/admin.md)
- **One model list** that the OpenAI, Anthropic and TypeSafe SDKs all read, with health status. → [model-list.md](docs/model-list.md)
- **Small to run.** One static binary, a distroless image, a stateless Helm chart, all state in memory.

## Quick start

Requires Go (managed via `mise.toml`):

```bash
mise install
go test -race ./...

# Validate a config (placeholder env vars allowed, as in CI)
go run ./cmd/marv -validate -allow-missing-env -config configs/examples/cloud-fallback.yaml

# Run it
export ANTHROPIC_API_KEY=... OPENROUTER_API_KEY=... MARV_KEY=choose-a-secret
go run ./cmd/marv -config configs/examples/cloud-fallback.yaml

curl localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $MARV_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"virtual/smart","messages":[{"role":"user","content":"hello"}]}'
```

Data plane on `:8080`; the admin listener (`/metrics`, `/healthz`, `/readyz`, control plane, dashboard) defaults to `127.0.0.1:9090`. Every `${env.VAR}` in a config must be set, and not empty, at startup.

## Examples

Complete configurations, each validated in CI (`scripts/check.sh config`). The full-size reference, with every provider and class from a real homelab, is [`configs/real-world.yaml`](configs/real-world.yaml).

### Cloud fallback

One name over two providers: Claude first, Qwen on OpenRouter if it fails.

```yaml
# Two cloud providers behind one name: Claude first, Qwen via OpenRouter if it fails.
# Clients call `virtual/smart`, or a passed-through model directly
# (`anthropic/claude-opus-5-5`, `openrouter/qwen/qwen3.8-27b`). With no
# routing.catch_all, any other model name gets a 404.
version: 2

providers:
  anthropic:
    keys: ["${env.ANTHROPIC_API_KEY}"]
    passthrough: ["claude-*-5-5"]
  openrouter:
    keys: ["${env.OPENROUTER_API_KEY}"]
    passthrough: ["qwen/qwen3.8-27b"]

virtual_keys:
  me:
    name: Me
    key: ${env.MARV_KEY}

virtual_providers:
  virtual:
    models:
      smart:
        type: simple
        route:
          target: anthropic/claude-opus-5-5
          fallbacks:
            - target: openrouter/qwen/qwen3.8-27b
              weight: 100
```

### Local-first with a privacy guarantee

A cloud model for ordinary requests and a local model for private ones. `virtual/chat` is served by Anthropic; `virtual/chat:local-only`, or any call using the `private` key, is served by the local box and cannot reach Anthropic. (`local_fallback` is not an outage fallback: it is used only under `:local-only`.)

```yaml
# A local llama.cpp server with a cloud model in front of it. Requests for
# `virtual/chat:local-only`, or any request made with the `private` key, never
# leave the LAN: the cloud target is pruned and the local fallback is promoted.
# local_fallback is used only for :local-only requests; an ordinary request
# that Anthropic fails has no fallback (add one under route.fallbacks for that).
version: 2

providers:
  "llamacpp[box]":
    local: true
    discover: true
    endpoint:
      engine: llamacpp
      base_url: http://box.lan:8095
      dialects: [openai, anthropic]   # llama-server speaks both; no translation needed
  anthropic:
    keys: ["${env.ANTHROPIC_API_KEY}"]

virtual_keys:
  me:
    name: Me
    key: ${env.MARV_KEY}
  private:
    name: Never leaves the LAN
    key: ${env.PRIVATE_KEY}
    force_local_only: true

virtual_providers:
  virtual:
    models:
      chat:
        type: simple
        route:
          target: anthropic/claude-sonnet-5-5
          local_fallback: "llamacpp[box]/qwen3.8-27b"
```

### Classifier routing

A small local model classifies each prompt; easy ones stay local, hard ones go to Claude, a rule sends model names ending in the word `review` (`code-review`, but not `codereview`) straight to Opus, and any model name marv does not know goes to the classifier.

```yaml
# A complex virtual model: a small local model classifies each prompt, easy
# ones stay local, hard ones go to Claude. Model names ending in the word
# "review" (`review`, `code-review`, not `codereview`) are routed straight to
# Claude by a rule; anything marv does not know falls into
# `virtual/auto`.
version: 2

providers:
  "llamacpp[box]":
    local: true
    discover: true
    endpoint:
      engine: llamacpp
      base_url: http://box.lan:8095
  anthropic:
    keys: ["${env.ANTHROPIC_API_KEY}"]

virtual_keys:
  me:
    name: Me
    key: ${env.MARV_KEY}

routing:
  rules:
    - name: review
      scope: all
      when: 'model.matches(r"\breview$")'
      target: virtual/reviewer
  catch_all: virtual/auto

virtual_providers:
  virtual:
    models:
      reviewer:
        type: simple
        route:
          target: anthropic/claude-opus-5-5

      auto:
        type: complex
        classifier:
          target: "llamacpp[box]/qwen3.8-27b"
        catch_all:
          target: "llamacpp[box]/qwen3.8-27b"
        classes:
          - name: quick
            signals: ["One-line shell or git questions", "Trivial edits"]
            examples: ["What flag makes rsync skip existing files?"]
            route:
              target: "llamacpp[box]/qwen3.8-27b"
          - name: hard
            signals: ["Multi-file refactors", "Subtle concurrency bugs"]
            examples: ["Find the race in this worker pool"]
            route:
              target: anthropic/claude-opus-5-5
              fallbacks:
                - target: "llamacpp[box]/qwen3.8-27b"
                  weight: 100
```

## Documentation

| Topic | |
|---|---|
| [Cloud providers and models](docs/cloud-providers.md) | Providers, keys, addressing, passthrough, aliases, serving-tier variants |
| [Local engines, providers and models](docs/local-providers.md) | llama.cpp, vLLM, Ollaya, discovery, GPU pools |
| [Virtual providers and models](docs/virtual-models.md) | Simple and complex models, classifiers, pruning, nesting |
| [Routing rules and fallbacks](docs/routing.md) | CEL rules, catch-all, weighted fallbacks, virtual keys |
| [Local-only routing and local fallbacks](docs/privacy.md) | `:local-only`, `force_local_only`, fail-closed guarantees |
| [Sticky sessions, escalation, circuit breakers](docs/resilience.md) | Session pinning, spillover, first-token deadline |
| [Dialects and translation](docs/dialects.md) | Native multi-dialect providers, cross-dialect translation, token counting |
| [OpenAI Responses API](docs/responses-api.md) | Passthrough, translation, server-held state |
| [TypeSafe and Ollaya](docs/typesafe.md) | The `typesafe` dialect, `/v1/systemone` |
| [Capabilities: discovery, gaps, overrides](docs/capabilities.md) | What marv knows about models and how to correct it |
| [The model list](docs/model-list.md) | `GET /v1/models` for every SDK |
| [Logs and metrics](docs/observability.md) | Decision logs, Prometheus, OTLP traces |
| [Dashboard and control plane (MCP)](docs/admin.md) | Admin listener, GitHub SSO dashboard, REST and MCP |

Design and project material: [docs/spec.md](docs/spec.md) (architecture and functional specification), [docs/roadmap.md](docs/roadmap.md) (draft roadmap), [docs/CI.md](docs/CI.md) (workflow suite), [docs/research/](docs/research/) (adversarial review, market survey, implementation options), and [configs/testdata/](configs/testdata/) (valid and invalid DSL fixtures driving the test suite). [docs/comparisons/](docs/comparisons/README.md) compares marv with LiteLLM, Bifrost, Portkey, Envoy AI Gateway, TensorZero, Kong, Higress, Apache APISIX, vLLM Semantic Router, llm-d and Helicone, leading with what marv does not do.
