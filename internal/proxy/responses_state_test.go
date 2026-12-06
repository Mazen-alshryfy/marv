package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/store"
	"github.com/mwpastore/marv/internal/telemetry"
	"github.com/mwpastore/marv/internal/tokenest"
)

// stateUpstream is a Responses API server that, like OpenAI, keeps each response and
// conversation under the key that created it: any other key is told it does not exist.
type stateUpstream struct {
	name string
	srv  *httptest.Server

	mu     sync.Mutex
	owner  map[string]string // response or conversation ID -> key
	keys   []string          // key of every /v1/responses request, in order
	nextID int

	down    atomic.Bool  // answer 500
	limited atomic.Value // key answered with 429 ("" for none)
	tokens  atomic.Int64 // usage.total_tokens to report
}

func newStateUpstream(t *testing.T, name string) *stateUpstream {
	t.Helper()
	u := &stateUpstream{name: name, owner: map[string]string{}}
	u.limited.Store("")
	u.tokens.Store(5000)
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != responsesPath {
			if r.URL.Path == "/v1/models" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
				return
			}
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Input              string          `json:"input"`
			PreviousResponseID string          `json:"previous_response_id"`
			Conversation       json.RawMessage `json:"conversation"`
			Stream             bool            `json:"stream"`
			Store              *bool           `json:"store"`
		}
		_ = json.Unmarshal(raw, &req)
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")

		u.mu.Lock()
		u.keys = append(u.keys, key)
		conv := ""
		if len(req.Conversation) > 0 {
			var obj struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(req.Conversation, &conv) != nil && json.Unmarshal(req.Conversation, &obj) == nil {
				conv = obj.ID
			}
		}
		missing := ""
		for _, id := range []string{req.PreviousResponseID, conv} {
			if id != "" && u.owner[id] != key {
				missing = id
			}
		}
		stored := req.Store == nil || *req.Store
		u.nextID++
		id := fmt.Sprintf("resp_%s_%d", u.name, u.nextID)
		failed := req.Input == "fail"
		if missing == "" && stored && !failed && !u.down.Load() && u.limited.Load() != key {
			u.owner[id] = key
		}
		u.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case u.down.Load():
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"down"}}`))
			return
		case u.limited.Load() == key:
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
			return
		case missing != "":
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"error":{"message":"Previous response with id '%s' not found.","code":"previous_response_not_found"}}`, missing)
			return
		}
		convJSON := "null"
		if conv != "" {
			convJSON = fmt.Sprintf(`{"id":%q}`, conv)
		}
		status := "completed"
		if failed {
			status = "failed"
		}
		obj := func(status string, withUsage bool) string {
			usage := ""
			if withUsage {
				usage = fmt.Sprintf(`,"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":%d}`, u.tokens.Load())
			}
			return fmt.Sprintf(`{"id":%q,"object":"response","model":"m","status":%q,"store":%v,"conversation":%s,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"from-%s"}]}]%s}`,
				id, status, stored, convJSON, u.name, usage)
		}
		if !req.Stream {
			_, _ = w.Write([]byte(obj(status, true)))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":%s}\n\n", obj("in_progress", false))
		fmt.Fprintf(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"from-%s\"}\n\n", u.name)
		fmt.Fprintf(w, "event: response.%s\ndata: {\"type\":\"response.%s\",\"response\":%s}\n\n", status, status, obj(status, true))
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// own makes key the owner of id, as if it had been created outside marv.
func (u *stateUpstream) own(id, key string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.owner[id] = key
}

func (u *stateUpstream) keysSeen() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.keys...)
}

func (u *stateUpstream) hits() int { return len(u.keysSeen()) }

type stateHarness struct {
	t                  *testing.T
	multi, other, home *stateUpstream
	server             *Server
	tel                *telemetry.Collector
	url                string
}

