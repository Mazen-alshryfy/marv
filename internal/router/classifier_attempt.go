package router

import "time"

// ClassifierAttempt is one classifier call within a hop, kept for per-attempt trace spans.
// Err is the raw error text (log-only; it can quote the classifier's output) and is ""
// for the call that produced the hop's choice.
type ClassifierAttempt struct {
	Model   string
	Start   time.Time
	Latency time.Duration
	Err     string
}

func newClassifierAttempt(model string, start time.Time, err error) ClassifierAttempt {
	a := ClassifierAttempt{Model: model, Start: start, Latency: time.Since(start)}
	if err != nil {
		a.Err = err.Error()
	}
	return a
}
