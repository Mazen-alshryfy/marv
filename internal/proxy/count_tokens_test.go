package proxy

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
	"github.com/mwpastore/marv/internal/tokenest"
)

// countUpstream is a fake model server that serves discovery and records every POST.
type countUpstream struct {
	*httptest.Server
	mu   sync.Mutex
	seen []countSeen
}

type countSeen struct {
	path, xAPIKey, authz, version, beta, body string
}

// newCountUpstream answers POST /v1/messages/count_tokens with handle, and every other
// POST with a minimal success body.
func newCountUpstream(t *testing.T, models []string, handle func(w http.ResponseWriter, r *http.Request, body []byte)) *countUpstream {
	t.Helper()
	u := &countUpstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if r.URL.Path == "/v1/models" {
				data := make([]map[string]string, len(models))
				for i, m := range models {
					data[i] = map[string]string{"id": m}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
				return
			}
			http.NotFound(w, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.seen = append(u.seen, countSeen{r.URL.Path, r.Header.Get("x-api-key"), r.Header.Get("Authorization"), r.Header.Get("anthropic-version"), r.Header.Get("anthropic-beta"), string(b)})
		u.mu.Unlock()
		if r.URL.Path == countTokensPath && handle != nil {
			handle(w, r, b)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"msg_1","model":"m","content":[{"type":"text","text":"ok"}]}`))
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *countUpstream) posts() []countSeen {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]countSeen(nil), u.seen...)
}

func answerCount(n int) func(http.ResponseWriter, *http.Request, []byte) {
	return func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "up-count-1")
		_ = json.NewEncoder(w).Encode(map[string]int{"input_tokens": n})
	}
}

type countHarness struct {
	url string
	rt  *router.Router
	tel *telemetry.Collector
	srv *Server
}

// newCountHarness builds the data plane from rawYAML. opts adjust the Server before it
// starts serving (so tests can swap in a logger without racing request handlers).
func newCountHarness(t *testing.T, rawYAML string, clf router.Classifier, opts ...func(*Server)) *countHarness {
	t.Helper()
	cfg, err := config.Load([]byte(rawYAML), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	cat.RefreshAll(context.Background())
	rt, err := router.New(cfg, cat, clf)
	if err != nil {
		t.Fatalf("router: %v", err)
	}
	tel := telemetry.New(cfg.Telemetry, nil)
	srv := New(rt, cat, tel)
	for _, opt := range opts {
		opt(srv)
	}
	hs := httptest.NewServer(srv.DataHandler())
	t.Cleanup(hs.Close)
	return &countHarness{url: hs.URL, rt: rt, tel: tel, srv: srv}
}

type countResult struct {
	status int
	header http.Header
	body   string
	tokens int
}

func (h *countHarness) post(t *testing.T, path, key, body string, extra map[string]string) countResult {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.url+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("x-api-key", key)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post %s: %v", path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	res := countResult{status: resp.StatusCode, header: resp.Header, body: string(b), tokens: -1}
	var v struct {
		InputTokens *int `json:"input_tokens"`
	}
	if json.Unmarshal(b, &v) == nil && v.InputTokens != nil {
		res.tokens = *v.InputTokens
	}
	return res
}

func (h *countHarness) counter(t *testing.T, name string, match map[string]string) float64 {
	t.Helper()
	fams, err := h.tel.Registry().Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	var total float64
	for _, f := range fams {
		if f.GetName() != name {
			continue
		}
	metrics:
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			for k, v := range match {
				if labels[k] != v {
					continue metrics
				}
			}
			total += m.GetCounter().GetValue()
		}
	}
	return total
}

func countBody(model string) string {
	return `{"model":"` + model + `","system":[{"type":"text","text":"be brief","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"How many tokens is this sentence, roughly speaking?"}]}`
}

func expectedEstimate(t *testing.T, body string) int {
	t.Helper()
	ins, err := tokenest.New().InspectBody([]byte(body))
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	return ins.Capabilities.EstimatedInputTokens
}

func TestCountTokensPassesThroughToNativeAnthropicProvider(t *testing.T) {
	up := newCountUpstream(t, []string{"m"}, answerCount(4242))

	h := newCountHarness(t, `
version: 1
server:
  allow_anonymous: true
providers:
  anth:
    type: anthropic-compatible
    dialect: anthropic
    base_url: `+up.URL+`
    keys: ["k"]
    passthrough: ["m"]
  dual:
    type: vllm
    dialects: [openai, anthropic]
    base_url: `+up.URL+`
    keys: ["k"]
    passthrough: ["m"]
`, nil)

	body := countBody("anth/m")
	res := h.post(t, countTokensPath, "", body, map[string]string{"anthropic-version": "2023-06-01", "anthropic-beta": "token-counting-2024-11-01"})
	if res.status != http.StatusOK || res.tokens != 4242 {
		t.Fatalf("expected the upstream count relayed, got %d %s", res.status, res.body)
	}
	if got := res.header.Get("X-Marv-Token-Count"); got != "upstream" {
		t.Fatalf("expected X-Marv-Token-Count: upstream, got %q", got)
	}
	if got := res.header.Get("X-Marv-Model"); got != "anth/m" {
		t.Fatalf("expected X-Marv-Model anth/m, got %q", got)
	}
	if got := res.header.Get("X-Request-Id"); got != "up-count-1" {
		t.Fatalf("expected safe upstream headers to be relayed, got %q", got)
	}
	posts := up.posts()
	if len(posts) != 1 {
		t.Fatalf("expected exactly one upstream call, got %+v", posts)
	}
	s := posts[0]
	if s.path != "/v1/messages/count_tokens" {
		t.Fatalf("expected the count_tokens route upstream, got %q", s.path)
	}
	// Anthropic-primary provider: x-api-key only, protocol headers forwarded.
	if s.xAPIKey != "k" || s.authz != "" || s.version != "2023-06-01" || s.beta != "token-counting-2024-11-01" {
		t.Fatalf("unexpected upstream headers %+v", s)
	}
	if want := strings.Replace(body, `"anth/m"`, `"m"`, 1); s.body != want {
		t.Fatalf("body must be passed through with only the model rewritten:\n got %s\nwant %s", s.body, want)
	}

	// OpenAI-primary provider serving Anthropic natively: both auth headers, version defaulted.
	if res := h.post(t, countTokensPath, "", countBody("dual/m"), nil); res.status != http.StatusOK || res.tokens != 4242 {
		t.Fatalf("expected upstream count from the dual-dialect provider, got %d %s", res.status, res.body)
	}
	posts = up.posts()
	if s := posts[len(posts)-1]; s.path != countTokensPath || s.xAPIKey != "k" || s.authz != "Bearer k" || s.version != "2023-06-01" {
		t.Fatalf("unexpected upstream request for dual-dialect provider %+v", s)
	}

	// Count requests stay out of inference metrics and the decision ring buffer.
	if n := h.counter(t, "marv_requests_total", nil); n != 0 {
		t.Fatalf("count requests must not be counted in marv_requests_total, got %v", n)
	}
	if recs := h.tel.RingBuffer().Recent(10); len(recs) != 0 {
		t.Fatalf("count requests must not be recorded as routing decisions, got %d", len(recs))
	}
	if n := h.counter(t, "marv_count_tokens_total", map[string]string{"source": "upstream", "reason": "ok"}); n != 2 {
		t.Fatalf("expected 2 upstream count_tokens, got %v", n)
	}
}

func TestCountTokensFallsBackToEstimate(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusNotFound)
	var delay atomic.Int64
	up := newCountUpstream(t, []string{"m"}, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if d := time.Duration(delay.Load()); d > 0 {
			select {
			case <-time.After(d):
			case <-r.Context().Done():
			}
		}
		code := int(status.Load())
		if code == http.StatusOK {
			answerCount(7)(w, r, nil)
			return
		}
		http.Error(w, "nope", code)
	})

	h := newCountHarness(t, `
version: 1
server:
  allow_anonymous: true
  timeouts:
    ttft: 200ms
circuit_breakers:
  default:
    consecutive_errors: 2
    cooldown: 30s
providers:
  single:
    type: openai
    dialect: openai
    base_url: `+up.URL+`
    keys: ["k"]
    passthrough: ["m"]
  dual:
    type: openai
    dialects: [openai, anthropic]
    base_url: `+up.URL+`
    keys: ["k"]
    passthrough: ["m"]
`, nil)

	// A provider that does not speak Anthropic: estimate, and nothing is sent upstream.
	body := countBody("single/m")
	want := expectedEstimate(t, body)
	if want <= 0 {
		t.Fatalf("test body should have a positive estimate, got %d", want)
	}
	res := h.post(t, countTokensPath, "", body, nil)
	if res.status != http.StatusOK || res.tokens != want || res.header.Get("X-Marv-Token-Count") != "estimated" {
		t.Fatalf("expected an estimated count of %d, got %d %q %s", want, res.status, res.header.Get("X-Marv-Token-Count"), res.body)
	}
	if posts := up.posts(); len(posts) != 0 {
		t.Fatalf("a provider that does not speak anthropic must not be called, got %+v", posts)
	}

	// Routing already prunes such providers; the candidate picker skips them on its own too.
	single := h.rt.Snapshot().Cfg.Providers["single"]
	if cand, err := h.srv.pickCountTokensCandidate(context.Background(), router.Request{SkipClassifier: true}, &router.Decision{
		Plan: []router.PlanStep{{Target: &router.ResolvedTarget{CanonicalID: "single/m", ProviderID: "single", UpstreamModel: "m", ProviderCfg: single}}},
	}); err != nil || cand != nil {
		t.Fatalf("a provider that does not speak anthropic must not be picked, got cand=%v err=%v", cand, err)
	}

	// The upstream lacks the route (404/405), fails (5xx) or is too slow: estimate.
	body = countBody("dual/m")
	want = expectedEstimate(t, body)
	for _, tc := range []struct {
		name   string
		status int
		delay  time.Duration
	}{
		{"404", http.StatusNotFound, 0},
		{"405", http.StatusMethodNotAllowed, 0},
		{"503", http.StatusServiceUnavailable, 0},
		{"503 again", http.StatusServiceUnavailable, 0},
		{"503 third", http.StatusServiceUnavailable, 0},
		{"timeout", http.StatusOK, time.Second},
	} {
		status.Store(int32(tc.status))
		delay.Store(int64(tc.delay))
		before := len(up.posts())
		res := h.post(t, countTokensPath, "", body, nil)
		if res.status != http.StatusOK || res.tokens != want || res.header.Get("X-Marv-Token-Count") != "estimated" {
			t.Fatalf("%s: expected estimated count %d, got %d %q %s", tc.name, want, res.status, res.header.Get("X-Marv-Token-Count"), res.body)
		}
		if after := len(up.posts()); after != before+1 {
			t.Fatalf("%s: expected one upstream attempt, got %d", tc.name, after-before)
		}
	}
	delay.Store(0)

	// None of that is a declared-dialect warning, and none of it feeds the breaker:
	// three 503s with consecutive_errors: 2 leave the model available.
	if n := h.counter(t, "marv_declared_dialect_unsupported_total", nil); n != 0 {
		t.Fatalf("count_tokens 404s must not count as declared_dialect_unsupported, got %v", n)
	}
	snap := h.rt.Snapshot()
	if ok, reason := h.rt.Breaker().Allow("dual/m", "dual", snap.Cfg.Providers["dual"]); !ok {
		t.Fatalf("count_tokens failures must not open the circuit breaker: %s", reason)
	}

	// An upstream that rejects the request itself is relayed, not papered over.
	status.Store(http.StatusBadRequest)
	if res := h.post(t, countTokensPath, "", body, nil); res.status != http.StatusBadRequest || res.header.Get("X-Marv-Token-Count") != "upstream" {
		t.Fatalf("expected the upstream 400 relayed, got %d %s", res.status, res.body)
	}

	// Once the route exists the upstream answer wins again.
	status.Store(http.StatusOK)
	if res := h.post(t, countTokensPath, "", body, nil); res.tokens != 7 || res.header.Get("X-Marv-Token-Count") != "upstream" {
		t.Fatalf("expected the upstream count, got %d %s", res.status, res.body)
	}
}

func TestCountTokensLocalOnlyNeverReachesNonLocalProvider(t *testing.T) {
	cloud := newCountUpstream(t, []string{"m"}, answerCount(1))
	local := newCountUpstream(t, []string{"m"}, answerCount(2))

	h := newCountHarness(t, `
version: 1
server:
  admin_key: a
providers:
  cloud:
    type: anthropic-compatible
    dialect: anthropic
    local: false
    base_url: `+cloud.URL+`
    keys: ["k"]
    passthrough: ["m"]
  loc:
    type: llamacpp
    local: true
    dialects: [openai, anthropic]
    base_url: `+local.URL+`
    passthrough: ["m"]
virtual_keys:
  open:
    name: Open
    key: vk-open
  private:
    name: Private
    key: vk-private
    force_local_only: true
virtual_providers:
  virtual:
    models:
      cloudy:
        type: simple
        route:
          target: cloud/m
          local_fallback: loc/m
`, nil)

	// Without :local-only the cloud primary answers.
	if res := h.post(t, countTokensPath, "vk-open", countBody("virtual/cloudy"), nil); res.tokens != 1 {
		t.Fatalf("expected the cloud count without local-only, got %d %s", res.status, res.body)
	}
	cloudBefore := len(cloud.posts())

	// :local-only (suffix or forced by the key) is served by the local fallback only.
	if res := h.post(t, countTokensPath, "vk-open", countBody("virtual/cloudy:local-only"), nil); res.status != http.StatusOK || res.tokens != 2 || res.header.Get("X-Marv-Local-Only") != "true" {
		t.Fatalf("expected the local count for :local-only, got %d %s", res.status, res.body)
	}
	if res := h.post(t, countTokensPath, "vk-private", countBody("virtual/cloudy"), nil); res.status != http.StatusOK || res.tokens != 2 {
		t.Fatalf("expected the local count for force_local_only, got %d %s", res.status, res.body)
	}
	// A non-local model under :local-only is refused, as on /v1/messages.
	if res := h.post(t, countTokensPath, "vk-open", countBody("cloud/m:local-only"), nil); res.status != http.StatusForbidden {
		t.Fatalf("expected 403 for a non-local model under :local-only, got %d %s", res.status, res.body)
	}
	if n := len(cloud.posts()); n != cloudBefore {
		t.Fatalf("a :local-only count request reached the non-local provider (%d calls)", n-cloudBefore)
	}

	// Defense in depth: even if a plan carried a non-local target, the pre-egress guard
	// refuses it before any dial.
	snap := h.rt.Snapshot()
	dec := &router.Decision{
		LocalOnly: true,
		Plan: []router.PlanStep{{Target: &router.ResolvedTarget{
			CanonicalID: "cloud/m", ProviderID: "cloud", UpstreamModel: "m",
			Local: false, ProviderCfg: snap.Cfg.Providers["cloud"],
		}}},
	}
	cand, err := h.srv.pickCountTokensCandidate(context.Background(), router.Request{SkipClassifier: true}, dec)
	if err == nil || cand != nil {
		t.Fatalf("pre-egress guard must refuse a non-local candidate under local-only, got cand=%v err=%v", cand, err)
	}
}

func TestCountTokensHonoursVirtualKeyAllowList(t *testing.T) {
	up := newCountUpstream(t, []string{"m"}, answerCount(9))
	h := newCountHarness(t, `
version: 1
server:
  admin_key: a
providers:
  anth:
    type: anthropic-compatible
    dialect: anthropic
    base_url: `+up.URL+`
    keys: ["k"]
    passthrough: ["m", "other"]
virtual_keys:
  narrow:
    name: Narrow
    key: vk-narrow
    allowed_models: ["anth/m"]
`, nil)

	if res := h.post(t, countTokensPath, "wrong-key", countBody("anth/m"), nil); res.status != http.StatusUnauthorized {
		t.Fatalf("expected 401 for an unknown virtual key, got %d", res.status)
	}
	if res := h.post(t, countTokensPath, "vk-narrow", countBody("anth/other"), nil); res.status != http.StatusForbidden {
		t.Fatalf("expected 403 for a model outside allowed_models, got %d %s", res.status, res.body)
	}
	if n := len(up.posts()); n != 0 {
		t.Fatalf("refused count requests must not reach the upstream, got %d", n)
	}
	if res := h.post(t, countTokensPath, "vk-narrow", countBody("anth/m"), nil); res.status != http.StatusOK || res.tokens != 9 {
		t.Fatalf("expected the allowed model counted upstream, got %d %s", res.status, res.body)
	}
}

type countingClassifier struct {
	calls atomic.Int32
	class string
}

func (c *countingClassifier) Classify(context.Context, router.ResolvedTarget, bool, string, []config.ClassConfig) (string, error) {
	c.calls.Add(1)
	return c.class, nil
}

func TestCountTokensNeverInvokesClassifierOrPinsSession(t *testing.T) {
	up := newCountUpstream(t, []string{"small", "big", "fallback", "clf"}, answerCount(11))
	clf := &countingClassifier{class: "big"}

	h := newCountHarness(t, `
version: 1
server:
  allow_anonymous: true
sessions:
  enabled: true
providers:
  anth:
    type: anthropic-compatible
    dialect: anthropic
    base_url: `+up.URL+`
    keys: ["k"]
    passthrough: ["small", "big", "fallback", "clf"]
virtual_providers:
  virtual:
    models:
      smart:
        type: complex
        classifier:
          target: anth/clf
        catch_all:
          target: anth/fallback
        classes:
          - name: small
            signals: ["quick"]
            examples: ["hi"]
            route:
              target: anth/small
          - name: big
            signals: ["deep"]
            examples: ["design"]
            route:
              target: anth/big
`, clf)

	session := map[string]string{"X-Marv-Session-ID": "sess-1"}
	res := h.post(t, countTokensPath, "", countBody("virtual/smart"), session)
	if res.status != http.StatusOK || res.tokens != 11 {
		t.Fatalf("expected an upstream count for the complex virtual model, got %d %s", res.status, res.body)
	}
	if n := clf.calls.Load(); n != 0 {
		t.Fatalf("count_tokens must not invoke the classifier, got %d calls", n)
	}
	posts := up.posts()
	if len(posts) != 1 || !strings.Contains(posts[0].body, `"model":"fallback"`) {
		t.Fatalf("expected the complex model's catch_all to answer, got %+v", posts)
	}
	if !strings.Contains(res.header.Get("X-Marv-Route"), "catch_all=true") {
		t.Fatalf("expected the route header to show the catch_all, got %q", res.header.Get("X-Marv-Route"))
	}
	if n := h.rt.Sessions().Len(); n != 0 {
		t.Fatalf("count_tokens must not create a sticky-session pin, got %d", n)
	}

	// Control: the same request on /v1/messages does classify and pin, so the stub is wired.
	msg := `{"model":"virtual/smart","max_tokens":8,"messages":[{"role":"user","content":"design a kernel"}]}`
	if res := h.post(t, "/v1/messages", "", msg, session); res.status != http.StatusOK {
		t.Fatalf("expected /v1/messages to succeed, got %d %s", res.status, res.body)
	}
	if clf.calls.Load() != 1 || h.rt.Sessions().Len() != 1 {
		t.Fatalf("control: expected /v1/messages to classify once and pin, got calls=%d pins=%d", clf.calls.Load(), h.rt.Sessions().Len())
	}
}

// captureHandler is a slog.Handler that keeps every record at or above Warn.
type captureHandler struct {
	mu   sync.Mutex
	recs []capturedLog
}

type capturedLog struct {
	msg   string
	attrs map[string]string
}

func (c *captureHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }
func (c *captureHandler) WithAttrs([]slog.Attr) slog.Handler           { return c }
func (c *captureHandler) WithGroup(string) slog.Handler                { return c }
func (c *captureHandler) Handle(_ context.Context, r slog.Record) error {
	rec := capturedLog{msg: r.Message, attrs: map[string]string{}}
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs[a.Key] = a.Value.String()
		return true
	})
	c.mu.Lock()
	c.recs = append(c.recs, rec)
	c.mu.Unlock()
	return nil
}

func (c *captureHandler) withMessage(msg string) []capturedLog {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []capturedLog
	for _, r := range c.recs {
		if r.msg == msg {
			out = append(out, r)
		}
	}
	return out
}

func TestCountTokensWarnsOncePerProviderOnUpstreamCredentialFailure(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusNotFound)
	up := newCountUpstream(t, []string{"m"}, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		http.Error(w, "bad key", int(status.Load()))
	})
	logs := &captureHandler{}

	h := newCountHarness(t, `
version: 1
server:
  allow_anonymous: true
providers:
  p1:
    type: anthropic-compatible
    dialect: anthropic
    base_url: `+up.URL+`
    keys: ["k-secret-one"]
    passthrough: ["m"]
  p2:
    type: anthropic-compatible
    dialect: anthropic
    base_url: `+up.URL+`
    keys: ["k-secret-two"]
    passthrough: ["m"]
  p3:
    type: anthropic-compatible
    dialect: anthropic
    base_url: `+up.URL+`
    keys: ["k-secret-three"]
    passthrough: ["m"]
`, nil, func(s *Server) { s.logger = slog.New(logs) })

	want := expectedEstimate(t, countBody("p1/m"))
	post := func(model string) {
		t.Helper()
		res := h.post(t, countTokensPath, "", countBody(model), nil)
		if res.status != http.StatusOK || res.tokens != want || res.header.Get("X-Marv-Token-Count") != "estimated" {
			t.Fatalf("%s: expected the estimate %d, got %d %q %s", model, want, res.status, res.header.Get("X-Marv-Token-Count"), res.body)
		}
	}

	// A missing route is not a credential problem: no warning.
	post("p1/m")
	if n := len(logs.withMessage("count_tokens_upstream_auth_failed")); n != 0 {
		t.Fatalf("a 404 must not raise the credential warning, got %d", n)
	}

	// Repeated 401/402/403 still estimate, and warn once per provider: a later failure
	// with another credential status on an already-warned provider stays quiet.
	status.Store(http.StatusUnauthorized)
	for i := 0; i < 3; i++ {
		post("p1/m")
	}
	status.Store(http.StatusPaymentRequired)
	post("p2/m")
	post("p2/m")
	status.Store(http.StatusForbidden)
	post("p3/m")
	post("p1/m")

	warns := logs.withMessage("count_tokens_upstream_auth_failed")
	if len(warns) != 3 {
		t.Fatalf("expected one warning per provider (3), got %d: %+v", len(warns), warns)
	}
	host := strings.TrimPrefix(up.URL, "http://")
	got := map[string]string{}
	for _, w := range warns {
		got[w.attrs["provider"]] = w.attrs["status"]
		if w.attrs["upstream_host"] != host {
			t.Fatalf("warning should name the upstream host %q, got %+v", host, w.attrs)
		}
		for k, v := range w.attrs {
			if strings.Contains(v, "k-secret") || strings.Contains(v, "How many tokens") {
				t.Fatalf("warning must not carry the key or body, attr %s=%q", k, v)
			}
		}
	}
	if got["p1"] != "401" || got["p2"] != "402" || got["p3"] != "403" {
		t.Fatalf("expected warnings for p1 (401), p2 (402) and p3 (403), got %v", got)
	}
	if n := h.counter(t, "marv_count_tokens_total", map[string]string{"source": "estimated", "reason": "upstream_401"}); n != 3 {
		t.Fatalf("expected the upstream_401 metric label to count 3, got %v", n)
	}
}

func TestCountTokensTimeoutIsCapped(t *testing.T) {
	for _, tc := range []struct {
		ttft, want time.Duration
	}{
		{0, 5 * time.Second},                             // unset
		{-time.Second, 5 * time.Second},                  // nonsensical
		{30 * time.Second, 5 * time.Second},              // the default ttft is capped
		{5 * time.Second, 5 * time.Second},               // at the cap
		{200 * time.Millisecond, 200 * time.Millisecond}, // a shorter ttft wins
	} {
		if got := countTokensTimeout(tc.ttft); got != tc.want {
			t.Errorf("countTokensTimeout(%v) = %v, want %v", tc.ttft, got, tc.want)
		}
	}
}