// newStateHarness: `multi` has three keys, `other` one, `home` is local and keyless.
// virtual/auto prefers multi and falls back to other.
func newStateHarness(t *testing.T) *stateHarness {
	t.Helper()
	h := &stateHarness{t: t, multi: newStateUpstream(t, "multi"), other: newStateUpstream(t, "other"), home: newStateUpstream(t, "home")}
	cfg, err := config.Load([]byte(`
version: 2
providers:
  multi:
    endpoint:
      base_url: `+h.multi.srv.URL+`
    keys: ["k1", "k2", "k3"]
    passthrough: ["m", "m2"]
  other:
    endpoint:
      base_url: `+h.other.srv.URL+`
    keys: ["ko"]
    passthrough: ["m"]
  home:
    endpoint:
      base_url: `+h.home.srv.URL+`
    local: true
    passthrough: ["m"]
virtual_keys:
  a:
    name: A
    key: vk-a
  b:
    name: B
    key: vk-b
virtual_providers:
  virtual:
    models:
      auto:
        type: simple
        route:
          target: multi/m
          fallbacks:
            - target: other/m
              weight: 100
          local_fallback: home/m
      multi-only:
        type: simple
        route:
          target: multi/m
`), config.LoadOptions{})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cat, err := catalog.New(cfg, nil)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	cat.RefreshAll(context.Background())
	rt, err := router.New(cfg, cat, nil)
	if err != nil {
		t.Fatalf("router: %v", err)
	}
	h.tel = telemetry.New(cfg.Telemetry, nil)
	h.server = New(rt, cat, h.tel)
	srv := httptest.NewServer(h.server.DataHandler())
	t.Cleanup(srv.Close)
	h.url = srv.URL
	return h
}

type stateAnswer struct {
	status int
	model  string // X-Marv-Model
	id     string // response ID, from the body or the stream
	body   string
	header http.Header
}

func (h *stateHarness) post(virtualKey, body string) stateAnswer {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.url+responsesPath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+virtualKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	a := stateAnswer{status: resp.StatusCode, model: resp.Header.Get("X-Marv-Model"), body: string(b), header: resp.Header}
	if i := strings.Index(a.body, `"id":"resp_`); i >= 0 {
		rest := a.body[i+len(`"id":"`):]
		a.id = rest[:strings.IndexByte(rest, '"')]
	}
	return a
}

func (h *stateHarness) lastRecord() telemetry.DecisionRecord {
	h.t.Helper()
	recent := h.tel.RingBuffer().Recent(1)
	if len(recent) != 1 {
		h.t.Fatalf("expected a decision record, got %d", len(recent))
	}
	return recent[0]
}

func (h *stateHarness) state(virtualKeyID, kind, id string) (store.ResponseState, bool) {
	return h.server.router.ResponseStates().Get(store.ResponseStateKey{VirtualKeyID: virtualKeyID, Kind: kind, ID: id})
}

// A chain of turns on a provider with several keys stays on the key that created the
// first response; in rotation the second turn would already be told its state is missing.
func TestResponsesStateFollowUpsStayOnTheCreatingKey(t *testing.T) {
	h := newStateHarness(t)
	first := h.post("vk-a", `{"model":"multi/m","input":"hi"}`)
	if first.status != http.StatusOK || first.id == "" {
		t.Fatalf("first turn: %d %s", first.status, first.body)
	}
	if rec := h.lastRecord(); rec.StatePin != "" {
		t.Fatalf("a request that continues nothing is not pinned: %q", rec.StatePin)
	}
	prev := first.id
	for i := 0; i < 7; i++ {
		// Streaming and non-streaming turns alternate, and one names another model of
		// the same provider: the state belongs to the key, not the model.
		model := "multi/m"
		if i == 3 {
			model = "multi/m2"
		}
		a := h.post("vk-a", fmt.Sprintf(`{"model":%q,"input":"more","previous_response_id":%q,"stream":%v}`, model, prev, i%2 == 0))
		if a.status != http.StatusOK || a.id == "" {
			t.Fatalf("turn %d: %d %s", i, a.status, a.body)
		}
		if rec := h.lastRecord(); rec.StatePin != "key" || rec.Attempts != 1 {
			t.Fatalf("turn %d: state_pin=%q attempts=%d", i, rec.StatePin, rec.Attempts)
		}
		prev = a.id
	}
	keys := h.multi.keysSeen()
	for i, k := range keys {
		if k != keys[0] {
			t.Fatalf("request %d used key %q, the first used %q (all: %v)", i, k, keys[0], keys)
		}
	}
	// Requests that continue nothing still rotate.
	for i := 0; i < 3; i++ {
		h.post("vk-a", `{"model":"multi/m","input":"hi"}`)
	}
	distinct := map[string]bool{}
	for _, k := range h.multi.keysSeen()[len(keys):] {
		distinct[k] = true
	}
	if len(distinct) != 3 {
		t.Fatalf("stateless requests must still rotate keys, saw %v", distinct)
	}
}

