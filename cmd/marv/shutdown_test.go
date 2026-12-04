package main

import (
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/telemetry"
)

// A stream that outlives the drain deadline must not cost the queued trace spans: the
// flush runs on its own deadline after the listeners have used up theirs.
func TestShutdownFlushesTracesAfterDrainTimeout(t *testing.T) {
	var posts atomic.Int32
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		posts.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()

	tel := telemetry.New(config.TelemetryConfig{
		RingBufferMaxBytes: 1 << 20,
		OTLP:               config.OTLPConfig{Enabled: true, Endpoint: collector.URL},
	}, nil)
	tel.RecordDecision(telemetry.DecisionRecord{Timestamp: time.Now(), StatusCode: 200})

	// A data server holding one request open past the drain deadline, like a long SSE stream.
	release := make(chan struct{})
	started := make(chan struct{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	dataHTTP := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})}
	go func() { _ = dataHTTP.Serve(ln) }()
	defer close(release)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-started

	shutdown(slog.New(slog.NewTextHandler(io.Discard, nil)), tel, 100*time.Millisecond, 5*time.Second, dataHTTP)

	if n := posts.Load(); n != 1 {
		t.Fatalf("expected the queued span to be flushed after the drain timed out (1 POST), got %d", n)
	}
}
