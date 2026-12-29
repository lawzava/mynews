//nolint:testpackage // exercise one poll at a time with fresh runner instances
package news

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mynews/internal/pkg/broadcast"
	"mynews/internal/pkg/config"
	"mynews/internal/pkg/feed"
	"mynews/internal/pkg/logger"
	"mynews/internal/pkg/metrics"
	"mynews/internal/pkg/parser"
	"mynews/internal/pkg/storage"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const (
	htmlDescription  = "<p>clean &amp; short</p>"
	plainDescription = "clean & short"
)

func TestLocalFeedDoesNotThrottle(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		news := hostedNews(t).news
		news.cfg.SleepDurationBetweenBroadcasts = time.Hour
		start := time.Now()

		sendItems(t, news, news.cfg.Feed, openSource(), recentItem("a", storyBase), recentItem("b", storyBase+"b"))

		if news.metrics.Delivered.Load() != 2 || time.Since(start) != 0 {
			t.Fatalf("local deliveries = %d, elapsed = %s", news.metrics.Delivered.Load(), time.Since(start))
		}
	})
}

type destination struct {
	captureBroadcast

	name   string
	err    error
	cancel context.CancelFunc
}

func (d *destination) Name() string { return d.name }

func (d *destination) Send(_ context.Context, message broadcast.Story) error {
	d.sent = append(d.sent, message)
	if d.cancel != nil {
		d.cancel()
	}

	return d.err
}

func runner(t *testing.T, path string, target broadcast.Broadcast, digestConfig *config.DigestConfig) *News {
	t.Helper()

	cfg := new(config.Config)
	cfg.StorageFilePath = path
	cfg.Store = storage.New()
	cfg.Apps = []config.App{{Broadcast: target, Digest: digestConfig, Sources: nil}}
	cfg.SleepDurationBetweenFeedParsing = time.Minute
	log := logger.New(logger.Error)

	err := cfg.PrepareStorage(log)
	if err != nil {
		t.Fatal(err)
	}

	instance, err := New(cfg, metrics.New(time.Hour), log)
	if err != nil {
		t.Fatal(err)
	}

	return &instance
}

func collect(t *testing.T, n *News, items ...parser.Item) error {
	t.Helper()

	target := n.cfg.Apps[0].Broadcast

	return n.broadcastFeed(t.Context(), target, n.digests[0], items, openSource(), logger.New(logger.Error))
}

func closeRunner(t *testing.T, n *News) {
	t.Helper()

	err := n.Close()
	if err != nil {
		t.Fatal(err)
	}
}

func TestDigestDeadlineSurvivesRestart(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		dig := &config.DigestConfig{Every: time.Hour, TopN: 1}
		target := new(destination)
		target.name = "digest-owner"
		first := runner(t, path, target, dig)
		old := recentItem("older", storyBase)
		newer := recentItem("newer", storyBase+"2")
		newer.PublishedAtParsed = old.PublishedAtParsed.Add(time.Minute)
		newer.Description = htmlDescription

		err := collect(t, first, old, newer, old)
		if err != nil {
			t.Fatal(err)
		}

		closeRunner(t, first)
		time.Sleep(45 * time.Minute)

		other := new(destination)
		other.name = "other"
		second := runner(t, path, other, dig)
		second.flushDigests(t.Context(), logger.New(logger.Error))
		closeRunner(t, second)

		third := runner(t, path, target, dig)
		third.flushDigests(t.Context(), logger.New(logger.Error))

		if len(target.sent)+len(other.sent) != 0 {
			t.Fatal("sent early or to another target")
		}

		time.Sleep(15 * time.Minute)
		third.flushDigests(t.Context(), logger.New(logger.Error))

		if len(target.sent) != 1 || target.sent[0].Title != newer.Title || target.sent[0].Summary != plainDescription {
			t.Fatalf("want newer story at original deadline: %v", target.sent)
		}
	})
}