// A follow-up on a virtual model goes straight to the target that holds its state, even
// when that is not the target the virtual model would pick.
func TestResponsesStateFollowUpOnVirtualModel(t *testing.T) {
	for _, stream := range []bool{false, true} {
		h := newStateHarness(t)
		h.multi.down.Store(true)
		first := h.post("vk-a", fmt.Sprintf(`{"model":"virtual/auto","input":"hi","stream":%v}`, stream))
		if first.status != http.StatusOK || first.model != "other/m" || first.id == "" {
			t.Fatalf("stream=%v first turn: %d model=%q %s", stream, first.status, first.model, first.body)
		}
		h.multi.down.Store(false)
		multiBefore := h.multi.hits()

		a := h.post("vk-a", fmt.Sprintf(`{"model":"virtual/auto","input":"more","previous_response_id":%q,"stream":%v}`, first.id, !stream))
		if a.status != http.StatusOK || a.model != "other/m" || !strings.Contains(a.body, "from-other") {
			t.Fatalf("stream=%v follow-up: %d model=%q %s", stream, a.status, a.model, a.body)
		}
		if h.multi.hits() != multiBefore {
			t.Fatalf("stream=%v: the follow-up was offered to the virtual model's primary", stream)
		}
		rec := h.lastRecord()
		if rec.StatePin != "target+key" || len(rec.VirtualPath) != 0 || rec.RouteModel != "virtual/auto" || rec.UpstreamModel != "m" {
			t.Fatalf("stream=%v record: state_pin=%q path=%v route=%q upstream=%q", stream, rec.StatePin, rec.VirtualPath, rec.RouteModel, rec.UpstreamModel)
		}
		// And the turn after that follows the chain too.
		if b := h.post("vk-a", fmt.Sprintf(`{"model":"virtual/auto","input":"more","previous_response_id":%q}`, a.id)); b.status != http.StatusOK || b.model != "other/m" {
			t.Fatalf("stream=%v third turn: %d model=%q", stream, b.status, b.model)
		}
	}
}

// What marv never saw created it cannot place: on a virtual model that is still a 400,
// and on a concrete model the request goes out as before and the upstream answers.
func TestResponsesStateUnknownIsHandledAsBefore(t *testing.T) {
	h := newStateHarness(t)
	for _, body := range []string{
		`{"model":"virtual/auto","input":"hi","previous_response_id":"resp_elsewhere"}`,
		`{"model":"virtual/auto","input":"hi","conversation":"conv_elsewhere"}`,
		`{"model":"virtual/auto","input":[{"type":"item_reference","id":"msg_1"}]}`,
	} {
		a := h.post("vk-a", body)
		if a.status != http.StatusBadRequest || !strings.Contains(a.body, "must name a concrete model") {
			t.Fatalf("%s: %d %s", body, a.status, a.body)
		}
	}
	if n := h.multi.hits() + h.other.hits(); n != 0 {
		t.Fatalf("a refused request reached an upstream (%d hits)", n)
	}
	a := h.post("vk-a", `{"model":"other/m","input":"hi","previous_response_id":"resp_elsewhere"}`)
	if a.status != http.StatusBadRequest || !strings.Contains(a.body, "previous_response_not_found") {
		t.Fatalf("concrete model: expected the upstream's own answer, got %d %s", a.status, a.body)
	}
	if rec := h.lastRecord(); rec.StatePin != "" {
		t.Fatalf("unknown state is not pinned: %q", rec.StatePin)
	}
	// A failed request teaches nothing about the response it named.
	if _, ok := h.state("a", store.ResponseStateResponse, "resp_elsewhere"); ok {
		t.Fatalf("a refused follow-up was remembered")
	}

	// One that works does: the response it named is now known to be held there, with
	// no size (the upstream never reported one to marv), and a virtual model follows it.
	h.other.own("resp_external", "ko")
	h.other.tokens.Store(900)
	if a := h.post("vk-a", `{"model":"other/m","input":"hi","previous_response_id":"resp_external"}`); a.status != http.StatusOK {
		t.Fatalf("follow-up to a response created outside marv: %d %s", a.status, a.body)
	}
	st, ok := h.state("a", store.ResponseStateResponse, "resp_external")
	if !ok || st.TargetID != "other/m" || st.Tokens != 0 {
		t.Fatalf("learned state = %+v (known=%v)", st, ok)
	}
	if a := h.post("vk-a", `{"model":"virtual/auto","input":"hi","previous_response_id":"resp_external"}`); a.status != http.StatusOK || a.model != "other/m" {
		t.Fatalf("virtual model after learning: %d model=%q %s", a.status, a.model, a.body)
	}
}

