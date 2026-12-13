//nolint:testpackage // exercise the poll boundary and replace network dependencies
package news

import (
	"context"
	"fmt"
	"mynews/internal/pkg/broadcast"
	"mynews/internal/pkg/config"
	"mynews/internal/pkg/logger"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func feedSource(address string) *config.Source {
	source := openSource()
	source.URL = address

	return source
}

func TestCancelSaturatedWorkers(t *testing.T) {
	t.Parallel()

	const feeds = 24

	started := make(chan struct{}, feeds)

	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		started <- struct{}{}

		<-req.Context().Done()
	}))
	defer server.Close()

	instance := runner(t, filepath.Join(t.TempDir(), "state"), new(captureBroadcast), nil)

	for idx := range feeds {
		source := feedSource(fmt.Sprintf("%s/%d", server.URL, idx))
		instance.cfg.Apps[0].Sources = append(instance.cfg.Apps[0].Sources, source)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)

	go func() { done <- instance.Run(ctx, logger.New(logger.Error)) }()

	for range maxConcurrentFetches {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("workers did not start")
		}
	}

	cancel()

	err := <-done
	if err != nil || len(started) != 0 {
		t.Fatalf("run=%v excess requests=%d", err, len(started))
	}

	closeRunner(t, instance)
	checkMetrics(t, instance, "mynews_parse_errors_total 0", "mynews_cycles_completed_total 0")
}

func TestCacheEviction(t *testing.T) {
	t.Parallel()

	var scores recent[int]

	for idx := range cacheLimit + 1 {
		scores.put(strconv.Itoa(idx), idx, time.Minute)
	}

	if _, ok := scores.get("0"); ok || len(scores.values) != cacheLimit || len(scores.keys) != cacheLimit {
		t.Fatal("oldest entry was not evicted")
	}

	if result, ok := scores.get(strconv.Itoa(cacheLimit)); !ok || result.value != cacheLimit {
		t.Fatal("newest entry missing")
	}
}

func TestReadyFeedCancelsSlowPoll(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})

	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		close(started)
		<-req.Context().Done()
	}))
	defer slow.Close()

	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		select {
		case <-started:
			_, _ = w.Write([]byte(rssFeedWith(rssItemXML("fast", storyBase))))
		case <-req.Context().Done():
		}
	}))
	defer fast.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	target := new(destination)
	target.name = "fast"
	target.cancel = cancel
	instance := runner(t, filepath.Join(t.TempDir(), "state"), target, nil)
	instance.cfg.Apps[0].Sources = []*config.Source{feedSource(slow.URL), feedSource(fast.URL)}

	err := instance.Run(ctx, logger.New(logger.Error))
	if err != nil || len(target.sent) != 1 {
		t.Fatalf("ready feed stalled: %v, sent=%v", err, target.sent)
	}

	closeRunner(t, instance)
	checkMetrics(t, instance, "mynews_cycles_completed_total 0")
}

func checkMetrics(t *testing.T, instance *News, expected ...string) {
	t.Helper()

	rec := httptest.NewRecorder()
	instance.metrics.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	body := rec.Body.String()

	for _, line := range expected {
		if !strings.Contains(body, line) {
			t.Errorf("missing %q in %s", line, body)
		}
	}

	if strings.Contains(body, "private-key") || strings.Contains(body, "http://") {
		t.Fatal("source URL leaked into metrics")
	}
}

func TestReadinessRequiresCheckpoint(t *testing.T) {
	t.Parallel()

	var fail atomic.Bool

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			writer.WriteHeader(http.StatusBadGateway)

			return
		}

		_, _ = writer.Write([]byte(rssFeedWith("")))
	}))
	defer server.Close()

	instance := runner(t, filepath.Join(t.TempDir(), "state"), new(captureBroadcast), nil)
	instance.cfg.Apps[0].Sources = []*config.Source{feedSource(server.URL + "/private-key")}
	check := func(status int, persistenceError bool) {
		t.Helper()

		err := instance.poll(t.Context(), logger.New(logger.Error))
		if (err != nil) != persistenceError {
			t.Fatalf("unexpected poll result: %v", err)
		}

		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil)
		instance.metrics.Handler().ServeHTTP(rec, req)

		if rec.Code != status {
			t.Fatalf("readiness %d, want %d", rec.Code, status)
		}
	}

	check(http.StatusOK, false)
	fail.Store(true)
	check(http.StatusServiceUnavailable, false)
	fail.Store(false)
	check(http.StatusOK, false)

	instance.cfg.StorageFilePath = t.TempDir()

	check(http.StatusServiceUnavailable, true)
	checkMetrics(t, instance, "mynews_storage_failures_total 1", "mynews_cycles_completed_total 3",
		"mynews_parse_errors_total 1", "mynews_source_last_success_timestamp_seconds{source=\"")
}