func TestRetryAfterRestart(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		target := new(destination)
		target.name = "delayed"
		target.err = context.DeadlineExceeded
		first := runner(t, path, target, nil)
		item := recentItem("retry", storyBase)

		err := collect(t, first, item, item)
		if !errors.Is(err, target.err) || len(target.sent) != 1 {
			t.Fatalf("duplicate bypassed delay: %v, %v", target.sent, err)
		}

		target.err = nil
		second := runner(t, path, target, &config.DigestConfig{Every: time.Hour, TopN: 1})
		second.flushDigests(t.Context(), logger.New(logger.Error))

		if len(target.sent) != 1 {
			t.Fatal("restart bypassed delay")
		}

		time.Sleep(time.Minute)
		second.flushDigests(t.Context(), logger.New(logger.Error))

		if len(target.sent) != 2 {
			t.Fatal("missing retry after rotation")
		}

		third := runner(t, path, target, nil)

		err = collect(t, third, item)
		if err != nil || len(target.sent) != 2 {
			t.Fatalf("already delivered: %v, %v", target.sent, err)
		}
	})
}

func TestRetryDormantWithoutOriginalDestination(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		original := new(destination)
		original.name = "original"
		original.err = context.DeadlineExceeded
		instance := runner(t, path, original, nil)
		log := logger.New(logger.Error)

		err := collect(t, instance, recentItem("queued", storyBase))
		if !errors.Is(err, original.err) {
			t.Fatal(err)
		}

		time.Sleep(time.Hour)

		replacement := new(destination)
		replacement.name = "replacement"
		other := runner(t, path, replacement, nil)
		checkMetrics(t, other, "mynews_queue_depth 0")
		other.flushDigests(t.Context(), log)
		closeRunner(t, other)

		original.err = nil
		restarted := runner(t, path, original, nil)
		checkMetrics(t, restarted, "mynews_queue_depth 1")
		restarted.flushDigests(t.Context(), log)

		if len(replacement.sent) != 0 || len(original.sent) != 2 {
			t.Fatalf("misrouted delivery: original=%v replacement=%v", original.sent, replacement.sent)
		}
	})
}

func TestDigestCancelThenDisable(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	path := filepath.Join(t.TempDir(), "state")
	target := new(destination)
	target.name = "interrupted"
	target.cancel = cancel
	first := runner(t, path, target, &config.DigestConfig{Every: time.Nanosecond, TopN: 2})

	err := collect(t, first, recentItem("one", storyBase), recentItem("two", storyBase+"2"))
	if err != nil {
		t.Fatal(err)
	}

	first.flushDigests(ctx, logger.New(logger.Error))

	if len(target.sent) != 1 {
		t.Fatal("did not stop after one send")
	}

	target.cancel = nil
	second := runner(t, path, target, nil)
	second.flushDigests(t.Context(), logger.New(logger.Error))

	if len(target.sent) != 2 || target.sent[0].Title == target.sent[1].Title {
		t.Fatalf("lost or replayed during cancellation: %v", target.sent)
	}
}

func TestPermanentFailureNotSent(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state")
	target := new(destination)
	target.name = "terminal"
	target.err = &broadcast.PermanentError{Err: context.DeadlineExceeded}
	item := recentItem("rejected", storyBase)
	first := runner(t, path, target, nil)

	err := collect(t, first, item)
	if !broadcast.IsPermanent(err) {
		t.Fatal(err)
	}

	checkMetrics(t, first, "mynews_delivery_failures_total 1", "mynews_delivery_terminal_drops_total 1",
		"mynews_delivery_success_total 0", "mynews_queue_depth 0")

	second := runner(t, path, target, nil)

	err = collect(t, second, item)
	if err != nil || len(target.sent) != 1 {
		t.Fatalf("retried permanent error: %v, %v", target.sent, err)
	}

	sent, err := second.cfg.Store.KeyExists(target.name, hashStory(storyBase))
	if err != nil || sent {
		t.Fatal("recorded failed send as delivered")
	}
}