// One virtual key's state never steers another's requests.
func TestResponsesStateIsScopedByVirtualKey(t *testing.T) {
	h := newStateHarness(t)
	first := h.post("vk-a", `{"model":"virtual/auto","input":"hi"}`)
	if first.status != http.StatusOK {
		t.Fatalf("first turn: %d %s", first.status, first.body)
	}
	follow := fmt.Sprintf(`{"model":"virtual/auto","input":"more","previous_response_id":%q}`, first.id)
	if a := h.post("vk-b", follow); a.status != http.StatusBadRequest || !strings.Contains(a.body, "must name a concrete model") {
		t.Fatalf("another virtual key was routed by this key's state: %d %s", a.status, a.body)
	}
	if a := h.post("vk-a", follow); a.status != http.StatusOK {
		t.Fatalf("the owning key's follow-up: %d %s", a.status, a.body)
	}
}

// The state can be served from nowhere else: when its target is down the client gets the
// failure, not another target's answer; and a local-only request is never sent to a
// non-local target because its state is there.
func TestResponsesStateTargetUnavailable(t *testing.T) {
	h := newStateHarness(t)
	h.multi.down.Store(true)
	first := h.post("vk-a", `{"model":"virtual/auto","input":"hi"}`)
	if first.model != "other/m" {
		t.Fatalf("first turn: %d model=%q", first.status, first.model)
	}
	h.multi.down.Store(false)
	follow := fmt.Sprintf(`"input":"more","previous_response_id":%q}`, first.id)

	h.other.down.Store(true)
	multiBefore := h.multi.hits()
	a := h.post("vk-a", `{"model":"virtual/auto",`+follow)
	if a.status < 500 || a.model != "" {
		t.Fatalf("target down: expected an upstream failure, got %d model=%q %s", a.status, a.model, a.body)
	}
	if h.multi.hits() != multiBefore {
		t.Fatalf("a stateful follow-up fell back to a target that does not hold its state")
	}
	h.other.down.Store(false)

	otherBefore, homeBefore := h.other.hits(), h.home.hits()
	a = h.post("vk-a", `{"model":"virtual/auto:local-only",`+follow)
	if a.status != http.StatusForbidden || !strings.Contains(a.body, "non-local target") || strings.Contains(a.body, "other") {
		t.Fatalf("local-only: expected a 403 that does not name the target, got %d %s", a.status, a.body)
	}
	if rec := h.lastRecord(); rec.StatusCode != http.StatusForbidden {
		t.Fatalf("local-only record: %+v", rec.StatusCode)
	}
	if h.other.hits() != otherBefore || h.home.hits() != homeBefore {
		t.Fatalf("a refused local-only follow-up reached an upstream")
	}
}

