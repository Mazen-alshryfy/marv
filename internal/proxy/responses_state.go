package proxy

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/store"
	"github.com/mwpastore/marv/internal/tokenest"
)

// Responses API state (a stored response, a conversation) is held by the upstream under
// the account of the key that created it. marv remembers which target and key served
// each response and conversation it relays, so that a request continuing one is sent
// back there: with the same key on a provider that has several, and straight to that
// target when the request asks for a virtual model.
//
// The memory is bounded and lost on restart. A request whose state marv does not know
// (created elsewhere, forgotten, or named only by an item_reference), or whose target the
// requested virtual model is not configured to route to, is handled as before: it must name a concrete model, and the provider's keys are used in rotation.

// lookupResponsesState returns where the state a /v1/responses request continues is held,
// if marv knows. A previous response is the more specific reference, so it wins.
func (s *Server) lookupResponsesState(virtualKeyID string, ins tokenest.Inspection) (store.ResponseState, bool) {
	states := s.router.ResponseStates()
	if states == nil {
		return store.ResponseState{}, false
	}
	for _, ref := range []struct{ kind, id string }{
		{store.ResponseStateResponse, ins.Responses.PreviousResponseID},
		{store.ResponseStateConversation, ins.Responses.ConversationID},
	} {
		if ref.id == "" {
			continue
		}
		if st, ok := states.Get(store.ResponseStateKey{VirtualKeyID: virtualKeyID, Kind: ref.kind, ID: ref.id}); ok {
			return st, true
		}
	}
	return store.ResponseState{}, false
}

// responsesStateObserver picks out of a native Responses API answer what is needed to
// find its state again: the response ID, the conversation it belongs to, whether it was
// stored, and how large it is.
type responsesStateObserver struct {
	id           string
	conversation string
	notStored    bool
	failed       bool
	tokens       int
}

// responseStateFields is the part of a Responses API response object the observer reads.
type responseStateFields struct {
	ID           string          `json:"id"`
	Status       string          `json:"status"`
	Store        *bool           `json:"store"`
	Conversation json.RawMessage `json:"conversation"`
	Usage        *struct {
		TotalTokens int `json:"total_tokens"`
	} `json:"usage"`
}

func (o *responsesStateObserver) note(f responseStateFields) {
	if f.ID != "" {
		o.id = f.ID
	}
	if f.Store != nil {
		o.notStored = !*f.Store
	}
	if f.Status != "" {
		o.failed = f.Status == "failed" || f.Status == "cancelled"
	}
	// An object carrying the ID, or (as a request may spell it) the ID itself.
	var conv struct {
		ID string `json:"id"`
	}
	var convID string
	if len(f.Conversation) > 0 {
		if json.Unmarshal(f.Conversation, &convID) != nil && json.Unmarshal(f.Conversation, &conv) == nil {
			convID = conv.ID
		}
	}
	if convID = strings.TrimSpace(convID); convID != "" {
		o.conversation = convID
	}
	if f.Usage != nil && f.Usage.TotalTokens > 0 {
		o.tokens = f.Usage.TotalTokens
	}
}

// noteBody reads a non-streaming response body.
func (o *responsesStateObserver) noteBody(body []byte) {
	var f responseStateFields
	if json.Unmarshal(body, &f) == nil {
		o.note(f)
	}
}

// Lifecycle events that carry the whole response object. response.created has the ID
// before anything is generated; the terminal events add usage and the final status.
var responsesStateEventTypes = [][]byte{
	[]byte(`"response.created"`),
	[]byte(`"response.completed"`),
	[]byte(`"response.incomplete"`),
	[]byte(`"response.failed"`),
	[]byte(`"response.cancelled"`),
}

// noteLine reads one line of a streamed answer. Only the few lifecycle events are parsed.
func (o *responsesStateObserver) noteLine(line []byte) {
	if o == nil {
		return
	}
	lifecycle := false
	for _, typ := range responsesStateEventTypes {
		if bytes.Contains(line, typ) {
			lifecycle = true
			break
		}
	}
	if !lifecycle {
		return
	}
	trimmed := bytes.TrimSpace(line)
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return
	}
	var ev struct {
		Type     string              `json:"type"`
		Response responseStateFields `json:"response"`
	}
	if json.Unmarshal(bytes.TrimSpace(trimmed[len("data:"):]), &ev) != nil {
		return
	}
	switch ev.Type {
	case "response.failed", "response.cancelled":
		// The event decides, whatever status its response object carries.
		ev.Response.Status = strings.TrimPrefix(ev.Type, "response.")
		o.note(ev.Response)
	case "response.created", "response.completed", "response.incomplete":
		o.note(ev.Response)
	}
}

// rememberResponsesState records that cand, reached with upstreamKey, holds the state a
// served /v1/responses request created or continued:
//   - the response it returned, unless it was not stored or failed;
//   - the conversation it belongs to;
//   - the previous response the request named, which that key has now shown it can see.
func (s *Server) rememberResponsesState(virtualKeyID string, ins tokenest.Inspection, o *responsesStateObserver, cand router.ResolvedTarget, upstreamKey string) {
	states := s.router.ResponseStates()
	if states == nil || o == nil || o.failed {
		return
	}
	st := store.ResponseState{
		TargetID:       cand.CanonicalID,
		ProviderID:     cand.ProviderID,
		KeyFingerprint: catalog.KeyFingerprint(upstreamKey),
		Tokens:         o.tokens,
	}
	key := func(kind, id string) store.ResponseStateKey {
		return store.ResponseStateKey{VirtualKeyID: virtualKeyID, Kind: kind, ID: id}
	}
	if o.id != "" && !o.notStored {
		states.Set(key(store.ResponseStateResponse, o.id), st)
	}
	conversation := o.conversation
	if conversation == "" {
		conversation = ins.Responses.ConversationID
	}
	if conversation != "" {
		convState := st
		if convState.Tokens == 0 {
			// This turn reported no size: keep the last one known for the conversation.
			if known, ok := states.Get(key(store.ResponseStateConversation, conversation)); ok {
				convState.Tokens = known.Tokens
			}
		}
		states.Set(key(store.ResponseStateConversation, conversation), convState)
	}
	if prev := ins.Responses.PreviousResponseID; prev != "" {
		if _, known := states.Get(key(store.ResponseStateResponse, prev)); !known {
			// Its size is not this response's, and was never reported to marv.
			prevState := st
			prevState.Tokens = 0
			states.Set(key(store.ResponseStateResponse, prev), prevState)
		}
	}
}