func TestDeliveryStateCorrupt(t *testing.T) {
	t.Parallel()

	instance := runner(t, filepath.Join(t.TempDir(), "state"), new(captureBroadcast), nil)

	err := os.WriteFile(instance.cfg.StorageFilePath+".delivery.json", []byte(`{"version":99}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = New(instance.cfg, instance.metrics, logger.New(logger.Error))
	if err == nil {
		t.Fatal("ignored unknown state version")
	}
}

func TestPendingPayloadOmitsCredentials(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state")
	dig := &config.DigestConfig{Every: time.Hour, TopN: 1}

	target, err := broadcast.NewTelegramClient("private-token", "chat")
	if err != nil {
		t.Fatal(err)
	}

	instance := runner(t, path, target, dig)

	// A relative link may have inherited userinfo from the feed base URL.
	err = collect(t, instance, recentItem("link", "https://user:private-password@example.org/article"))
	if err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(path + deliverySuffix)
	if err != nil {
		t.Fatal(err)
	}

	if bytes.Contains(raw, []byte("private-")) || !bytes.Contains(raw, []byte("https://example.org/article")) {
		t.Fatal("snapshot must retain the story URL without credentials")
	}
}

func TestFlatLegacySnapshotWithQueue(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state")
	first := new(captureBroadcast)
	old := recentItem("legacy", storyBase)
	fresh := recentItem("fresh", storyBase+"2")
	flat := fmt.Appendf(nil, `{"cd69b81ea00cc2798797293cbc92d643":%q}`, time.Now().Format(time.RFC3339))

	err := os.WriteFile(path, flat, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	instance := runner(t, path, first, &config.DigestConfig{Every: time.Hour, TopN: 2})
	checkOldReader(t, path, first.Name(), "cd69b81ea00cc2798797293cbc92d643")

	err = collect(t, instance, old, fresh)
	if err != nil {
		t.Fatal(err)
	}

	closeRunner(t, instance)

	restarted := runner(t, path, first, nil)
	restarted.flushDigests(t.Context(), logger.New(logger.Error))

	err = collect(t, restarted, old, fresh)
	if err != nil || len(first.sent) != 1 || first.sent[0].Title != fresh.Title {
		t.Fatalf("migration replayed a legacy key: %v %v", first.sent, err)
	}
}

func TestRetryOnCachedFeed(t *testing.T) {
	t.Parallel()

	var conditional atomic.Bool

	body := rssFeedWith(rssItemXML("repeat", storyBase))

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if req.Header.Get("If-None-Match") != "" {
			conditional.Store(true)
			writer.WriteHeader(http.StatusNotModified)

			return
		}

		writer.Header().Set("ETag", `"one"`)
		_, _ = writer.Write([]byte(body))
	}))
	defer server.Close()

	target := new(failFirst)
	instance := runner(t, filepath.Join(t.TempDir(), "state"), target, nil)
	source := openSource()
	source.URL = server.URL
	instance.cfg.Apps[0].Sources = []*config.Source{source}

	for range 2 {
		instance.pollFeeds(t.Context(), logger.New(logger.Error))
	}

	if !conditional.Load() || len(target.sent) != 1 {
		t.Fatalf("conditional=%t, attempts=%d", conditional.Load(), len(target.sent))
	}
}

func TestLegacyAliasRollback(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state")
	target := new(captureBroadcast)
	base := hashStory(storyBase)
	old := time.Now().Add(-time.Hour)
	raw := fmt.Appendf(nil, `{"capture":{%q:%q}}`, base, old.Format(time.RFC3339))

	err := os.WriteFile(path, raw, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	first := runner(t, path, target, nil)
	checkOldReader(t, path, target.Name(), base)

	variant := recentItem("first ref", storyBase+"?ref=one")
	sendItems(t, first, target, openSource(), variant)
	closeRunner(t, first)
	checkOldReader(t, path, target.Name(), base)

	second := runner(t, path, target, nil)
	sendItems(t, second, target, openSource(), variant, recentItem("base", storyBase),
		recentItem("second ref", storyBase+"?ref=two"))
	closeRunner(t, second)

	third := runner(t, path, target, nil)
	sendItems(t, third, target, openSource(), variant, recentItem("base", storyBase),
		recentItem("third ref", storyBase+"?ref=three"))

	if len(target.sent) != 3 || target.sent[0].URL != storyBase || target.sent[2].Title != "third ref" {
		t.Fatalf("legacy alias consumed more than once or hid the base: %v", target.sent)
	}
}

func checkOldReader(t *testing.T, path, name, key string) {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var old map[string]map[string]time.Time

	err = json.Unmarshal(raw, &old)
	if err != nil || old[name][key].IsZero() {
		t.Fatalf("prior binary lost %s/%s: %v", name, key, err)
	}

	// The prior binary refreshed a seen hash and rewrote only nonempty
	// buckets. Re-upgrading must not turn a current hash into another alias.
	old[name][key] = time.Now()

	for bucket, values := range old {
		if len(values) == 0 {
			delete(old, bucket)
		}
	}

	err = storage.WriteSnapshot(path, old)
	if err != nil {
		t.Fatal(err)
	}
}

func TestRetryExpirySurvivesRestart(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		target := new(destination)
		target.name = "exhausted"
		target.err = context.DeadlineExceeded
		instance := runner(t, path, target, nil)
		item := recentItem("outage", storyBase)
		log := logger.New(logger.Error)

		err := collect(t, instance, item)
		if !errors.Is(err, target.err) {
			t.Fatal(err)
		}

		for idx, delay := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
			time.Sleep(time.Duration(delay)*time.Minute - time.Second)
			instance.flushDigests(t.Context(), log)

			if len(target.sent) != idx+1 {
				t.Fatal("retry before due time")
			}

			time.Sleep(time.Second)
			instance.flushDigests(t.Context(), log)
		}

		checkMetrics(t, instance, "mynews_delivery_failures_total 9", "mynews_delivery_retries_total 8",
			"mynews_delivery_terminal_drops_total 0", "mynews_queue_depth 1")

		time.Sleep(24*time.Hour - 183*time.Minute)

		restarted := runner(t, path, target, nil)
		restarted.flushDigests(t.Context(), log)

		checkMetrics(t, restarted, "mynews_delivery_terminal_drops_total 0", "mynews_queue_depth 0")

		sent, err := restarted.cfg.Store.KeyExists(target.name, hashStory(storyBase))
		if err != nil || sent {
			t.Fatal("exhausted delivery marked sent")
		}

		target.err = nil

		err = collect(t, restarted, recentItem("eligible again", storyBase))
		if err != nil || len(target.sent) != 10 || target.sent[9].Title != "eligible again" {
			t.Fatalf("expired work retried or suppressed a fresh occurrence: %v, %v", target.sent, err)
		}
	})
}

func TestUnattemptedExpirySurvivesRestart(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		target := new(destination)
		target.name = "outage"
		target.err = context.DeadlineExceeded
		instance := runner(t, path, target, nil)
		first := recentItem("first", storyBase)
		waiting := recentItem("waiting", storyBase+"2")

		err := collect(t, instance, first, waiting)
		if !errors.Is(err, target.err) || len(target.sent) != 1 {
			t.Fatalf("outage: sent=%v err=%v", target.sent, err)
		}

		time.Sleep(23 * time.Hour)

		second := runner(t, path, target, nil)
		checkMetrics(t, second, "mynews_queue_depth 2")
		closeRunner(t, second)
		time.Sleep(time.Hour)

		target.err = nil
		third := runner(t, path, target, nil)

		err = third.poll(t.Context(), logger.New(logger.Error))
		if err != nil || len(target.sent) != 1 {
			t.Fatalf("expired work sent: %v, %v", target.sent, err)
		}

		final := runner(t, path, target, nil)
		checkMetrics(t, final, "mynews_queue_depth 0")

		err = collect(t, final, recentItem("fresh", waiting.Link))
		if err != nil {
			t.Fatal(err)
		}

		if len(target.sent) != 2 || target.sent[1].Title != "fresh" {
			t.Fatalf("expired work suppressed fresh occurrence: %v", target.sent)
		}
	})
}

func TestBlockedDigestWinnersExpire(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		target := new(destination)
		target.name = "blocked-digest"
		target.err = context.DeadlineExceeded
		dig := &config.DigestConfig{Every: time.Hour, TopN: 2}
		instance := runner(t, path, target, dig)

		err := collect(t, instance, recentItem("first", storyBase), recentItem("second", storyBase+"2"))
		if err != nil {
			t.Fatal(err)
		}

		time.Sleep(time.Hour)
		instance.flushDigests(t.Context(), logger.New(logger.Error))
		checkMetrics(t, instance, "mynews_queue_depth 2")
		closeRunner(t, instance)

		time.Sleep(24 * time.Hour)

		target.err = nil
		restarted := runner(t, path, target, dig)
		restarted.flushDigests(t.Context(), logger.New(logger.Error))

		if len(target.sent) != 1 {
			t.Fatalf("sent stale digest winners: %v", target.sent)
		}
	})
}

func TestLegacyRetrySnapshot(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state")
	raw := `{"version":1,"targets":{"legacy":{"retries":[
		{"entry":{"storyID":"old","published":"2020-01-01T00:00:00Z"},"failures":1,"after":"2020-01-01T00:01:00Z"},
		{"entry":{"storyID":"waiting","published":"2020-01-01T00:00:00Z","story":{"title":"waiting"}},"failures":0}
	]}}}`

	err := os.WriteFile(path+deliverySuffix, []byte(raw), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	target := new(destination)
	target.name = "legacy"
	instance := runner(t, path, target, nil)
	instance.flushDigests(t.Context(), logger.New(logger.Error))

	if len(target.sent) != 1 || target.sent[0].Title != "waiting" {
		t.Fatalf("legacy queue: %v", target.sent)
	}
}

func TestRecoveryYieldsToHealthyDigest(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		target := new(destination)
		target.name = "recovering"
		target.err = context.DeadlineExceeded
		instance := runner(t, filepath.Join(t.TempDir(), "state"), target, nil)
		healthy := new(captureBroadcast)
		dig := &config.DigestConfig{Every: time.Minute, TopN: 10}
		instance.cfg.Apps = append(instance.cfg.Apps, config.App{Broadcast: healthy, Sources: nil, Digest: dig})
		instance.digests = append(instance.digests, newDigest(dig, healthy, time.Now()))
		log := logger.New(logger.Error)

		items := make([]parser.Item, 0, 12)

		for idx := range 12 {
			item := recentItem(strconv.Itoa(idx), fmt.Sprintf("%s/%d", storyBase, idx))
			item.PublishedAtParsed = time.Now().Add(time.Duration(idx) * time.Second)
			items = append(items, item)
		}

		routes := []subscription{{app: 0, source: openSource()}, {app: 1, source: openSource()}}
		instance.dispatch(t.Context(), routes, items, log)

		target.err = nil

		time.Sleep(time.Minute)
		instance.flushDigests(t.Context(), log)

		if len(target.sent) != 9 || len(healthy.sent) != 10 || healthy.sent[9].Title != "2" {
			t.Fatalf("recovery attempts=%d healthy digest=%v", len(target.sent)-1, healthy.sent)
		}

		err := collect(t, instance, recentItem("last", storyBase))
		if err != nil || len(target.sent) != 9 {
			t.Fatalf("fresh story bypassed backlog: %v, %v", target.sent, err)
		}

		instance.flushDigests(t.Context(), log)

		if len(target.sent) != 14 || target.sent[9].Title != "8" || target.sent[13].Title != "last" {
			t.Fatalf("recovery order: %v", target.sent)
		}
	})
}

func TestBackpressure(t *testing.T) {
	t.Parallel()

	target := new(destination)
	target.name = "blocked"
	target.err = context.DeadlineExceeded
	path := filepath.Join(t.TempDir(), "state")
	instance := runner(t, path, target, nil)

	items := make([]parser.Item, 0, 259)

	for idx := range 259 {
		items = append(items, recentItem("blocked", fmt.Sprintf("%s/%d", storyBase, idx)))
	}

	log := logger.New(logger.Error)

	err := instance.broadcastFeed(t.Context(), target, nil, items, openSource(), log)
	if !errors.Is(err, errBackpressure) || len(target.sent) != 1 {
		t.Fatalf("expected backpressure, attempts=%d", len(target.sent))
	}

	checkMetrics(t, instance, `mynews_items_skipped_total{reason="backpressure"} 3`, "mynews_queue_depth 256")
	restarted := runner(t, path, target, &config.DigestConfig{Every: time.Nanosecond, TopN: 1})

	queue := restarted.queue(target.name)
	if len(queue.Retries) != 256 || queue.Retries[0].Entry.Story.URL != items[0].Link || queue.Retries[255].Failures != 0 {
		t.Fatal("evicted an existing retry")
	}

	err = collect(t, restarted, items[256])
	if err != nil {
		t.Fatal(err)
	}

	restarted.flushDigests(t.Context(), log)
	checkMetrics(t, restarted, "mynews_digests_held_total 1", "mynews_queue_depth 257")

	if len(queue.Ready) != 1 || len(target.sent) != 1 {
		t.Fatal("lost digest or attempted a send during cooldown")
	}
}

func TestDeliveryWriteFailureStopsBeforeSend(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state")
	target := new(captureBroadcast)
	instance := runner(t, path, target, nil)

	err := os.Mkdir(path+deliverySuffix, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = collect(t, instance, recentItem("blocked", storyBase))
	if err == nil || len(target.sent) != 0 {
		t.Fatalf("sent without a checkpoint: %v %v", target.sent, err)
	}

	if instance.Close() == nil {
		t.Fatal("lost shutdown persistence error")
	}
}

type shortWebhook struct{ *broadcast.Webhook }

func (w shortWebhook) Send(ctx context.Context, message broadcast.Story) error {
	ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()

	err := w.Webhook.Send(ctx, message)
	if err != nil {
		return fmt.Errorf("test webhook: %w", err)
	}

	return nil
}

func TestWebhookCooldown(t *testing.T) {
	t.Parallel()

	for _, status := range []int{0, http.StatusTooManyRequests, http.StatusBadGateway} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()

			var calls atomic.Int32

			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				calls.Add(1)

				if status == 0 {
					_ = request.Body.Close()
					<-request.Context().Done()

					return
				}

				writer.WriteHeader(status)
			}))
			defer server.Close()

			client, err := broadcast.NewWebhookClient(server.URL)
			if err != nil {
				t.Fatal(err)
			}

			path := filepath.Join(t.TempDir(), "state")
			target := shortWebhook{client}
			healthy := new(captureBroadcast)
			items := []parser.Item{recentItem("a", storyBase), recentItem("b", storyBase+"2"), recentItem("c", storyBase+"3")}
			routes := []subscription{{app: 0, source: openSource()}, {app: 1, source: openSource()}}

			for idx := range 2 {
				instance := runner(t, path, target, nil)
				instance.cfg.Apps = append(instance.cfg.Apps, config.App{Broadcast: healthy, Sources: nil, Digest: nil})
				instance.digests = append(instance.digests, nil)
				instance.flushDigests(t.Context(), logger.New(logger.Error))
				instance.dispatch(t.Context(), routes, items[:idx+2], logger.New(logger.Error))

				if calls.Load() != 1 || len(healthy.sent) != idx+2 {
					t.Fatalf("outage calls=%d healthy=%v", calls.Load(), healthy.sent)
				}
			}
		})
	}
}

func TestCooldownStopsRetryFlush(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		target := new(destination)
		target.name = "cooldown"
		target.err = context.DeadlineExceeded
		path := filepath.Join(t.TempDir(), "state")
		instance := runner(t, path, target, nil)

		err := collect(t, instance, recentItem("a", storyBase), recentItem("b", storyBase+"2"))
		if !errors.Is(err, target.err) {
			t.Fatal(err)
		}

		time.Sleep(time.Minute)

		second := runner(t, path, target, nil)
		second.flushDigests(t.Context(), logger.New(logger.Error))

		if len(target.sent) != 2 || target.sent[1].Title != "a" {
			t.Fatalf("retry storm: %v", target.sent)
		}

		target.err = nil

		time.Sleep(2 * time.Minute)
		second.flushDigests(t.Context(), logger.New(logger.Error))
		checkMetrics(t, second, "mynews_delivery_retries_total 2", "mynews_queue_depth 0")

		if len(target.sent) != 4 || target.sent[3].Title != "b" {
			t.Fatalf("missing unattempted story: %v", target.sent)
		}
	})
}

func TestPendingVariants(t *testing.T) {
	t.Parallel()

	const winner = "winner"

	target := new(captureBroadcast)
	instance := runner(t, filepath.Join(t.TempDir(), "state"), target,
		&config.DigestConfig{Every: time.Nanosecond, TopN: 1})
	instance.cfg.Scoring = new(config.ScoringConfig)
	instance.scorer = fakeScorer{interests: []string{winner}}

	better := recentItem(winner, storyBase)
	better.PublishedAtParsed = better.PublishedAtParsed.Add(-time.Minute)

	err := collect(t, instance, recentItem("first", storyBase), better)
	if err != nil {
		t.Fatal(err)
	}

	instance.scorer = new(failingScorer)
	instance.cfg.ScoringErrorPolicy = config.Reject

	err = collect(t, instance, recentItem("rejected variant", storyBase))
	if err != nil {
		t.Fatal(err)
	}

	instance.flushDigests(t.Context(), logger.New(logger.Error))

	if len(target.sent) != 1 || target.sent[0].Title != winner {
		t.Fatalf("pending winner lost: %v", target.sent)
	}
}

func TestStaleQueueChecksSentKeys(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state")
	target := new(destination)
	target.name = "stale"
	target.err = context.DeadlineExceeded
	instance := runner(t, path, target, nil)

	err := collect(t, instance, recentItem("sent", storyBase))
	if !errors.Is(err, target.err) {
		t.Fatal(err)
	}

	// Simulate a crash after a successful retry committed its dedup key but
	// before the sidecar was replaced.
	err = instance.cfg.Store.PutKey(target.name, hashStory(storyBase))
	if err != nil {
		t.Fatal(err)
	}

	err = instance.cfg.Store.DumpToFile(path)
	if err != nil {
		t.Fatal(err)
	}

	restarted := runner(t, path, target, nil)
	restarted.queue(target.name).Retries[0].After = time.Now()
	restarted.flushDigests(t.Context(), logger.New(logger.Error))

	if len(target.sent) != 1 || len(restarted.queue(target.name).Retries) != 0 {
		t.Fatal("stale queue replayed a sent story")
	}
}

func TestDigestRetryNotRankedAgain(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		target := new(failFirst)
		dig := &config.DigestConfig{Every: time.Hour, TopN: 1}
		first := runner(t, path, target, dig)
		item := recentItem("retry me", storyBase)
		log := logger.New(logger.Error)

		err := collect(t, first, item)
		if err != nil {
			t.Fatal(err)
		}

		time.Sleep(time.Hour)
		first.flushDigests(t.Context(), log)

		second := runner(t, path, target, dig)

		err = collect(t, second, item, recentItem("newer", storyBase+"2"))
		if err != nil {
			t.Fatal(err)
		}

		time.Sleep(time.Minute)
		second.flushDigests(t.Context(), log)

		if len(target.sent) != 2 || target.sent[1].Title != item.Title {
			t.Fatalf("lost retry to ranking: %v", target.sent)
		}

		time.Sleep(time.Hour)
		second.flushDigests(t.Context(), log)

		if len(target.sent) != 3 || target.sent[2].Title != "newer" {
			t.Fatalf("unexpected second window: %v", target.sent)
		}
	})
}

type articleScorer struct{ fakeScorer }

func (articleScorer) Summarize(_ context.Context, _, text string) (string, error) {
	return "summary " + text, nil
}

func mirrorCandidates(t *testing.T, instance *News, items []parser.Item) {
	t.Helper()

	mirror := feed.NewPrivate(netip.MustParseAddr("127.0.0.1"), 8800)
	instance.cfg.Feed = mirror

	err := mirror.Restore(filepath.Join(t.TempDir(), "mirror.json"))
	if err != nil {
		t.Fatal(err)
	}

	sendItems(t, instance, mirror, openSource(), items...)

	if instance.metrics.Delivered.Load() != int64(len(items)) {
		t.Fatal("expected every story in the mirror")
	}
}

func TestDigestFetchesOnlyWinners(t *testing.T) {
	t.Parallel()

	target := new(captureBroadcast)
	dig := &config.DigestConfig{Every: time.Nanosecond, TopN: 2}
	instance := runner(t, filepath.Join(t.TempDir(), "state"), target, dig)
	instance.cfg.Scoring = new(config.ScoringConfig)
	instance.cfg.Scoring.SummarizeArticles = true
	instance.scorer = articleScorer{fakeScorer{interests: []string{"winner"}}}

	var fetched []string

	instance.fetchArticle = func(_ context.Context, url string) (string, error) {
		fetched = append(fetched, url)

		return "body", nil
	}

	described := recentItem("winner with description", storyBase+"2")
	described.Description = htmlDescription

	items := []parser.Item{recentItem("loser", storyBase), recentItem("winner", storyBase+"1"), described}
	mirrorCandidates(t, instance, items)

	err := collect(t, instance, items...)
	if err != nil || len(fetched) != 0 {
		t.Fatalf("premature article request %v: %v", fetched, err)
	}

	instance.flushDigests(t.Context(), logger.New(logger.Error))

	if len(fetched) != 1 || fetched[0] != storyBase+"1" || len(target.sent) != 2 {
		t.Fatalf("fetches %v, sent %v", fetched, target.sent)
	}

	for _, story := range target.sent {
		if story.Summary != "summary body" && story.Summary != plainDescription {
			t.Fatalf("wrong summary: %v", story)
		}
	}
}

func TestRunRecoversCanceledSendWithoutFeed(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	path := filepath.Join(t.TempDir(), "state")
	target := new(destination)
	target.name = "shutdown"
	target.err = context.Canceled
	target.cancel = cancel
	dig := &config.DigestConfig{Every: time.Nanosecond, TopN: 1}
	first := runner(t, path, target, dig)

	err := collect(t, first, recentItem("interrupted", storyBase))
	if err != nil {
		t.Fatal(err)
	}

	err = first.Run(ctx, logger.New(logger.Error))
	if err != nil {
		t.Fatal(err)
	}

	closeRunner(t, first)

	target.cancel = nil
	target.err = nil
	second := runner(t, path, target, nil)
	second.flushDigests(t.Context(), logger.New(logger.Error))

	if len(target.sent) != 2 || target.sent[0] != target.sent[1] {
		t.Fatalf("interrupted payload not preserved: %v", target.sent)
	}
}