func TestSharedFeedReplay(t *testing.T) {
	t.Parallel()

	var requests, replays atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		requests.Add(1)

		if req.Header.Get("If-None-Match") == `"shared"` {
			replays.Add(1)
			writer.WriteHeader(http.StatusNotModified)

			return
		}

		writer.Header().Set("ETag", `"shared"`)

		const invalid = `<item><title>bad date</title><pubDate>never</pubDate></item>`

		_, _ = writer.Write([]byte(rssFeedWith(rssItemXML("shared", storyBase) + invalid)))
	}))
	defer server.Close()

	first, second := new(destination), new(destination)
	first.name, second.name = "first", "second"
	instance := runner(t, filepath.Join(t.TempDir(), "state"), first, nil)
	source := feedSource(server.URL)
	source.MustIncludeKeywords = []string{"absent"}
	instance.cfg.Apps[0].Sources = []*config.Source{source}
	instance.cfg.Apps = append(instance.cfg.Apps, config.App{
		Broadcast: second, Digest: nil, Sources: []*config.Source{feedSource(server.URL)},
	})
	instance.digests = append(instance.digests, nil)

	log := logger.New(logger.Error)
	for range 2 {
		err := instance.poll(t.Context(), log)
		if err != nil {
			t.Fatal(err)
		}

		source.MustIncludeKeywords = nil
	}

	if requests.Load() != 2 || replays.Load() != 1 || len(first.sent) != 1 || len(second.sent) != 1 {
		t.Fatalf("requests=%d replays=%d sent=%d/%d", requests.Load(), replays.Load(), len(first.sent), len(second.sent))
	}

	checkMetrics(t, instance, "mynews_feeds_parsed_total 2", `mynews_items_rejected_total{reason="filter"} 1`,
		`mynews_items_skipped_total{reason="invalid_date"} 1`,
		`mynews_items_skipped_total{reason="duplicate"} 1`, "mynews_delivery_success_total 2", "mynews_queue_depth 0")
}

func TestSummaryCache(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		instance := newTestNews(new(articleScorer), 0)
		instance.cfg.Scoring.SummarizeArticles = true
		calls := 0
		instance.fetchArticle = func(context.Context, string) (string, error) {
			calls++
			if calls == 1 {
				return "", context.DeadlineExceeded
			}

			return "article text", nil
		}
		summary := func(link string) string {
			story := broadcast.Story{URL: link, Title: "title", Summary: "", Score: 0, Reason: ""}

			return instance.storySummary(t.Context(), story, logger.New(logger.Error))
		}

		if summary(storyBase) != "" || summary(storyBase) == "" || summary(storyBase+"?utm_id=x#ref") == "" || calls != 2 {
			t.Fatalf("expected one failed request and one cached success, got %d calls", calls)
		}

		time.Sleep(24 * time.Hour)

		if summary(storyBase) == "" || calls != 3 {
			t.Fatal("summary did not expire")
		}

		checkMetrics(t, &instance, "mynews_summary_failures_total 1")
	})
}

func TestScoreCache(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		client := &fakeHackerNewsScoreClient{scores: []int{9, 10}, err: nil, calls: 0}
		instance := newTestNews(nil, 0)
		instance.hackerNewsClient = client
		item := recentItem("score", storyBase)
		check := func() config.ErrorPolicy {
			source := openSource()
			source.MinHackerNewsScore = new(10)

			return instance.hackerNewsDecision(t.Context(), &item, source, logger.New(logger.Error))
		}

		if check() != config.Retry {
			t.Fatal("accepted a low score")
		}

		item.CommentsURL += "&utm_source=rss"

		if check() != config.Retry || client.calls != 1 {
			t.Fatal("duplicate HN lookup")
		}

		time.Sleep(2 * time.Minute)

		if check() != config.Accept || client.calls != 2 {
			t.Fatal("did not refresh low score")
		}
	})
}
