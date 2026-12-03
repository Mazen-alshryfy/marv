package telemetry

import (
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/mwpastore/marv/internal/config"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// DecisionRecord is one structured request/response routing log stored in the ring buffer.
type DecisionRecord struct {
	Timestamp         time.Time `json:"timestamp"`
	RequestID         string    `json:"request_id"`
	VirtualKeyID      string    `json:"virtual_key_id"`
	RequestedModel    string    `json:"requested_model"`
	UpstreamProvider  string    `json:"upstream_provider,omitempty"`
	UpstreamModel     string    `json:"upstream_model,omitempty"`
	LocalOnly         bool      `json:"local_only"`
	MatchedRule       string    `json:"matched_rule,omitempty"`
	UsedTopCatchAll   bool      `json:"used_top_catch_all,omitempty"`
	VirtualPath       []string  `json:"virtual_path,omitempty"`
	PrunedClasses     []string  `json:"pruned_classes,omitempty"`
	ClassifierModel   string    `json:"classifier_model,omitempty"`
	ClassifierChoice  string    `json:"classifier_choice,omitempty"`
	ClassifierMs      int64     `json:"classifier_ms,omitempty"`
	UsedCatchAll      bool      `json:"used_catch_all,omitempty"`
	Attempts          int       `json:"attempts"`
	StatusCode        int       `json:"status_code"`
	TTFTMs            int64     `json:"ttft_ms,omitempty"`
	DurationMs        int64     `json:"duration_ms"`
	Error             string    `json:"error,omitempty"`
	RequestBodyDebug  string    `json:"request_body_debug,omitempty"`
	ResponseBodyDebug string    `json:"response_body_debug,omitempty"`

	approxBytes int64
}

// RingBuffer stores recent DecisionRecords capped strictly by total byte budget.
type RingBuffer struct {
	mu       sync.Mutex
	maxBytes int64
	curBytes int64
	entries  []DecisionRecord
}

func NewRingBuffer(maxBytes int64) *RingBuffer {
	if maxBytes <= 0 {
		maxBytes = 16 * 1024 * 1024
	}
	return &RingBuffer{maxBytes: maxBytes}
}

func (rb *RingBuffer) Push(rec DecisionRecord) {
	rec.approxBytes = estimateRecordBytes(rec)
	rb.mu.Lock()
	defer rb.mu.Unlock()
	rb.entries = append(rb.entries, rec)
	rb.curBytes += rec.approxBytes
	for len(rb.entries) > 1 && rb.curBytes > rb.maxBytes {
		rb.curBytes -= rb.entries[0].approxBytes
		rb.entries = rb.entries[1:]
	}
}

// Recent returns up to limit most recent entries (newest first).
func (rb *RingBuffer) Recent(limit int) []DecisionRecord {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	n := len(rb.entries)
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]DecisionRecord, 0, limit)
	for i := n - 1; i >= n-limit; i-- {
		out = append(out, rb.entries[i])
	}
	return out
}

func (rb *RingBuffer) SizeBytes() int64 {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	return rb.curBytes
}

func estimateRecordBytes(r DecisionRecord) int64 {
	return int64(256 + len(r.RequestID) + len(r.RequestedModel) + len(r.UpstreamModel) + len(r.Error) + len(r.RequestBodyDebug) + len(r.ResponseBodyDebug))
}

// Collector aggregates slog structured logs, the byte-capped ring buffer, and Prometheus metrics.
type Collector struct {
	cfg        config.TelemetryConfig
	logger     *slog.Logger
	ring       *RingBuffer
	registry   *prometheus.Registry
	reqTotal   *prometheus.CounterVec
	reqDur     *prometheus.HistogramVec
	ttftDur    *prometheus.HistogramVec
	clfDur     *prometheus.HistogramVec
	fbTotal    *prometheus.CounterVec
	pruneTotal *prometheus.CounterVec
}

