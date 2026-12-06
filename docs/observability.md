# Logs and metrics

Telemetry is marv's primary output: structured logs for Loki, Prometheus metrics for Alloy, and optional OTLP traces for Tempo. There is no database; everything is in memory and bounded.

## Configuration schema

The keys this page covers, with defaults. `<angle brackets>` are placeholders; this is a map of the schema, not a loadable config.

```yaml
telemetry:
  log_level: info                  # debug | info (default) | warn | error; anything else is info
  ring_buffer_max_bytes: 67108864  # default 64 MiB; hard cap on recent decisions kept in memory
  debug_body_max_bytes: 65536      # default 64 KiB per captured body
  redact_local_only_bodies: true   # default true
  prometheus:
    enabled: true                  # default true
    path: /metrics                 # default /metrics, on the admin listener
  otlp:
    enabled: false                 # default false
    endpoint: <base url>           # required when enabled; http(s), no userinfo;
                                   # /v1/traces is appended unless already present
    service_name: marv             # default marv
    headers: {<name>: <value>}     # default none; ${env.VAR} works; put collector credentials here
    sample_ratio: 1                # default 1; 0..1, for requests without a caller traceparent

virtual_keys:
  <id>:
    debug_logging: false           # default false; capture request/response bodies for this key
```

```yaml
telemetry:
  log_level: info
  ring_buffer_max_bytes: 67108864   # 64 MiB hard cap
  debug_body_max_bytes: 65536       # per entry, base64 stripped
  redact_local_only_bodies: true
  prometheus: {enabled: true, path: /metrics}
  otlp:
    enabled: false
    endpoint: http://alloy.monitoring.svc:4318
```

## Logs and routing decisions

Every request produces a structured `slog` JSON `routing_decision` record: the matched rule, virtual-model traversal, pruning reasons (`capability_rejections`), classifier outcome and latency, fallback and circuit-breaker triggers, thinking-level mappings, and the final upstream. Records also carry:

- `client_dialect`, `upstream_dialect`, `translated` and `upstream_host`: where the request went and whether cross-dialect translation ran ([dialects.md](dialects.md));
- `endpoint`, to tell Responses and Chat Completions traffic apart, and `state_pin` (`key`, `target` or `target+key`) when server-held state steered the request ([responses-api.md](responses-api.md));
- `trace_id` and `span_id`, for Loki to Tempo correlation.

