//nolint:testpackage // exercises unexported pollFeeds and News internals
package news

import (
	"context"
	"fmt"
	"io"
	"mynews/internal/pkg/config"
	"mynews/internal/pkg/feed"
	"mynews/internal/pkg/logger"
	"mynews/internal/pkg/metrics"
	"mynews/internal/pkg/storage"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// feedServer serves an RSS feed whose item set can be swapped between requests,
// simulating a real feed where stories drop out of a fetch and reappear later.
type feedServer struct {
	mutex sync.Mutex
	body  string
}

func (f *feedServer) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	_, _ = w.Write([]byte(f.body))
}

func (f *feedServer) setBody(body string) {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	f.body = body
}

func rssFeedWith(items string) string {
	return `<?xml version="1.0"?><rss version="2.0"><channel><title>t</title>` + items + `</channel></rss>`
}

func rssItemXML(title, link string) string {
	return fmt.Sprintf(`<item><title>%s</title><link>%s</link><pubDate>%s</pubDate></item>`,
		title, link, time.Now().UTC().Format(time.RFC1123Z))
}

func listenForTest(t *testing.T, address string) net.Listener {
	t.Helper()

	var listenCfg net.ListenConfig

	listener, err := listenCfg.Listen(t.Context(), "tcp", address)
	if err != nil {
		t.Fatal(err)
	}

	return listener
}

const localBind = "127.0.0.1:0"

func dualFeed(t *testing.T, address, public string) *News {
	t.Helper()

	bind := netip.MustParseAddrPort(address)
	target := feed.NewPrivate(bind.Addr(), bind.Port())
	news := runner(t, filepath.Join(t.TempDir(), "state"), target, nil)
	t.Cleanup(func() { closeRunner(t, news) })

	news.cfg.Feed, news.cfg.FeedAddr = target, address
	news.cfg.PublicFeed, news.cfg.PublicFeedAddr = target.EnablePublic(netip.Addr{}), public

	err := target.Restore(filepath.Join(t.TempDir(), "mirror"))
	if err != nil {
		t.Fatal(err)
	}

	return news
}

func TestPublicBindFailure(t *testing.T) {
	t.Parallel()

	private := listenForTest(t, localBind)

	public := listenForTest(t, localBind)
	defer func() { _ = public.Close() }()

	address := private.Addr().String()
	news := dualFeed(t, address, public.Addr().String())

	var polled atomic.Bool

	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		polled.Store(true)
	}))
	defer upstream.Close()

	source := openSource()
	source.URL = upstream.URL
	news.cfg.Apps[0].Sources = []*config.Source{source}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	_ = private.Close()

	err := news.Run(ctx, logger.New(logger.Error))
	if err == nil || polled.Load() {
		t.Fatalf("expected failure before polling: %v", err)
	}

	_ = listenForTest(t, address).Close()
}

func TestHostedFeedLifecycle(t *testing.T) {
	t.Parallel()

	listener := listenForTest(t, localBind)
	news := hostedNews(t).news
	news.cfg.FeedAddr = listener.Addr().String()
	checkLifecycle(t, news, listener)
}

func TestPublicFeedLifecycle(t *testing.T) {
	t.Parallel()

	private := listenForTest(t, localBind)
	public := listenForTest(t, localBind)
	news := dualFeed(t, private.Addr().String(), public.Addr().String())
	checkLifecycle(t, news, private, public)
}

func checkLifecycle(t *testing.T, news *News, listeners ...net.Listener) {
	t.Helper()

	started := make(chan struct{}, 1)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		started <- struct{}{}

		_, _ = fmt.Fprint(w, rssFeedWith(""))
	}))
	defer upstream.Close()

	source := openSource()
	source.URL = upstream.URL
	news.cfg.Apps[0].Sources = []*config.Source{source}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)

	for _, listener := range listeners {
		_ = listener.Close()
	}

	go func() { done <- news.Run(ctx, logger.New(logger.Error)) }()

	select {
	case <-started:
		for _, listener := range listeners {
			checkHostedResponse(t, listener.Addr().String())
		}

	case err := <-done:
		t.Fatalf("run stopped before polling: %v", err)
	}

	cancel()

	err := <-done
	if err != nil {
		t.Fatal(err)
	}

	// A second bind proves the server released its listener.
	for _, listener := range listeners {
		_ = listenForTest(t, listener.Addr().String()).Close()
	}
}