// State never widens what a requested model can reach, and a switch to a virtual model
// that does not route to the state's target is not quietly sent back to the old one.
func TestResponsesStateDoesNotLeaveTheVirtualModel(t *testing.T) {
	h := newStateHarness(t)
	h.multi.down.Store(true)
	first := h.post("vk-a", `{"model":"virtual/auto","input":"hi"}`)
	if first.model != "other/m" {
		t.Fatalf("first turn: %d model=%q", first.status, first.model)
	}
	h.multi.down.Store(false)
	multiBefore, otherBefore := h.multi.hits(), h.other.hits()

	// virtual/multi-only routes only to multi/m; the state is on other/m.
	a := h.post("vk-a", fmt.Sprintf(`{"model":"virtual/multi-only","input":"more","previous_response_id":%q}`, first.id))
	if a.status != http.StatusBadRequest || !strings.Contains(a.body, "must name a concrete model") || strings.Contains(a.body, "other") {
		t.Fatalf("expected the 400 for state the virtual model cannot reach, got %d %s", a.status, a.body)
	}
	if h.multi.hits() != multiBefore || h.other.hits() != otherBefore {
		t.Fatalf("the refused request reached an upstream")
	}
	if rec := h.lastRecord(); rec.StatePin != "" {
		t.Fatalf("record state_pin = %q", rec.StatePin)
	}
	// The virtual model that does route there still follows the state.
	if b := h.post("vk-a", fmt.Sprintf(`{"model":"virtual/auto","input":"more","previous_response_id":%q}`, first.id)); b.status != http.StatusOK || b.model != "other/m" {
		t.Fatalf("virtual/auto: %d model=%q", b.status, b.model)
	}
}

// The pinned key is the only one that can see the state, so it is used even while it is
// rate limited, and no other key is tried: the client gets the upstream's 429.
func TestResponsesStatePinnedKeyIsNotRotatedAway(t *testing.T) {
	h := newStateHarness(t)
	first := h.post("vk-a", `{"model":"multi/m","input":"hi"}`)
	creator := h.multi.keysSeen()[0]
	h.multi.limited.Store(creator)

	for i := 0; i < 2; i++ {
		before := h.multi.hits()
		a := h.post("vk-a", fmt.Sprintf(`{"model":"multi/m","input":"more","previous_response_id":%q}`, first.id))
		if a.status != http.StatusTooManyRequests {
			t.Fatalf("try %d: expected the upstream 429, got %d %s", i, a.status, a.body)
		}
		seen := h.multi.keysSeen()[before:]
		if len(seen) != 1 || seen[0] != creator {
			t.Fatalf("try %d: keys used = %v, want only the creating key %q", i, seen, creator)
		}
	}
	h.multi.limited.Store("")
	if a := h.post("vk-a", fmt.Sprintf(`{"model":"multi/m","input":"more","previous_response_id":%q}`, first.id)); a.status != http.StatusOK {
		t.Fatalf("after the limit lifted: %d %s", a.status, a.body)
	}
}

// A response that was not stored, or that failed, cannot be continued and is not remembered.
func TestResponsesStateNotRememberedWhenUnusable(t *testing.T) {
	h := newStateHarness(t)
	for _, body := range []string{
		`{"model":"other/m","input":"hi","store":false}`,
		`{"model":"other/m","input":"hi","store":false,"stream":true}`,
		`{"model":"other/m","input":"fail","stream":true}`,
	} {
		a := h.post("vk-a", body)
		if a.id == "" {
			t.Fatalf("%s: no response ID in %d %s", body, a.status, a.body)
		}
		if _, ok := h.state("a", store.ResponseStateResponse, a.id); ok {
			t.Errorf("%s: response %s was remembered", body, a.id)
		}
	}
	if n := h.server.router.ResponseStates().Len(); n != 0 {
		t.Fatalf("store has %d entries, want none", n)
	}
}