func New(cfg config.TelemetryConfig, logger *slog.Logger) *Collector {
	if logger == nil {
		logger = slog.Default()
	}
	reg := prometheus.NewRegistry()

	reqTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "marv_requests_total",
		Help: "Total inference requests handled by marv.",
	}, []string{"virtual_key", "requested_model", "upstream_provider", "upstream_model", "status", "local_only"})

	reqDur := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "marv_request_duration_seconds",
		Help:    "Total end-to-end request duration in seconds.",
		Buckets: prometheus.DefBuckets,
	}, []string{"upstream_provider", "upstream_model"})

	ttftDur := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "marv_ttft_seconds",
		Help:    "Time to first token/byte from upstream in seconds.",
		Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30},
	}, []string{"upstream_provider", "upstream_model"})

	clfDur := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "marv_classifier_duration_seconds",
		Help:    "Classifier invocation latency in seconds.",
		Buckets: []float64{0.02, 0.05, 0.1, 0.25, 0.5, 1, 2, 5},
	}, []string{"classifier_model", "outcome"})

	fbTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "marv_fallbacks_total",
		Help: "Count of runtime fallbacks between candidate targets.",
	}, []string{"from_model", "to_model", "reason"})

	pruneTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "marv_pruned_classes_total",
		Help: "Count of candidate classes pruned before classification.",
	}, []string{"virtual_model", "reason"})

	reg.MustRegister(reqTotal, reqDur, ttftDur, clfDur, fbTotal, pruneTotal)

	return &Collector{
		cfg:        cfg,
		logger:     logger,
		ring:       NewRingBuffer(cfg.RingBufferMaxBytes),
		registry:   reg,
		reqTotal:   reqTotal,
		reqDur:     reqDur,
		ttftDur:    ttftDur,
		clfDur:     clfDur,
		fbTotal:    fbTotal,
		pruneTotal: pruneTotal,
	}
}

func (c *Collector) MetricsHandler() http.Handler {
	return promhttp.HandlerFor(c.registry, promhttp.HandlerOpts{})
}

func (c *Collector) RingBuffer() *RingBuffer {
	return c.ring
}

var base64DataURLRe = regexp.MustCompile(`data:[^;]+;base64,[A-Za-z0-9+/=]{64,}`)

// SanitizeDebugBody strips base64 blobs, enforces byte caps, and redacts `:local-only` bodies.
func (c *Collector) SanitizeDebugBody(body []byte, localOnly bool, debugEnabled bool) string {
	if !debugEnabled || len(body) == 0 {
		return ""
	}
	if localOnly && c.cfg.ShouldRedactLocalOnlyBodies() {
		return "[REDACTED: local-only request]"
	}
	s := base64DataURLRe.ReplaceAllString(string(body), "data:[base64-redacted]")
	maxLen := c.cfg.DebugBodyMaxBytes
	if maxLen > 0 && len(s) > maxLen {
		s = s[:maxLen] + "...[truncated]"
	}
	return s
}

func (c *Collector) RecordDecision(rec DecisionRecord) {
	c.ring.Push(rec)

	localStr := "false"
	if rec.LocalOnly {
		localStr = "true"
	}
	statusStr := http.StatusText(rec.StatusCode)
	if statusStr == "" {
		statusStr = "unknown"
	}
	c.reqTotal.WithLabelValues(rec.VirtualKeyID, rec.RequestedModel, rec.UpstreamProvider, rec.UpstreamModel, statusStr, localStr).Inc()
	if rec.UpstreamProvider != "" {
		c.reqDur.WithLabelValues(rec.UpstreamProvider, rec.UpstreamModel).Observe(float64(rec.DurationMs) / 1000.0)
		if rec.TTFTMs > 0 {
			c.ttftDur.WithLabelValues(rec.UpstreamProvider, rec.UpstreamModel).Observe(float64(rec.TTFTMs) / 1000.0)
		}
	}
	if rec.ClassifierModel != "" {
		outcome := rec.ClassifierChoice
		if strings.HasPrefix(outcome, "error:") {
			outcome = "error"
		}
		c.clfDur.WithLabelValues(rec.ClassifierModel, outcome).Observe(float64(rec.ClassifierMs) / 1000.0)
	}
	if len(rec.VirtualPath) > 0 {
		vm := rec.VirtualPath[len(rec.VirtualPath)-1]
		for _, p := range rec.PrunedClasses {
			reason := p
			if idx := strings.IndexByte(p, ':'); idx >= 0 {
				reason = p[idx+1:]
			}
			c.pruneTotal.WithLabelValues(vm, reason).Inc()
		}
	}

	c.logger.Info("routing_decision",
		"request_id", rec.RequestID,
		"virtual_key", rec.VirtualKeyID,
		"requested_model", rec.RequestedModel,
		"upstream_provider", rec.UpstreamProvider,
		"upstream_model", rec.UpstreamModel,
		"local_only", rec.LocalOnly,
		"matched_rule", rec.MatchedRule,
		"virtual_path", rec.VirtualPath,
		"classifier_model", rec.ClassifierModel,
		"classifier_choice", rec.ClassifierChoice,
		"used_catch_all", rec.UsedCatchAll,
		"attempts", rec.Attempts,
		"status", rec.StatusCode,
		"ttft_ms", rec.TTFTMs,
		"duration_ms", rec.DurationMs,
		"error", rec.Error,
	)
}

func (c *Collector) RecordFallback(fromModel, toModel, reason string) {
	c.fbTotal.WithLabelValues(fromModel, toModel, reason).Inc()
}