func checkHostedResponse(t *testing.T, address string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/feed.json", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()

	body, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusOK || string(body) != `{"version":1,"items":[]}` {
		t.Fatalf("feed: %s (%v)", body, err)
	}
}

// TestStoryAbsentForOneCycleIsNotRebroadcast reproduces the "same stories over
// and over" bug: a story that is missing from a single fetch (feed jitter, a
// rotating front-page window, load-balanced caches) and then reappears must not
// be broadcast a second time.
func TestStoryAbsentForOneCycleIsNotRebroadcast(t *testing.T) {
	t.Parallel()

	storyItem := rssItemXML("Hello story", "https://ex.com/hello")

	server := &feedServer{mutex: sync.Mutex{}, body: rssFeedWith(storyItem)}
	testServer := httptest.NewServer(server)

	defer testServer.Close()

	news := News{ //nolint:exhaustruct // scoring and digests are not exercised here
		cfg:     &config.Config{Store: storage.New()}, //nolint:exhaustruct // only the store is needed
		metrics: metrics.New(time.Hour),
	}

	capture := &captureBroadcast{sent: nil}
	app := config.App{
		Sources: []*config.Source{
			{
				URL:                 testServer.URL,
				IgnoreStoriesBefore: time.Now().Add(-time.Hour),
			},
		},
		Broadcast: capture,
		Digest:    nil,
	}

	ctx := context.Background()
	log := logger.New(logger.Error)

	// Cycle 1: the story is in the feed and is broadcast.
	news.cfg.Apps = []config.App{app}
	news.digests = []*digest{nil}
	news.pollFeeds(ctx, log)

	// Cycle 2: the story momentarily drops out of the feed.
	server.setBody(rssFeedWith(""))
	time.Sleep(2 * time.Millisecond) // ensure the cycle boundary has a later timestamp

	news.pollFeeds(ctx, log)

	// Cycle 3: the story reappears.
	server.setBody(rssFeedWith(storyItem))
	time.Sleep(2 * time.Millisecond)

	news.pollFeeds(ctx, log)

	if len(capture.sent) != 1 {
		t.Fatalf("story was broadcast %d times, want exactly 1", len(capture.sent))
	}
}

// TestDigestStoryAbsentForOneCycleIsNotRebroadcast pins the same guarantee for
// digest mode, where a story is marked sent only when the digest flushes rather
// than when it is first seen.
func TestDigestStoryAbsentForOneCycleIsNotRebroadcast(t *testing.T) {
	t.Parallel()

	storyItem := rssItemXML("Hello story", "https://ex.com/hello")

	server := &feedServer{mutex: sync.Mutex{}, body: rssFeedWith(storyItem)}
	testServer := httptest.NewServer(server)

	defer testServer.Close()

	capture := &captureBroadcast{sent: nil}

	// A nanosecond interval makes the digest due on every flushDigests call.
	dig := newDigest(&config.DigestConfig{Every: time.Nanosecond, TopN: 10}, capture, time.Now())

	news := News{ //nolint:exhaustruct // scoring is not exercised here
		cfg:     &config.Config{Store: storage.New()}, //nolint:exhaustruct // only the store is needed
		metrics: metrics.New(time.Hour),
		digests: []*digest{dig},
	}

	app := config.App{
		Sources: []*config.Source{
			{
				URL:                 testServer.URL,
				IgnoreStoriesBefore: time.Now().Add(-time.Hour),
			},
		},
		Broadcast: capture,
		Digest:    &config.DigestConfig{Every: time.Nanosecond, TopN: 10},
	}

	ctx := context.Background()
	log := logger.New(logger.Error)

	// Cycle 1: the story is buffered, then sent when the digest flushes.
	news.cfg.Apps = []config.App{app}
	news.pollFeeds(ctx, log)
	news.flushDigests(ctx, log)

	// Cycle 2: the story momentarily drops out of the feed.
	server.setBody(rssFeedWith(""))
	time.Sleep(2 * time.Millisecond) // ensure the cycle boundary has a later timestamp

	news.pollFeeds(ctx, log)
	news.flushDigests(ctx, log)

	// Cycle 3: the story reappears.
	server.setBody(rssFeedWith(storyItem))
	time.Sleep(2 * time.Millisecond)

	news.pollFeeds(ctx, log)
	news.flushDigests(ctx, log)

	if len(capture.sent) != 1 {
		t.Fatalf("story was broadcast %d times across digests, want exactly 1", len(capture.sent))
	}
}
