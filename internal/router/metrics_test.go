package router

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/store"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// metricsTestYAML has one local provider with its own shared scope (la), one
// provider in a gpu_pool (lb) and one cloud provider with no shared scope.
const metricsTestYAML = `
version: 2
server:
  allow_anonymous: true
circuit_breakers:
  default:
    consecutive_errors: 2
    cooldown: 30s
  pools:
    gpu0:
      slot_utilization_open: 0.8
      slot_utilization_close: 0.5
providers:
  la:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: http://127.0.0.1:1
    local: true
  lb:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: http://127.0.0.1:2
    local: true
    gpu_pool: gpu0
    passthrough: ["m2"]
  cloud:
    endpoint:
      dialects: [openai]
      base_url: http://127.0.0.1:3
virtual_providers:
  v:
    models:
      m:
        type: simple
        route:
          target: la/m1
          fallbacks:
            - target: lb/m2
              weight: 50
            - target: cloud/m3
              weight: 50
`

func newMetricsTestRouter(t *testing.T, yaml string) (*Router, *catalog.Catalog, *config.Config) {
	t.Helper()
	cfg, err := config.Load([]byte(yaml), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	rt, err := New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	return rt, cat, cfg
}

// gather collects the StateCollector into a fresh registry and returns each
// series as "name{k=v,...}" -> value, labels sorted, empty labels kept.
func gather(t *testing.T, rt *Router) map[string]float64 {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(NewStateCollector(rt))
	fams, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	out := make(map[string]float64)
	for _, fam := range fams {
		if fam.GetType() != dto.MetricType_GAUGE {
			t.Fatalf("%s: want gauge, got %v", fam.GetName(), fam.GetType())
		}
		for _, m := range fam.GetMetric() {
			out[seriesKey(fam.GetName(), m.GetLabel())] = m.GetGauge().GetValue()
		}
	}
	return out
}

func seriesKey(name string, labels []*dto.LabelPair) string {
	parts := make([]string, 0, len(labels))
	for _, l := range labels {
		parts = append(parts, l.GetName()+"="+l.GetValue())
	}
	sort.Strings(parts)
	return name + "{" + strings.Join(parts, ",") + "}"
}

func breakerKey(scope, provider, model, pool, state string) string {
	return seriesKey("marv_circuit_breaker_state", []*dto.LabelPair{
		lp("scope", scope), lp("provider", provider), lp("model", model), lp("pool", pool), lp("state", state),
	})
}

func providerKey(name, provider string, extra ...string) string {
	labels := []*dto.LabelPair{lp("provider", provider)}
	for i := 0; i+1 < len(extra); i += 2 {
		labels = append(labels, lp(extra[i], extra[i+1]))
	}
	return seriesKey(name, labels)
}

func lp(k, v string) *dto.LabelPair { return &dto.LabelPair{Name: &k, Value: &v} }

// assertBreakerState checks that exactly the wanted state is 1 for the scope.
func assertBreakerState(t *testing.T, got map[string]float64, scope, provider, model, pool string, want BreakerState) {
	t.Helper()
	for _, s := range breakerStates {
		key := breakerKey(scope, provider, model, pool, string(s))
		v, ok := got[key]
		if !ok {
			t.Errorf("missing series %s", key)
			continue
		}
		wantV := 0.0
		if s == want {
			wantV = 1
		}
		if v != wantV {
			t.Errorf("%s = %v, want %v", key, v, wantV)
		}
	}
}

func TestStateCollectorBreakerStates(t *testing.T) {
	rt, _, cfg := newMetricsTestRouter(t, metricsTestYAML)
	cb := rt.Breaker()
	now := time.Unix(1_800_000_000, 0)
	cb.now = func() time.Time { return now }
	la, lb, cloud := cfg.Providers["la"], cfg.Providers["lb"], cfg.Providers["cloud"]

	// la/m1: two model errors trip the model scope only (provider:la stays closed).
	for i := 0; i < 2; i++ {
		cb.Release("la/m1", "la", la, 0, 0, OutcomeModelError, "5xx")
	}
	// lb/m2: two transport errors trip the model scope and the shared pool:gpu0 scope.
	for i := 0; i < 2; i++ {
		cb.Release("lb/m2", "lb", lb, 0, 0, OutcomeTransportError, "dial")
	}
	// cloud/m3: trip, wait out the cooldown, and let one request claim the canary.
	for i := 0; i < 2; i++ {
		cb.Release("cloud/m3", "cloud", cloud, 0, 0, OutcomeModelError, "5xx")
	}
	now = now.Add(31 * time.Second)
	if ok, reason := cb.Acquire("cloud/m3", "cloud", cloud); !ok {
		t.Fatalf("canary acquire: %s", reason)
	}
	now = now.Add(-31 * time.Second) // la/m1 and lb/m2 back inside their cooldown

	// A scope minted for a model that neither config nor catalog knows (what a
	// stray client-supplied name would look like) must never become a series.
	cb.Allow("cloud/client-made-this-up", "cloud", cloud)

	got := gather(t, rt)
	assertBreakerState(t, got, "model", "la", "m1", "", BreakerOpen)
	assertBreakerState(t, got, "provider", "la", "", "", BreakerClosed)
	assertBreakerState(t, got, "model", "lb", "m2", "", BreakerOpen)
	assertBreakerState(t, got, "pool", "", "", "gpu0", BreakerOpen)
	assertBreakerState(t, got, "model", "cloud", "m3", "", BreakerHalfOpen)
	for k := range got {
		if strings.Contains(k, "client-made-this-up") {
			t.Errorf("unknown model leaked into metrics: %s", k)
		}
		if strings.Contains(k, "scope=provider") && strings.Contains(k, "provider=lb") {
			t.Errorf("lb is in a gpu_pool and has no provider scope, got %s", k)
		}
	}

	// Once the cooldown has elapsed an untouched open breaker admits a canary,
	// so it reports half_open rather than open forever.
	now = now.Add(31 * time.Second)
	got = gather(t, rt)
	assertBreakerState(t, got, "model", "la", "m1", "", BreakerHalfOpen)
	assertBreakerState(t, got, "pool", "", "", "gpu0", BreakerHalfOpen)

	// A successful canary closes the half-open scope.
	cb.Release("cloud/m3", "cloud", cloud, 0, 0, OutcomeSuccess, "")
	got = gather(t, rt)
	assertBreakerState(t, got, "model", "cloud", "m3", "", BreakerClosed)
}

func TestStateCollectorSlotsFromFakeLlamaCpp(t *testing.T) {
	llama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
		case "/props":
			_, _ = w.Write([]byte(`{"total_slots":4,"default_generation_settings":{"n_ctx":8192}}`))
		case "/slots":
			_, _ = w.Write([]byte(`[{"is_processing":true},{"is_processing":true},{"is_processing":true},{"is_processing":false}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer llama.Close()

	yaml := strings.Replace(metricsTestYAML, "base_url: http://127.0.0.1:1", "base_url: "+llama.URL+"\n    discover: true", 1)
	rt, cat, cfg := newMetricsTestRouter(t, yaml)
	before := time.Now()
	cat.RefreshAll(context.Background())

	// Before any traffic: polled numbers, nothing in flight, not saturated.
	got := gather(t, rt)
	want := map[string]float64{
		providerKey("marv_provider_slots", "la"):                                                   4,
		providerKey("marv_provider_slots_busy", "la"):                                              3,
		providerKey("marv_provider_in_flight_requests", "la"):                                      0,
		providerKey("marv_provider_slots_saturated", "la"):                                         0,
		providerKey("marv_provider_slots_utilization_threshold_ratio", "la", "threshold", "open"):  0.9,
		providerKey("marv_provider_slots_utilization_threshold_ratio", "la", "threshold", "close"): 0.7,
		providerKey("marv_provider_in_flight_requests", "lb"):                                      0,
		providerKey("marv_provider_in_flight_requests", "cloud"):                                   0,
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || g != v {
			t.Errorf("%s = %v (present %v), want %v", k, g, ok, v)
		}
	}
	ts := got[providerKey("marv_provider_slots_last_poll_timestamp_seconds", "la")]
	if ts < float64(before.Unix()) || ts > float64(time.Now().Unix()+1) {
		t.Errorf("last poll timestamp %v not within the refresh", ts)
	}
	// Providers that report no slots get only the in-flight gauge.
	for _, p := range []string{"lb", "cloud"} {
		if _, ok := got[providerKey("marv_provider_slots", p)]; ok {
			t.Errorf("%s reports no slots but has a marv_provider_slots series", p)
		}
	}

	// One request through marv: max(in_flight=1, fresh busy=3)/4 = 0.75 < 0.9.
	if ok, reason := rt.Breaker().Acquire("la/m1", "la", cfg.Providers["la"]); !ok {
		t.Fatalf("acquire 1: %s", reason)
	}
	got = gather(t, rt)
	if got[providerKey("marv_provider_in_flight_requests", "la")] != 1 || got[providerKey("marv_provider_slots_saturated", "la")] != 0 {
		t.Errorf("after 1 acquire: in_flight=%v saturated=%v, want 1 and 0",
			got[providerKey("marv_provider_in_flight_requests", "la")], got[providerKey("marv_provider_slots_saturated", "la")])
	}
	// Four in flight: 4/4 >= 0.9, the router latches the provider saturated.
	for i := 0; i < 3; i++ {
		if ok, reason := rt.Breaker().Acquire("la/m1", "la", cfg.Providers["la"]); !ok {
			t.Fatalf("acquire %d: %s", i+2, reason)
		}
	}
	if ok, _ := rt.Breaker().Allow("la/m1", "la", cfg.Providers["la"]); ok {
		t.Fatalf("expected la saturated")
	}
	got = gather(t, rt)
	if got[providerKey("marv_provider_in_flight_requests", "la")] != 4 || got[providerKey("marv_provider_slots_saturated", "la")] != 1 {
		t.Errorf("after 4 acquires: in_flight=%v saturated=%v, want 4 and 1",
			got[providerKey("marv_provider_in_flight_requests", "la")], got[providerKey("marv_provider_slots_saturated", "la")])
	}
}

func TestStateCollectorDropsSeriesAfterReload(t *testing.T) {
	rt, cat, cfg := newMetricsTestRouter(t, metricsTestYAML)
	cb := rt.Breaker()
	now := time.Now()
	cat.SetProviderSlotsForTest("la", catalog.SlotStats{Total: 2, Busy: 1, UpdatedAt: now})
	cat.SetProviderSlotsForTest("lb", catalog.SlotStats{Total: 2, Busy: 0, UpdatedAt: now})
	for i := 0; i < 2; i++ {
		cb.Release("la/m1", "la", cfg.Providers["la"], 0, 0, OutcomeTransportError, "dial")
		cb.Release("lb/m2", "lb", cfg.Providers["lb"], 0, 0, OutcomeTransportError, "dial")
	}

	got := gather(t, rt)
	assertBreakerState(t, got, "model", "lb", "m2", "", BreakerOpen)
	assertBreakerState(t, got, "pool", "", "", "gpu0", BreakerOpen)
	if _, ok := got[providerKey("marv_provider_slots", "lb")]; !ok {
		t.Fatalf("expected lb slot series before reload")
	}
	// lb's thresholds come from its gpu_pool policy, not the default.
	if o, c := got[providerKey("marv_provider_slots_utilization_threshold_ratio", "lb", "threshold", "open")],
		got[providerKey("marv_provider_slots_utilization_threshold_ratio", "lb", "threshold", "close")]; o != 0.8 || c != 0.5 {
		t.Errorf("lb thresholds open=%v close=%v, want the gpu0 pool's 0.8 and 0.5", o, c)
	}

	// Reload without lb (and so without gpu_pool gpu0). The catalog keeps the
	// providers it was built with, so lb/m2 (a passthrough model) is still in it:
	// the effective config, not the catalog, decides what a live provider is.
	reloaded := strings.Replace(metricsTestYAML, `  lb:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: http://127.0.0.1:2
    local: true
    gpu_pool: gpu0
    passthrough: ["m2"]
`, "", 1)
	reloaded = strings.Replace(reloaded, `            - target: lb/m2
              weight: 50
            - target: cloud/m3
              weight: 50`, `            - target: cloud/m3
              weight: 100`, 1)
	next, err := config.Load([]byte(reloaded), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load reloaded config: %v", err)
	}
	if err := rt.SwapConfig(next); err != nil {
		t.Fatalf("swap config: %v", err)
	}
	cat.ApplyConfig(next)

	got = gather(t, rt)
	for k := range got {
		if strings.Contains(k, "provider=lb") || strings.Contains(k, "pool=gpu0") {
			t.Errorf("series outlived its provider's removal: %s", k)
		}
	}
	// The provider that stayed keeps its series.
	assertBreakerState(t, got, "model", "la", "m1", "", BreakerOpen)
	assertBreakerState(t, got, "provider", "la", "", "", BreakerOpen)
	if got[providerKey("marv_provider_slots", "la")] != 2 {
		t.Errorf("la slots lost after reload: %v", got)
	}
}

func TestStateCollectorQueueFromFakeVLLM(t *testing.T) {
	var waiting atomic.Int32
	waiting.Store(9)
	vllm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"q1"}]}`))
		case "/metrics":
			fmt.Fprintf(w, "vllm:num_requests_waiting{model_name=\"q1\"} %d\nvllm:num_requests_running{model_name=\"q1\"} 4\n", waiting.Load())
		default:
			http.NotFound(w, r)
		}
	}))
	defer vllm.Close()

	yaml := strings.Replace(metricsTestYAML, `  cloud:
    endpoint:
      dialects: [openai]`, `  vq:
    endpoint:
      engine: vllm
      dialects: [openai]
      base_url: `+vllm.URL+`
    local: true
    discover: true
    gpu_pool: gpu1
  cloud:
    endpoint:
      dialects: [openai]`, 1)
	yaml = strings.Replace(yaml, `  pools:
`, `  pools:
    gpu1:
      queue_depth_open: 6
      queue_depth_close: 2
`, 1)
	rt, cat, cfg := newMetricsTestRouter(t, yaml)
	before := time.Now()
	cat.RefreshAll(context.Background())

	got := gather(t, rt)
	want := map[string]float64{
		providerKey("marv_provider_queue_requests", "vq", "state", "waiting"):          9,
		providerKey("marv_provider_queue_requests", "vq", "state", "running"):          4,
		providerKey("marv_provider_queue_saturated", "vq"):                             0, // nothing has evaluated the latch yet
		providerKey("marv_provider_queue_depth_threshold", "vq", "threshold", "open"):  6,
		providerKey("marv_provider_queue_depth_threshold", "vq", "threshold", "close"): 2,
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || g != v {
			t.Errorf("%s = %v (present %v), want %v", k, g, ok, v)
		}
	}
	ts := got[providerKey("marv_provider_queue_last_poll_timestamp_seconds", "vq")]
	if ts < float64(before.Unix()) || ts > float64(time.Now().Unix()+1) {
		t.Errorf("last poll timestamp %v not within the refresh", ts)
	}
	// Providers whose queue marv does not poll get no queue series.
	for k := range got {
		if strings.Contains(k, "marv_provider_queue") && !strings.Contains(k, "provider=vq") {
			t.Errorf("unexpected queue series %s", k)
		}
	}

	// The router evaluates the latch on its next routing check: 9 waiting >= 6 opens it.
	if sat, _ := rt.Breaker().QueueSaturated("vq", cfg.Providers["vq"]); !sat {
		t.Fatalf("expected vq queue saturated")
	}
	if got := gather(t, rt)[providerKey("marv_provider_queue_saturated", "vq")]; got != 1 {
		t.Errorf("queue_saturated = %v after the latch opened, want 1", got)
	}

	// A fresh poll below the close threshold releases it.
	waiting.Store(1)
	time.Sleep(10 * time.Millisecond) // the next poll must be newer than the last one seen
	cat.RefreshAll(context.Background())
	if sat, _ := rt.Breaker().QueueSaturated("vq", cfg.Providers["vq"]); sat {
		t.Fatalf("expected vq queue released")
	}
	got = gather(t, rt)
	if got[providerKey("marv_provider_queue_requests", "vq", "state", "waiting")] != 1 || got[providerKey("marv_provider_queue_saturated", "vq")] != 0 {
		t.Errorf("after release: waiting=%v saturated=%v, want 1 and 0",
			got[providerKey("marv_provider_queue_requests", "vq", "state", "waiting")], got[providerKey("marv_provider_queue_saturated", "vq")])
	}
}

func TestStateCollectorResponseStates(t *testing.T) {
	rt, _, _ := newMetricsTestRouter(t, metricsTestYAML)
	key := seriesKey("marv_response_states", nil)

	if v, ok := gather(t, rt)[key]; !ok || v != 0 {
		t.Fatalf("empty map: %s = %v (present %v), want 0", key, v, ok)
	}

	states := rt.ResponseStates()
	st := store.ResponseState{TargetID: "cloud/m3", ProviderID: "cloud"}
	states.Set(store.ResponseStateKey{VirtualKeyID: "k1", Kind: store.ResponseStateResponse, ID: "resp_1"}, st)
	states.Set(store.ResponseStateKey{VirtualKeyID: "k1", Kind: store.ResponseStateConversation, ID: "conv_1"}, st)
	states.Set(store.ResponseStateKey{VirtualKeyID: "k1", Kind: store.ResponseStateResponse, ID: "resp_1"}, st) // update, not a new entry

	if got := gather(t, rt); got[key] != 2 {
		t.Errorf("%s = %v, want 2", key, got[key])
	}
}