// A conversation created outside marv is learned from the first request that works, in
// either spelling, and stays on that key afterwards.
func TestResponsesStateConversationIsLearned(t *testing.T) {
	h := newStateHarness(t)
	h.multi.own("conv_1", "k2")
	served := 0
	for i := 0; i < 3 && served == 0; i++ { // rotation reaches k2 within three tries
		if a := h.post("vk-a", `{"model":"multi/m","input":"hi","conversation":"conv_1"}`); a.status == http.StatusOK {
			served++
		}
	}
	if served == 0 {
		t.Fatalf("no key served the conversation: %v", h.multi.keysSeen())
	}
	st, ok := h.state("a", store.ResponseStateConversation, "conv_1")
	if !ok || st.TargetID != "multi/m" || st.KeyFingerprint != catalog.KeyFingerprint("k2") || st.Tokens != 5000 {
		t.Fatalf("conversation state = %+v (known=%v)", st, ok)
	}
	before := h.multi.hits()
	for i := 0; i < 5; i++ {
		body := `{"model":"multi/m","input":"more","conversation":{"id":"conv_1"},"stream":true}`
		if i%2 == 1 {
			body = `{"model":"virtual/auto","input":"more","conversation":"conv_1"}`
		}
		if a := h.post("vk-a", body); a.status != http.StatusOK || a.model != "multi/m" {
			t.Fatalf("turn %d: %d model=%q %s", i, a.status, a.model, a.body)
		}
	}
	for _, k := range h.multi.keysSeen()[before:] {
		if k != "k2" {
			t.Fatalf("a conversation turn used key %q, want k2", k)
		}
	}
}

// The size the upstream reported for the state replaces the assumed history size when
// scaling the first-token deadline.
func TestResponsesStateSizeScalesFirstTokenDeadline(t *testing.T) {
	h := newStateHarness(t)
	h.other.tokens.Store(42_000)
	for _, stream := range []bool{false, true} {
		a := h.post("vk-a", fmt.Sprintf(`{"model":"other/m","input":"hi","stream":%v}`, stream))
		st, ok := h.state("a", store.ResponseStateResponse, a.id)
		if !ok || st.Tokens != 42_000 || st.TargetID != "other/m" || st.ProviderID != "other" || st.KeyFingerprint != catalog.KeyFingerprint("ko") {
			t.Fatalf("stream=%v: state = %+v (known=%v)", stream, st, ok)
		}
	}

	window := 1_000_000
	h.server.catalog.SetModelHealthForTest("other/m", catalog.StatusHealthy, &config.Capabilities{MaxInputTokens: &window})
	ins := tokenest.Inspection{}
	ins.Capabilities.EstimatedInputTokens = 100
	ins.Responses.Stateful = true
	if got := h.server.statefulTTFTTokens(ins, "other/m", nil); got != statefulTTFTAssumedTokensCap {
		t.Fatalf("unknown state: got %d, want the assumed cap", got)
	}
	if got := h.server.statefulTTFTTokens(ins, "other/m", &store.ResponseState{Tokens: 42_000}); got != 42_100 {
		t.Fatalf("known state: got %d, want its size plus the visible estimate (42100)", got)
	}
	if got := h.server.statefulTTFTTokens(ins, "other/m", &store.ResponseState{}); got != statefulTTFTAssumedTokensCap {
		t.Fatalf("state of unknown size: got %d, want the assumed cap", got)
	}
}

