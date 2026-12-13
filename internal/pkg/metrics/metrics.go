// Package metrics exposes lightweight liveness and counters over HTTP so a
// long-running mynews daemon can be monitored.
package metrics

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	readHeaderTimeout = 5 * time.Second
	shutdownTimeout   = 5 * time.Second
)

// Metrics holds process counters updated from the run loop and served over HTTP.
type Metrics struct {
	feedsParsed     atomic.Int64
	parseErrors     atomic.Int64
	cyclesCompleted atomic.Int64
	lastCycle       atomic.Int64
	lastReady       atomic.Int64
	duration        atomic.Int64
	started         time.Time
	sourcesMu       sync.Mutex
	sources         map[string]int64

	InvalidDates     atomic.Int64
	Duplicates       atomic.Int64
	Filtered         atomic.Int64
	ScoreDeferred    atomic.Int64
	ScoreRejected    atomic.Int64
	Backpressure     atomic.Int64
	DigestsHeld      atomic.Int64
	Delivered        atomic.Int64
	DeliveryFailures atomic.Int64
	Retries          atomic.Int64
	Drops            atomic.Int64
	QueueDepth       atomic.Int64
	storageFailures  atomic.Int64
	SummaryFailures  atomic.Int64
	ScoreFailures    atomic.Int64
	HNFailures       atomic.Int64

	// staleAfter is how long without a completed cycle marks the loop unhealthy.
	staleAfter time.Duration
}

// New returns a Metrics whose health check reports unhealthy when no cycle has
// completed within staleAfter.
func New(staleAfter time.Duration) *Metrics {
	return &Metrics{ //nolint:exhaustruct // counters start at zero
		staleAfter: staleAfter, started: time.Now(), sources: make(map[string]int64),
	}
}

// Source records one series per configured URL, including never-successful
// feeds. Neither credentials nor raw addresses are retained in the registry.
func (m *Metrics) Source(address string, success time.Time) {
	const idBytes = 8

	hash := sha256.Sum256([]byte(address))
	sourceID := hex.EncodeToString(hash[:idBytes])

	m.sourcesMu.Lock()
	defer m.sourcesMu.Unlock()

	if !success.IsZero() {
		m.feedsParsed.Add(1)
		m.sources[sourceID] = success.Unix()
	} else if _, exists := m.sources[sourceID]; !exists {
		m.sources[sourceID] = 0
	}
}

// ParseError records a feed that failed to parse.
func (m *Metrics) ParseError() { m.parseErrors.Add(1) }

// CycleCompleted is called only after checkpointing. An all-failed poll
// proves liveness but immediately revokes readiness.
func (m *Metrics) CycleCompleted(start, latestSuccess time.Time) {
	now := time.Now()
	m.duration.Store(int64(now.Sub(start)))

	if latestSuccess.IsZero() {
		m.lastReady.Store(0)
	} else {
		m.lastReady.Store(latestSuccess.UnixNano())
	}

	m.cyclesCompleted.Add(1)
	m.lastCycle.Store(now.UnixNano())
}

func (m *Metrics) StorageFailure() {
	m.storageFailures.Add(1)
	m.lastReady.Store(0)
}

func (m *Metrics) Handler() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", m.handleHealth)
	mux.HandleFunc("/readyz", m.handleReady)
	mux.HandleFunc("/metrics", m.handleMetrics)

	return mux
}

// Serve runs the metrics HTTP server until ctx is canceled.
func (m *Metrics) Serve(ctx context.Context, addr string) error {
	//nolint:exhaustruct // only addr, handler and the header timeout matter here
	server := &http.Server{Addr: addr, Handler: m.Handler(), ReadHeaderTimeout: readHeaderTimeout}

	serverErr := make(chan error, 1)

	go func() { serverErr <- server.ListenAndServe() }()

	select {
	case <-ctx.Done():
		// A fresh context is required: the run context is already canceled, but
		// we still want a brief grace period to drain in-flight requests.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()

		//nolint:contextcheck // intentionally detached from the canceled run context
		err := server.Shutdown(shutdownCtx)
		if err != nil {
			return fmt.Errorf("shutting down metrics server: %w", err)
		}

		return nil
	case err := <-serverErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}

		return fmt.Errorf("metrics server: %w", err)
	}
}