Recent decisions are kept in a **byte-capped** in-memory ring buffer, so RAM stays bounded even under multimodal traffic, and are readable through the [control plane](admin.md#control-plane-rest-and-mcp) with prompt and response bodies stripped.

**Debug bodies.** A [virtual key](routing.md#virtual-keys) with `debug_logging: true` captures request and response bodies (truncated to `debug_body_max_bytes`) with `Authorization` and `x-api-key` scrubbed and base64 image blobs removed. Bodies of `:local-only` requests are redacted from debug logs and external exports even with debug logging on (`redact_local_only_bodies`, default on; [privacy.md](privacy.md)).

## Prometheus

Served on the admin listener at `/metrics` (unauthenticated, so keep that listener off the public internet, see [admin.md](admin.md)).

| Series | Labels | What it measures |
|---|---|---|
| `marv_requests_total` | `virtual_key`, `route_model`, `upstream_provider`, `upstream_model`, `status`, `local_only` | Inference requests handled |
| `marv_request_duration_seconds` | | End-to-end duration; buckets reach 10 m for long local completions |
| `marv_ttft_seconds` | `upstream_provider`, `upstream_model` | Time to first token or byte; buckets reach 5 m |
| `marv_classifier_duration_seconds` | `classifier_model`, `outcome` | Classifier call latency |
| `marv_fallbacks_total` | `from_model`, `to_model`, `reason` | Runtime fallbacks between candidates |
| `marv_pruned_classes_total` | `virtual_model`, `reason` | Classes pruned before classification |
| `marv_tokens_total` | `upstream_provider`, `upstream_model`, `direction` (`input`, `output`) | Upstream-reported token usage (below) |
| `marv_token_usage_missing_total` | | Successful responses whose upstream reported no usage |
| `marv_circuit_breaker_state` | `scope`, `provider`, `model`, `pool`, `state` | Breaker state per model, local provider and `gpu_pool` scope (read at scrape time) |
| `marv_provider_in_flight_requests` | `provider` | marv's own in-flight requests per provider |
| `marv_provider_slots`, `_slots_busy`, `_slots_saturated`, `_slots_utilization_threshold_ratio`, `_slots_last_poll_timestamp_seconds` | `provider` | llama.cpp slot occupancy and the breaker threshold |
| `marv_provider_queue_requests` | `provider`, `state` (`waiting`, `running`) | vLLM request queue |
| `marv_provider_queue_saturated`, `_queue_depth_threshold`, `_queue_last_poll_timestamp_seconds` | `provider` | Queue saturation, its threshold, and the last poll time |
| `marv_response_states` | | Size of the Responses API state map. Expired entries are removed only when looked up, so this tends toward the map's bound and does not measure live state |
| `marv_response_state_pinned_requests_total` | `state_pin` (`key`, `target`, `target+key`) | Requests steered by known Responses API state, including ones then refused or blocked before reaching an upstream |
| `marv_declared_dialect_unsupported_total` | | Upstream `404`/`405` to a declared non-primary dialect ([dialects.md](dialects.md)) |
| `marv_count_tokens_total` | `source`, `reason` | `count_tokens` requests, which are otherwise kept out of the request series ([dialects.md](dialects.md#token-counting)) |
| `marv_otlp_spans_total` | `outcome` (`exported`, `rejected`, `failed`, `dropped`) | OTLP span accounting |

Notes:

- The breaker, provider and response-state gauges are read from live state at scrape time.
- **Token usage is never estimated.** `marv_tokens_total` is read from the `usage` of non-streaming responses and from the usage events of streams (OpenAI Chat Completions, OpenAI Responses and Anthropic Messages, translated or not) without delaying or buffering the stream. Input counts the whole prompt, cache reads and writes included; output includes reasoning tokens. A successful response whose upstream reported none adds nothing and is counted in `marv_token_usage_missing_total` instead. The usual cause is an OpenAI Chat Completions stream whose client did not set `stream_options.include_usage`; marv does not add it for the client.
- The dashboard's per-model table (requests, 4xx/5xx and transport errors, duration p50/p95, TTFT p50/p99) is computed from these histograms ([admin.md](admin.md)).

Packaging that goes with this: a multi-stage static `Dockerfile` (`distroless/nonroot`) and a stateless Helm chart in `charts/marv/`, with `/healthz` and `/readyz` probes; Prometheus scrape annotations are opt-in and only make sense once `admin_listen` is non-loopback (see `charts/marv/values.yaml`).

## Tracing (OTLP/HTTP)

`telemetry.otlp.enabled`, `endpoint`, `service_name` (default `marv`) and `headers` (`${env.VAR}` works; put collector credentials here, since an `endpoint` with userinfo is rejected). `endpoint` is a base URL: `/v1/traces` is appended to its path unless the path already ends with it, so `http://alloy:4318` and `https://otlp-gateway.example/otlp` both work. Each inference request becomes a `marv.inference` server span with routing metadata and `pruned_class` events, plus one `marv.classifier` client span per classifier call (a hop that falls back to a second classifier model gets one span for each) and one `marv.upstream` client span per upstream attempt (every key try and every fallback candidate), each timed from when it ran. An attempt span carries the provider, upstream model, host, key index, attempt number, upstream HTTP status, time to first token, the `marv.fallback_reason` that led to it and, when it failed, an `error.type` code with status `ERROR` (a client disconnect stays `UNSET`). A request keeps at most 8 classifier and 16 attempt spans; past that the root reports `marv.classifier_spans_total` and `marv.attempt_spans_total`. Spans never carry prompt or response text: upstream and classifier error messages (which can quote either) are exported only as a fixed `error.type` code such as `upstream_http_402` or `classifier_unrecognized_class`, and string attributes are truncated to 256 bytes. Status follows the OTel HTTP server conventions (`ERROR` for 5xx only). marv ingests an incoming W3C `traceparent` (the span joins the caller's trace, and `trace_id`/`span_id` go into the `routing_decision` log for Loki↔Tempo correlation) but does not inject one into upstream or classifier requests. Sampling is parent-based and decided before any span is built: a caller's `traceparent` decides by its sampled flag (flags `00`: nothing is exported for that request), and a request without one is exported with probability `telemetry.otlp.sample_ratio` (`0` to `1`, default `1`: export everything), using the OpenTelemetry trace-ID-ratio rule so the decision is the same for a given trace ID everywhere. Requests rejected before routing (auth, body parsing) and `count_tokens` are not traced. Export is asynchronous and never blocks a request: spans are queued (whole requests at a time, capped by count and by bytes), retried on `429`/`502`/`503`/`504` and transport errors (honouring `Retry-After`), and flushed for up to 5s at shutdown. `marv_otlp_spans_total{outcome="exported|rejected|failed|dropped"}` counts every span, and failures log a `WARN` at most once a minute. The exporter ignores `HTTP(S)_PROXY`, like marv's upstream traffic.

## Trace export smoke test

The OTLP exporter is tested against `httptest` collectors only. To check it against a real one by hand:

1. Start a local Grafana stack with an OTLP receiver: `docker run --rm -p 3000:3000 -p 4318:4318 grafana/otel-lgtm`.
2. Point marv at it (`telemetry.otlp: {enabled: true, endpoint: http://localhost:4318}`) and send one inference request with a `traceparent: 00-<32 hex>-<16 hex>-01` header, through a virtual model that classifies and falls back if you can.
3. On the admin listener, `/metrics` should show `marv_otlp_spans_total{outcome="exported"}` rising within a few seconds and no `failed`/`dropped`.
4. In Grafana (`http://localhost:3000`, Explore, Tempo), open that trace ID (it is also the `trace_id` of the `routing_decision` log line): expect a `marv.inference` root under your parent span with `marv.classifier` and `marv.upstream` children, and no prompt or response text in any attribute.
