package dialect

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// chatToResponsesStream translates a Chat Completions SSE stream into Responses API
// events. Nothing is emitted until the model shows signs of life (a text, refusal,
// reasoning or tool-call delta, or the finish): the opening `response.created` and
// `response.in_progress` events say nothing about whether generation started, so
// sending them early would commit the response before a stalled model could be
// abandoned for another candidate.
type chatToResponsesStream struct {
	t             *ResponsesTranslation
	responseModel string

	respID    string
	createdAt int64
	model     string
	seq       int

	started     bool
	finished    bool
	sawTerminal bool // [DONE] or a finish_reason arrived
	lastEmit    time.Time

	output []*responsesStreamItem // in output_index order
	msg    *responsesStreamItem   // open message item, if any
	tools  map[int]*responsesStreamItem

	finishReason string
	usage        *chatUsage
}

// responsesStreamItem is one output item being streamed: a message with a single
// text or refusal part, or a function call.
type responsesStreamItem struct {
	index   int
	id      string
	kind    string // "output_text", "refusal" or "function_call"
	text    strings.Builder
	callID  string
	name    string
	started bool // output_item.added has been sent (function calls wait for a name)
	// status is "in_progress" until the item is closed, then "completed", or
	// "incomplete" for the item generation stopped in.
	status string
}

func (it *responsesStreamItem) closed() bool { return it.status != "in_progress" }

func (t *ResponsesTranslation) newChatStream(responseModel string) *chatToResponsesStream {
	return &chatToResponsesStream{
		t:             t,
		responseModel: responseModel,
		respID:        newResponsesID("resp"),
		createdAt:     time.Now().Unix(),
		tools:         make(map[int]*responsesStreamItem),
	}
}

// Stream returns a translator from the upstream's SSE stream to Responses API events.
// If responseModel is non-empty it overrides the response's `model`.
func (t *ResponsesTranslation) Stream(responseModel string) StreamTranslator {
	outer := t.newChatStream(responseModel)
	if t.upstreamDialect == Anthropic {
		// The model name is set on the way out, so the inner translator keeps the upstream's.
		return &composedResponsesStream{inner: newAnthropicToOpenAIStream("", true), outer: outer}
	}
	return outer
}

type chatStreamChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content          string              `json:"content"`
			Refusal          string              `json:"refusal"`
			ReasoningContent string              `json:"reasoning_content"`
			Reasoning        string              `json:"reasoning"`
			ToolCalls        []openAIToolCall    `json:"tool_calls"`
			FunctionCall     *openAIFunctionCall `json:"function_call"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *chatUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

func (s *chatToResponsesStream) Feed(_ string, data []byte) ([][]byte, bool, error) {
	frames, hasContent, err := s.feed(data)
	if len(frames) > 0 {
		s.lastEmit = time.Now()
	}
	return frames, hasContent, err
}

func (s *chatToResponsesStream) feed(data []byte) ([][]byte, bool, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || s.finished {
		return nil, false, nil
	}
	if bytes.Equal(trimmed, []byte("[DONE]")) {
		s.sawTerminal = true
		frames, err := s.Finish()
		return frames, false, err
	}

	var chunk chatStreamChunk
	if err := json.Unmarshal(trimmed, &chunk); err != nil {
		return nil, false, fmt.Errorf("decode openai SSE chunk: %w", err)
	}
	if chunk.Error != nil {
		errType := chunk.Error.Type
		if errType == "" {
			errType = "api_error"
		}
		return s.fail(chunk.Error.Message), false, &UpstreamError{Type: errType, Message: chunk.Error.Message}
	}
	if chunk.Model != "" && s.model == "" {
		s.model = chunk.Model
	}
	if chunk.Usage != nil {
		s.usage = chunk.Usage
	}
	if len(chunk.Choices) == 0 {
		return nil, false, nil
	}

	var frames [][]byte
	hasContent := false
	ch := chunk.Choices[0]
	d := ch.Delta

	// Reasoning text is not forwarded: a Responses API reasoning item must carry content
	// only the model that wrote it can read back. It does show the model is working, so
	// it opens the response, and the stream is kept alive while it lasts.
	if d.ReasoningContent != "" || d.Reasoning != "" {
		hasContent = true
		if !s.started {
			frames = append(frames, s.start()...)
		} else if time.Since(s.lastEmit) >= reasoningPingInterval {
			frames = append(frames, KeepaliveFrame(OpenAI))
		}
	}
	if d.Content != "" {
		hasContent = true
		frames = append(frames, s.textDelta("output_text", d.Content)...)
	}
	if d.Refusal != "" {
		hasContent = true
		frames = append(frames, s.textDelta("refusal", d.Refusal)...)
	}

	calls := d.ToolCalls
	if len(calls) == 0 && d.FunctionCall != nil {
		idx0 := 0
		calls = []openAIToolCall{{Index: &idx0, Function: *d.FunctionCall}}
	}
	for _, tc := range calls {
		hasContent = true
		frames = append(frames, s.toolDelta(tc)...)
	}

	if ch.FinishReason != nil && *ch.FinishReason != "" {
		s.finishReason = *ch.FinishReason
		s.sawTerminal = true
	}
	return frames, hasContent, nil
}

// event formats one Responses API SSE event, numbering it.
func (s *chatToResponsesStream) event(typ string, fields map[string]any) []byte {
	fields["type"] = typ
	fields["sequence_number"] = s.seq
	s.seq++
	return formatAnthropicSSE(typ, fields) // same "event: T\ndata: {...}" framing
}

func (s *chatToResponsesStream) modelName() string {
	if s.responseModel != "" {
		return s.responseModel
	}
	return s.model
}

func (s *chatToResponsesStream) snapshot(status, incompleteReason string, usage any) map[string]any {
	var output []any
	for _, it := range s.output {
		if it.started {
			output = append(output, it.item(it.status, true))
		}
	}
	return s.t.responseObject(s.respID, s.createdAt, s.modelName(), status, incompleteReason, output, usage)
}

// start emits the opening lifecycle events.
func (s *chatToResponsesStream) start() [][]byte {
	if s.started {
		return nil
	}
	s.started = true
	return [][]byte{
		s.event("response.created", map[string]any{"response": s.snapshot("in_progress", "", nil)}),
		s.event("response.in_progress", map[string]any{"response": s.snapshot("in_progress", "", nil)}),
	}
}

// item renders the output item with the given status. withContent is false only for
// the opening output_item.added event, which carries an empty item.
func (it *responsesStreamItem) item(status string, withContent bool) map[string]any {
	switch it.kind {
	case "function_call":
		args := ""
		if withContent {
			args = it.text.String()
		}
		return responsesFunctionCallItem(it.id, status, it.callID, it.name, args)
	default:
		var parts []any
		if withContent {
			parts = []any{it.part()}
		}
		return responsesMessageItem(it.id, status, parts)
	}
}

func (it *responsesStreamItem) part() map[string]any {
	if it.kind == "refusal" {
		return responsesRefusalPart(it.text.String())
	}
	return responsesTextPart(it.text.String())
}

func (s *chatToResponsesStream) newItem(kind, prefix string) *responsesStreamItem {
	it := &responsesStreamItem{index: len(s.output), id: newResponsesID(prefix), kind: kind, status: "in_progress"}
	s.output = append(s.output, it)
	return it
}

// textDelta streams text or a refusal, opening a message item for it as needed. A
// message item carries one part, so a change of kind closes it and opens another.
func (s *chatToResponsesStream) textDelta(kind, delta string) [][]byte {
	frames := s.start()
	if s.msg != nil && s.msg.kind != kind {
		frames = append(frames, s.closeItem(s.msg, "completed")...)
	}
	if s.msg == nil {
		it := s.newItem(kind, "msg")
		it.started = true
		s.msg = it
		emptyPart := responsesTextPart("")
		if kind == "refusal" {
			emptyPart = responsesRefusalPart("")
		}
		frames = append(frames,
			s.event("response.output_item.added", map[string]any{"output_index": it.index, "item": it.item("in_progress", false)}),
			s.event("response.content_part.added", map[string]any{"item_id": it.id, "output_index": it.index, "content_index": 0, "part": emptyPart}),
		)
	}
	it := s.msg
	it.text.WriteString(delta)
	typ := "response.output_text.delta"
	if kind == "refusal" {
		typ = "response.refusal.delta"
	}
	return append(frames, s.event(typ, map[string]any{"item_id": it.id, "output_index": it.index, "content_index": 0, "delta": delta}))
}

// toolDelta streams one tool-call delta. A function call item is announced once its
// name is known; arguments that arrive first are held and sent with it.
func (s *chatToResponsesStream) toolDelta(tc openAIToolCall) [][]byte {
	frames := s.start()
	idx := s.toolIndex(tc)
	it, ok := s.tools[idx]
	if !ok {
		// Tool calls follow the text they were announced with.
		if s.msg != nil {
			frames = append(frames, s.closeItem(s.msg, "completed")...)
		}
		it = s.newItem("function_call", "fc")
		s.tools[idx] = it
	}
	if it.closed() {
		return frames
	}
	if it.callID == "" {
		it.callID = tc.ID
	}
	if it.name == "" {
		it.name = tc.Function.Name
	}
	if !it.started {
		it.text.WriteString(tc.Function.Arguments)
		if it.name == "" {
			return frames
		}
		frames = append(frames, s.announceTool(it)...)
		return frames
	}
	if tc.Function.Arguments != "" {
		it.text.WriteString(tc.Function.Arguments)
		frames = append(frames, s.event("response.function_call_arguments.delta", map[string]any{"item_id": it.id, "output_index": it.index, "delta": tc.Function.Arguments}))
	}
	return frames
}

// announceTool sends output_item.added for a function call, then any arguments held
// while its name was unknown.
func (s *chatToResponsesStream) announceTool(it *responsesStreamItem) [][]byte {
	it.started = true
	if it.callID == "" {
		it.callID = fmt.Sprintf("call_marv_%d", it.index+1)
	}
	held := it.text.String()
	frames := [][]byte{s.event("response.output_item.added", map[string]any{
		"output_index": it.index,
		"item":         responsesFunctionCallItem(it.id, "in_progress", it.callID, it.name, ""),
	})}
	if held != "" {
		frames = append(frames, s.event("response.function_call_arguments.delta", map[string]any{"item_id": it.id, "output_index": it.index, "delta": held}))
	}
	return frames
}

func (s *chatToResponsesStream) toolIndex(tc openAIToolCall) int {
	if tc.Index != nil {
		return *tc.Index
	}
	if tc.ID != "" {
		return len(s.tools)
	}
	if n := len(s.tools); n > 0 {
		return n - 1
	}
	return 0
}

// closeItem emits the done events for an open item, which ends with the given status.
func (s *chatToResponsesStream) closeItem(it *responsesStreamItem, status string) [][]byte {
	if it.closed() {
		return nil
	}
	it.status = status
	var frames [][]byte
	switch it.kind {
	case "function_call":
		if !it.started {
			// The upstream never named the function: announce it as it is.
			frames = append(frames, s.announceTool(it)...)
		}
		frames = append(frames, s.event("response.function_call_arguments.done", map[string]any{"item_id": it.id, "output_index": it.index, "name": it.name, "arguments": it.text.String()}))
	default:
		if s.msg == it {
			s.msg = nil
		}
		if it.kind == "refusal" {
			frames = append(frames, s.event("response.refusal.done", map[string]any{"item_id": it.id, "output_index": it.index, "content_index": 0, "refusal": it.text.String()}))
		} else {
			frames = append(frames, s.event("response.output_text.done", map[string]any{"item_id": it.id, "output_index": it.index, "content_index": 0, "text": it.text.String(), "logprobs": []any{}}))
		}
		frames = append(frames, s.event("response.content_part.done", map[string]any{"item_id": it.id, "output_index": it.index, "content_index": 0, "part": it.part()}))
	}
	return append(frames, s.event("response.output_item.done", map[string]any{"output_index": it.index, "item": it.item(status, true)}))
}

// fail ends the stream with a response.failed event carrying message.
func (s *chatToResponsesStream) fail(message string) [][]byte {
	if s.finished {
		return nil
	}
	s.finished = true
	frames := s.start()
	// Whatever was still being generated never finished.
	for _, it := range s.output {
		if !it.closed() {
			it.status = "incomplete"
		}
	}
	resp := s.snapshot("failed", "", responsesUsage(s.usage))
	resp["error"] = map[string]any{"code": "server_error", "message": message}
	return append(frames, s.event("response.failed", map[string]any{"response": resp}))
}

// Usage implements StreamTranslator. Chat Completions prompt_tokens already includes
// cached tokens.
func (s *chatToResponsesStream) Usage() (int, int, bool) {
	if s.usage == nil {
		return 0, 0, false
	}
	return s.usage.PromptTokens, s.usage.CompletionTokens, true
}

func (s *chatToResponsesStream) Finish() ([][]byte, error) {
	if s.finished {
		return nil, nil
	}
	if !s.sawTerminal {
		if !s.started {
			return nil, nil
		}
		// The upstream stopped without [DONE] or a finish_reason: do not dress a
		// truncated stream up as a completed response.
		return s.fail("upstream stream ended before completion"), ErrStreamTruncated
	}
	s.finished = true

	frames := s.start()
	status, incompleteReason := responsesStatusForFinish(s.finishReason)
	// Generation is sequential, so when the response was cut short it is the last item
	// that is incomplete (a function call's arguments may stop mid-object); the items
	// before it finished.
	for i, it := range s.output {
		itemStatus := "completed"
		if i == len(s.output)-1 {
			itemStatus = status
		}
		frames = append(frames, s.closeItem(it, itemStatus)...)
	}
	typ := "response.completed"
	if status == "incomplete" {
		typ = "response.incomplete"
	}
	return append(frames, s.event(typ, map[string]any{"response": s.snapshot(status, incompleteReason, responsesUsage(s.usage))})), nil
}

// composedResponsesStream translates an Anthropic stream into Responses API events by
// way of Chat Completions chunks: inner produces the chunks, outer consumes them.
type composedResponsesStream struct {
	inner StreamTranslator
	outer *chatToResponsesStream
}

// pipe feeds inner's Chat Completions frames to outer. Comment keepalives pass
// through once the response has started. The first error wins.
func (c *composedResponsesStream) pipe(inner [][]byte, innerErr error) ([][]byte, bool, error) {
	var frames [][]byte
	hasContent := false
	err := innerErr
	for _, f := range inner {
		payload, isData := bytes.CutPrefix(bytes.TrimSpace(f), []byte("data:"))
		if !isData {
			if c.outer.started && !c.outer.finished {
				frames = append(frames, f)
			}
			continue
		}
		out, hc, oErr := c.outer.Feed("", payload)
		frames = append(frames, out...)
		hasContent = hasContent || hc
		if oErr != nil && err == nil {
			err = oErr
		}
	}
	return frames, hasContent, err
}

func (c *composedResponsesStream) Feed(eventName string, data []byte) ([][]byte, bool, error) {
	inner, innerContent, innerErr := c.inner.Feed(eventName, data)
	frames, hasContent, err := c.pipe(inner, innerErr)
	return frames, hasContent || innerContent, err
}

func (c *composedResponsesStream) Finish() ([][]byte, error) {
	inner, innerErr := c.inner.Finish()
	frames, _, err := c.pipe(inner, innerErr)
	if err != nil {
		return frames, err
	}
	tail, err := c.outer.Finish()
	return append(frames, tail...), err
}

func (c *composedResponsesStream) Usage() (int, int, bool) {
	return c.inner.Usage()
}