// The observer reads only lifecycle events, and a failed or cancelled response is never
// remembered whatever path it arrives by.
func TestResponsesStateObserver(t *testing.T) {
	o := &responsesStateObserver{}
	for _, line := range []string{
		"event: response.created\n",
		`data: {"type":"response.output_text.delta","delta":"\"response.created\" {\"id\":\"resp_fake\"}"}` + "\n",
		`data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress","store":true,"conversation":null}}` + "\n",
		`data: {"type":"response.output_item.done","item":{"id":"msg_1","status":"completed"}}` + "\n",
		`data:{"type":"response.completed","response":{"id":"resp_1","status":"completed","store":true,"conversation":{"id":"conv_9"},"usage":{"total_tokens":77}}}` + "\r\n",
		"data: not json \"response.completed\"\n",
	} {
		o.noteLine([]byte(line))
	}
	if *o != (responsesStateObserver{id: "resp_1", conversation: "conv_9", tokens: 77}) {
		t.Fatalf("observer = %+v", *o)
	}
	// The conversation may come back as the bare ID.
	str := &responsesStateObserver{}
	str.noteBody([]byte(`{"id":"resp_2","status":"completed","conversation":" conv_s "}`))
	if str.conversation != "conv_s" {
		t.Fatalf("string-form conversation = %q", str.conversation)
	}
	var nilObserver *responsesStateObserver
	nilObserver.noteLine([]byte(`data: {"type":"response.created","response":{"id":"x"}}`))

	h := newStateHarness(t)
	cand := router.ResolvedTarget{CanonicalID: "other/m", ProviderID: "other"}
	for _, body := range []string{
		`{"id":"resp_f","status":"failed","store":true}`,
		`{"id":"resp_c","status":"cancelled","store":true}`,
	} {
		obs := &responsesStateObserver{}
		obs.noteBody([]byte(body))
		h.server.rememberResponsesState("a", tokenest.Inspection{}, obs, cand, "ko")
	}
	failedStream := &responsesStateObserver{}
	failedStream.noteLine([]byte(`data: {"type":"response.created","response":{"id":"resp_s","status":"in_progress","store":true}}`))
	failedStream.noteLine([]byte(`data: {"type":"response.failed","response":{"id":"resp_s"}}`))
	h.server.rememberResponsesState("a", tokenest.Inspection{}, failedStream, cand, "ko")
	// A cancelled stream: the event decides even though its response object says nothing.
	cancelled := &responsesStateObserver{}
	cancelled.noteLine([]byte(`data: {"type":"response.created","response":{"id":"resp_x","status":"in_progress","store":true}}`))
	cancelled.noteLine([]byte(`data: {"type":"response.cancelled","response":{"id":"resp_x"}}`))
	if !cancelled.failed {
		t.Fatalf("response.cancelled was not seen: %+v", *cancelled)
	}
	h.server.rememberResponsesState("a", tokenest.Inspection{}, cancelled, cand, "ko")
	if n := h.server.router.ResponseStates().Len(); n != 0 {
		t.Fatalf("%d failed or cancelled responses were remembered", n)
	}
	ok := &responsesStateObserver{}
	ok.noteBody([]byte(`{"id":"resp_ok","status":"completed","store":true}`))
	h.server.rememberResponsesState("a", tokenest.Inspection{}, ok, cand, "ko")
	if _, known := h.state("a", store.ResponseStateResponse, "resp_ok"); !known {
		t.Fatalf("a completed response was not remembered")
	}

	// A turn that reports no usage keeps the size last known for its conversation.
	for _, body := range []string{
		`{"id":"resp_c1","status":"completed","conversation":{"id":"conv_k"},"usage":{"total_tokens":640}}`,
		`{"id":"resp_c2","status":"completed","conversation":{"id":"conv_k"}}`,
	} {
		obs := &responsesStateObserver{}
		obs.noteBody([]byte(body))
		h.server.rememberResponsesState("a", tokenest.Inspection{}, obs, cand, "ko")
	}
	if st, _ := h.state("a", store.ResponseStateConversation, "conv_k"); st.Tokens != 640 {
		t.Fatalf("conversation size after a turn without usage = %d, want 640", st.Tokens)
	}
	if st, _ := h.state("a", store.ResponseStateResponse, "resp_c2"); st.Tokens != 0 {
		t.Fatalf("a response that reported no size has size %d", st.Tokens)
	}
}

// pinnedCounts reads marv_response_state_pinned_requests_total by state_pin.
func (h *stateHarness) pinnedCounts() map[string]float64 {
	h.t.Helper()
	mfs, err := h.tel.Registry().Gather()
	if err != nil {
		h.t.Fatalf("gather: %v", err)
	}
	out := map[string]float64{}
	for _, mf := range mfs {
		if mf.GetName() != "marv_response_state_pinned_requests_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "state_pin" {
					out[lp.GetValue()] = m.GetCounter().GetValue()
				}
			}
		}
	}
	return out
}

