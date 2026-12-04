package telemetry

import (
	"strconv"
	"time"
)

// UpstreamAttempt is one request marv sent (or was about to send) to an upstream, exported
// as a `marv.upstream` client span under the request's root span. It holds routing
// metadata only: the outcome is kept as a fixed error.type code, never as error text.
type UpstreamAttempt struct {
	// SpanID is generated when the attempt begins, before the upstream request is built,
	// so a W3C traceparent injected into that request can name this span as its parent.
	SpanID         string
	Provider       string
	Model          string // upstream model ID
	Host           string // host:port the attempt is sent to
	KeyIndex       int    // index into the provider's keys; -1 when keyless or not yet chosen
	FallbackReason string // why marv moved on from the previous attempt (fallbackReason vocabulary); "" for the first
	Start          time.Time
	End            time.Time // zero while open: the attempt that ends the request is closed from the record at export
	StatusCode     int       // upstream HTTP status; 0 when no response arrived
	ErrorType      string    // fixed code (ErrorType vocabulary or an HTTP status); "" on success
	TTFTMs         int64     // time to first token (non-streaming: to the full response); 0 when none arrived
}

// tracingAttempts reports whether per-attempt spans are collected for this record: only
// when OTLP export is on and the request is sampled (StartTrace then sets a root span ID).
func (r *DecisionRecord) tracingAttempts() bool {
	return r != nil && r.SpanID != ""
}

func (r *DecisionRecord) openAttempt() *UpstreamAttempt {
	if n := len(r.UpstreamAttempts); n > 0 && r.UpstreamAttempts[n-1].End.IsZero() {
		return &r.UpstreamAttempts[n-1]
	}
	return nil
}

// BeginUpstreamAttempt opens a span for the upstream attempt about to be sent and returns
// its span ID ("" when the request is not traced). An attempt still open from earlier is
// closed first with no further detail, which should not happen: every path that moves on
// to another attempt calls EndUpstreamAttempt.
func (r *DecisionRecord) BeginUpstreamAttempt(a UpstreamAttempt) string {
	if !r.tracingAttempts() {
		return ""
	}
	if open := r.openAttempt(); open != nil {
		open.End = time.Now()
		if open.ErrorType == "" {
			open.ErrorType = "other"
		}
	}
	a.SpanID = NewSpanID()
	a.Start = time.Now()
	a.End = time.Time{}
	r.UpstreamAttempts = append(r.UpstreamAttempts, a)
	return a.SpanID
}

// NoteUpstreamAttemptKey records which provider key the open attempt uses.
func (r *DecisionRecord) NoteUpstreamAttemptKey(idx int) {
	if !r.tracingAttempts() {
		return
	}
	if open := r.openAttempt(); open != nil {
		open.KeyIndex = idx
	}
}

// NoteUpstreamAttemptResponse records the upstream status of the open attempt as soon as
// response headers arrive, so it is known however the attempt later ends.
func (r *DecisionRecord) NoteUpstreamAttemptResponse(status int) {
	if !r.tracingAttempts() {
		return
	}
	if open := r.openAttempt(); open != nil {
		open.StatusCode = status
	}
}

// EndUpstreamAttempt closes the open attempt, if any, after a failure that makes marv move
// on (another key, another candidate, or the end of the candidate list). status, when
// non-zero, is the upstream status that failed it; err is reduced to an ErrorType code.
// The attempt that ends the request itself (a committed response, a client disconnect, a
// truncated body) is left open and closed from the record's final outcome at export.
func (r *DecisionRecord) EndUpstreamAttempt(status int, err error) {
	if !r.tracingAttempts() {
		return
	}
	open := r.openAttempt()
	if open == nil {
		return
	}
	open.End = time.Now()
	if status > 0 {
		open.StatusCode = status
	}
	if err != nil {
		open.ErrorType = ErrorType(err.Error())
	}
	if open.ErrorType == "" && open.StatusCode >= 400 {
		open.ErrorType = strconv.Itoa(open.StatusCode)
	}
	if open.ErrorType == "" {
		// Ended without a success: never export a failed attempt as clean.
		open.ErrorType = "other"
	}
}

// closeOpenAttempt returns a's final state for export: an attempt left open when the
// request was recorded is the one that ended it, so it takes the record's outcome.
func closeOpenAttempt(a UpstreamAttempt, rec DecisionRecord, recEnd time.Time) UpstreamAttempt {
	if !a.End.IsZero() {
		return a
	}
	a.End = recEnd
	a.TTFTMs = rec.TTFTMs
	a.ErrorType = ErrorType(rec.Error)
	if a.ErrorType == "" && a.StatusCode >= 400 {
		a.ErrorType = strconv.Itoa(a.StatusCode)
	}
	return a
}