func (m *Metrics) handleHealth(writer http.ResponseWriter, _ *http.Request) {
	lastCycle := m.lastCycle.Load()

	since := m.started
	if lastCycle != 0 {
		since = time.Unix(0, lastCycle)
	}

	if time.Since(since) > m.staleAfter {
		writer.WriteHeader(http.StatusServiceUnavailable)
	}

	_, _ = fmt.Fprintf(writer, "last_cycle_unix %d\n", time.Unix(0, lastCycle).Unix())
}

func (m *Metrics) handleReady(writer http.ResponseWriter, _ *http.Request) {
	last := m.lastReady.Load()
	if last == 0 || time.Since(time.Unix(0, last)) > m.staleAfter {
		writer.WriteHeader(http.StatusServiceUnavailable)
	}
}

func (m *Metrics) handleMetrics(writer http.ResponseWriter, _ *http.Request) {
	_, _ = fmt.Fprintf(writer,
		"mynews_feeds_parsed_total %d\n"+
			"mynews_parse_errors_total %d\n"+
			"mynews_cycles_completed_total %d\n"+
			"mynews_last_cycle_timestamp_seconds %d\n",
		m.feedsParsed.Load(),
		m.parseErrors.Load(),
		m.cyclesCompleted.Load(),
		time.Unix(0, m.lastCycle.Load()).Unix(),
	)

	_, _ = fmt.Fprintf(writer, "mynews_cycle_duration_seconds %g\n", time.Duration(m.duration.Load()).Seconds())
	_, _ = fmt.Fprintf(writer, "mynews_queue_depth %d\n", m.QueueDepth.Load())
	_, _ = fmt.Fprintf(writer, "mynews_storage_failures_total %d\n", m.storageFailures.Load())
	_, _ = fmt.Fprintf(writer, "mynews_summary_failures_total %d\n", m.SummaryFailures.Load())
	_, _ = fmt.Fprintf(writer, "mynews_scoring_failures_total{provider=\"local\"} %d\n", m.ScoreFailures.Load())
	_, _ = fmt.Fprintf(writer, "mynews_scoring_failures_total{provider=\"hn\"} %d\n", m.HNFailures.Load())
	_, _ = fmt.Fprintf(writer, "mynews_delivery_success_total %d\n", m.Delivered.Load())
	_, _ = fmt.Fprintf(writer, "mynews_delivery_failures_total %d\n", m.DeliveryFailures.Load())
	_, _ = fmt.Fprintf(writer, "mynews_delivery_retries_total %d\n", m.Retries.Load())
	_, _ = fmt.Fprintf(writer, "mynews_delivery_terminal_drops_total %d\n", m.Drops.Load())
	_, _ = fmt.Fprintf(writer, "mynews_digests_held_total %d\n", m.DigestsHeld.Load())
	_, _ = fmt.Fprintf(writer, "mynews_items_skipped_total{reason=\"invalid_date\"} %d\n", m.InvalidDates.Load())
	_, _ = fmt.Fprintf(writer, "mynews_items_skipped_total{reason=\"duplicate\"} %d\n", m.Duplicates.Load())
	_, _ = fmt.Fprintf(writer, "mynews_items_skipped_total{reason=\"backpressure\"} %d\n", m.Backpressure.Load())
	_, _ = fmt.Fprintf(writer, "mynews_items_skipped_total{reason=\"score_retry\"} %d\n", m.ScoreDeferred.Load())
	_, _ = fmt.Fprintf(writer, "mynews_items_rejected_total{reason=\"filter\"} %d\n", m.Filtered.Load())
	_, _ = fmt.Fprintf(writer, "mynews_items_rejected_total{reason=\"score_policy\"} %d\n", m.ScoreRejected.Load())

	m.sourcesMu.Lock()
	sources := maps.Clone(m.sources)
	m.sourcesMu.Unlock()

	for _, id := range slices.Sorted(maps.Keys(sources)) {
		_, _ = fmt.Fprintf(writer, "mynews_source_last_success_timestamp_seconds{source=%q} %d\n", id, sources[id])
	}
}