// The pinned-requests counter follows real requests: one count per request steered by
// state, under the same label as its decision record, including a request that was
// refused or blocked before any upstream was tried; and nothing for an unpinned request.
func TestResponsesStatePinnedRequestsCounter(t *testing.T) {
	h := newStateHarness(t)
	want := map[string]float64{}
	check := func(step string) {
		t.Helper()
		got := h.pinnedCounts()
		if len(got) != len(want) {
			t.Fatalf("%s: counter = %v, want %v", step, got, want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Fatalf("%s: counter = %v, want %v", step, got, want)
			}
		}
	}

	// First turns create state; nothing steers them.
	onMulti := h.post("vk-a", `{"model":"multi/m","input":"hi"}`)
	h.multi.down.Store(true)
	onOther := h.post("vk-a", `{"model":"virtual/auto","input":"hi"}`)
	h.multi.down.Store(false)
	if onMulti.status != http.StatusOK || onOther.model != "other/m" {
		t.Fatalf("first turns: %d, %d model=%q", onMulti.status, onOther.status, onOther.model)
	}
	check("first turns")

	// A follow-up on the concrete model is sent with the key that created the state.
	if a := h.post("vk-a", fmt.Sprintf(`{"model":"multi/m","input":"more","previous_response_id":%q}`, onMulti.id)); a.status != http.StatusOK {
		t.Fatalf("key-pinned follow-up: %d %s", a.status, a.body)
	}
	if pin := h.lastRecord().StatePin; pin != telemetry.StatePinKey {
		t.Fatalf("key-pinned follow-up: state_pin = %q", pin)
	}
	want[telemetry.StatePinKey]++
	check("key-pinned follow-up")

	// A follow-up through the virtual model goes to the target holding the state.
	follow := fmt.Sprintf(`"input":"more","previous_response_id":%q}`, onOther.id)
	if a := h.post("vk-a", `{"model":"virtual/auto",`+follow); a.status != http.StatusOK || a.model != "other/m" {
		t.Fatalf("target-pinned follow-up: %d model=%q", a.status, a.model)
	}
	viaVM := h.lastRecord().StatePin
	if viaVM != telemetry.StatePinTarget && viaVM != telemetry.StatePinTargetKey {
		t.Fatalf("target-pinned follow-up: state_pin = %q", viaVM)
	}
	want[viaVM]++
	check("target-pinned follow-up")

	// Refused by routing (local-only, and the state is on a non-local target): still
	// steered by the state, and counted.
	if a := h.post("vk-a", `{"model":"virtual/auto:local-only",`+follow); a.status != http.StatusForbidden {
		t.Fatalf("local-only follow-up: %d %s", a.status, a.body)
	}
	if pin := h.lastRecord().StatePin; pin != telemetry.StatePinTarget {
		t.Fatalf("refused follow-up: state_pin = %q, want target", pin)
	}
	want[telemetry.StatePinTarget]++
	check("refused follow-up")

	// Blocked by the circuit breaker before any upstream is tried: fail the target until
	// its breaker opens, then the next follow-up reaches no upstream and is still counted.
	h.other.down.Store(true)
	blocked := false
	for i := 0; i < 20 && !blocked; i++ {
		before := h.other.hits()
		a := h.post("vk-a", `{"model":"virtual/auto",`+follow)
		if a.status < 500 {
			t.Fatalf("follow-up with the target down: %d %s", a.status, a.body)
		}
		pin := h.lastRecord().StatePin
		if pin == "" {
			t.Fatalf("attempt %d: a follow-up with the target down lost its state_pin", i)
		}
		want[pin]++
		blocked = h.other.hits() == before
		if blocked && pin != telemetry.StatePinTarget {
			t.Fatalf("breaker-blocked follow-up: state_pin = %q, want target (no key was chosen)", pin)
		}
	}
	if !blocked {
		t.Fatalf("the target's circuit breaker never opened")
	}
	check("breaker-blocked follow-up")

	// A request that names no state is never counted.
	h.other.down.Store(false)
	h.post("vk-a", `{"model":"multi/m","input":"fresh"}`)
	check("unpinned request")
}
