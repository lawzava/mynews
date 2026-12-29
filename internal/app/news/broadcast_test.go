//nolint:testpackage // exercises unexported helpers (normalizeURL, cleanSummary)
package news

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mynews/internal/pkg/broadcast"
	"mynews/internal/pkg/config"
	"mynews/internal/pkg/feed"
	"mynews/internal/pkg/logger"
	"mynews/internal/pkg/parser"
	"mynews/internal/pkg/storage"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const aiKeyword = "ai"

const storyBase = "https://example.com/a"

const articlePath = "/article"

type failFirst struct {
	captureBroadcast

	cancel    context.CancelFunc
	permanent bool
}

func (f *failFirst) Send(_ context.Context, message broadcast.Story) error {
	f.sent = append(f.sent, message)
	if len(f.sent) != 1 {
		return nil
	}

	if f.cancel != nil {
		f.cancel()
	}

	if f.permanent {
		return &broadcast.PermanentError{Err: context.DeadlineExceeded}
	}

	return context.DeadlineExceeded
}

func TestImmediateFailure(t *testing.T) {
	t.Parallel()

	news := newTestNews(nil, 0)
	target := new(failFirst)
	target.permanent = true
	items := []parser.Item{recentItem("a", storyBase), recentItem("b", storyBase+"b")}
	log := logger.New(logger.Error)
	news.cfg.SleepDurationBetweenBroadcasts = time.Millisecond
	start := time.Now()

	err := news.broadcastFeed(t.Context(), target, nil, items, openSource(), log)
	if !errors.Is(err, context.DeadlineExceeded) || len(target.sent) != 2 || time.Since(start) < 2*time.Millisecond {
		t.Fatalf("expected two throttled attempts and first error: %v, %v", target.sent, err)
	}

	news.flushTarget(t.Context(), target, nil, log)

	err = news.broadcastFeed(t.Context(), target, nil, items, openSource(), log)
	if err != nil || len(target.sent) != 2 || target.sent[1].URL != storyBase+"b" {
		t.Fatalf("permanent failure blocked or retried: %v, %v", target.sent, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	target = new(failFirst)
	target.cancel = cancel
	news.cfg.Store = storage.New()

	err = news.broadcastFeed(ctx, target, nil, items, openSource(), log)
	if !errors.Is(err, context.DeadlineExceeded) || len(target.sent) != 1 {
		t.Fatalf("continued after cancellation: %v, %v", target.sent, err)
	}
}

func sendItems(t *testing.T, n *News, target broadcast.Broadcast, source *config.Source, items ...parser.Item) {
	t.Helper()

	err := n.broadcastFeed(t.Context(), target, nil, items, source, logger.New(logger.Error))
	if err != nil {
		t.Fatal(err)
	}
}

func TestSourceTracking(t *testing.T) {
	t.Parallel()

	news := newTestNews(nil, 0)
	target := new(captureBroadcast)
	source := openSource()
	source.ExtraTrackingParams = []string{"ref"}
	base := recentItem("a", storyBase)
	variant := recentItem("b", storyBase+"?Ref=1")
	sendItems(t, &news, target, source, base, variant)

	if len(target.sent) != 1 {
		t.Fatal("configured ref should be ignored")
	}

	source = openSource()
	sendItems(t, &news, target, source, variant)
	source.StatusPage = true
	base.PublishedAt = "yesterday"
	sendItems(t, &news, target, source, base, base)
	base.PublishedAt = "today"
	sendItems(t, &news, target, source, base)

	if len(target.sent) != 4 {
		t.Fatalf("expected ref and both status changes: %v", target.sent)
	}
}

type hostedFixture struct {
	news *News
	path string
}

func hostedNews(t *testing.T) hostedFixture {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "feed.json")
	target := new(feed.Feed)

	err := target.Restore(path)
	if err != nil {
		t.Fatal(err)
	}

	news := runner(t, filepath.Join(dir, "state"), target, nil)
	news.cfg.Feed = target

	return hostedFixture{news: news, path: path}
}

func TestFeedDelivery(t *testing.T) {
	t.Parallel()

	fixture := hostedNews(t)
	news := fixture.news
	source := openSource()
	source.MustIncludeKeywords = []string{aiKeyword}
	source.URL = "https://example.com/private-feed?token=private"
	item := recentItem("AI launch", storyBase)
	items := []parser.Item{recentItem("excluded", storyBase+"b"), recentItem("AI link", source.URL+"#post"), item, item}

	sendItems(t, news, news.cfg.Feed, source, items...)

	data, err := os.ReadFile(fixture.path)
	if err != nil {
		t.Fatal(err)
	}

	var doc feed.Document

	err = json.Unmarshal(data, &doc)
	if err != nil || len(doc.Items) != 1 || doc.Items[0].ID != storyKeys(&item, source).current ||
		!doc.Items[0].PublishedAt.Equal(item.PublishedAtParsed) || strings.Contains(string(data), source.URL) {
		t.Fatalf("unexpected published data: %s (%v)", data, err)
	}
}

func TestPublicStoryIdentity(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, rssFeedWith(rssItemXML("Status", articlePath)))
	}))
	defer server.Close()

	source := openSource()
	source.StatusPage = true
	source.URL = strings.Replace(server.URL, "://", "://reader:password@", 1) + "/rss"

	items, err := parser.ParseURL(t.Context(), source.URL)
	if err != nil || len(items) != 1 || !strings.Contains(items[0].Link, "reader:password@") {
		t.Fatalf("expected one relative link with inherited userinfo: %v", err)
	}

	fixture := hostedNews(t)
	news := fixture.news
	original := items[0]
	sendItems(t, news, news.cfg.Feed, source, items...)

	want := hashStory(original.PublishedAt + server.URL + articlePath)

	data, err := os.ReadFile(fixture.path)
	if err != nil || !strings.Contains(string(data), want) || items[0] != original {
		t.Fatalf("wrong public ID or mutated source item: %s (%v)", data, err)
	}

	target := new(captureBroadcast)
	sendItems(t, news, target, source, items...)

	sent, err := news.cfg.Store.KeyExists(target.Name(), storyKeys(&original, source).current)
	if err != nil || !sent {
		t.Fatalf("other target lost its original identity: %v", err)
	}
}

func TestRedirectedFeedLink(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(writer, r, "/signed?token=private", http.StatusFound)

			return
		}

		_, _ = fmt.Fprint(writer, rssFeedWith(rssItemXML("Self", "#entry")+rssItemXML("Public", articlePath)))
	}))
	defer server.Close()

	source := openSource()
	source.URL = server.URL

	items, err := parser.ParseURL(t.Context(), source.URL)
	if err != nil || len(items) != 2 || items[0].Link != server.URL+"/signed?token=private#entry" {
		t.Fatalf("expected resolved feed fragment and article: %v", err)
	}

	fixture := hostedNews(t)
	news := fixture.news
	sendItems(t, news, news.cfg.Feed, source, items...)

	data, err := os.ReadFile(fixture.path)
	if err != nil || strings.Contains(string(data), "private") || !strings.Contains(string(data), articlePath) {
		t.Fatalf("expected only the article after redirect: %v", err)
	}
}

func TestFeedFuturePublication(t *testing.T) {
	t.Parallel()

	fixture := hostedNews(t)
	news := fixture.news
	source := openSource()
	future := recentItem("Future", storyBase)
	future.PublishedAtParsed = time.Now().AddDate(10, 0, 0)
	corrected := recentItem("Corrected", storyBase)
	corrected.PublishedAtParsed = time.Now().Add(time.Minute)
	sendItems(t, news, news.cfg.Feed, source, future, corrected)

	data, err := os.ReadFile(fixture.path)
	if err != nil || !strings.Contains(string(data), corrected.Title) || strings.Contains(string(data), future.Title) {
		t.Fatalf("future story displaced or marked the corrected story seen: %s (%v)", data, err)
	}

	target := new(captureBroadcast)
	sendItems(t, news, target, source, future)

	if len(target.sent) != 1 {
		t.Fatal("future date filter affected another target")
	}
}

func TestLinklessIdentity(t *testing.T) {
	t.Parallel()

	news := newTestNews(nil, 0)
	target := new(captureBroadcast)
	source := openSource()
	first := recentItem("one", "")
	second := first
	second.Title = "two"
	third := first
	third.PublishedAtParsed = first.PublishedAtParsed.Add(time.Minute)
	guid := first
	guid.ID = "123"
	edit := second
	edit.ID = guid.ID
	another := first
	another.ID = "456"

	sendItems(t, &news, target, source, first, second, third, first, guid, edit, another)

	source.URL = storyBase
	sendItems(t, &news, target, source, first, guid)

	if len(target.sent) != 7 {
		t.Fatalf("want 7 source-scoped items: %v", target.sent)
	}
}

func TestLegacyIdentity(t *testing.T) {
	t.Parallel()

	for _, first := range []string{"", "?ref=1"} {
		t.Run(first, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "state")

			const snapshot = `{"capture":{"cd69b81ea00cc2798797293cbc92d643":%q,"d41d8cd98f00b204e9800998ecf8427e":%[1]q}}`

			err := os.WriteFile(path, fmt.Appendf(nil, snapshot, time.Now().Format(time.RFC3339)), 0o600)
			if err != nil {
				t.Fatal(err)
			}

			checkIdentityRestart(t, first, path)
		})
	}
}

func checkIdentityRestart(t *testing.T, first, path string) {
	t.Helper()

	news := newTestNews(nil, 0)
	target := new(captureBroadcast)
	source := openSource()
	items := []parser.Item{
		recentItem("first", storyBase+first), recentItem("base", storyBase),
		recentItem("ref1", storyBase+"?ref=1"), recentItem("ref2", storyBase+"?ref=2"),
		recentItem("source", storyBase+"?source=1"), recentItem("empty", ""),
	}

	for round, want := range []int{0, 4, 5} {
		news.cfg.Store = storage.New()

		err := news.cfg.Store.RecoverFromFile(path, logger.New(logger.Error), target.Name())
		if err != nil {
			t.Fatal(err)
		}

		if round > 0 {
			sendItems(t, &news, target, source, items...)
		}

		if len(target.sent) != want {
			t.Fatalf("round %d: want %d sends, got %v", round, want, target.sent)
		}

		err = news.cfg.Store.DumpToFile(path)
		if err != nil {
			t.Fatal(err)
		}

		if round == 1 {
			items = append(items, recentItem("ref3", storyBase+"?ref=3"))
		}
	}
}

func TestRollingCutoff(t *testing.T) {
	t.Parallel()

	now := time.Now()
	item := recentItem("Title", "https://example.org")
	item.PublishedAtParsed = now.Add(-time.Minute)
	source := openSource()
	source.IgnoreStoriesBefore = time.Time{}
	source.StoryWindow = time.Hour

	if !storyPassesRequiredFiltersAt(&item, source, now) ||
		storyPassesRequiredFiltersAt(&item, source, now.Add(time.Hour)) {
		t.Fatal("duration cutoff did not move with evaluation time")
	}

	source.StoryWindow = 0
	source.IgnoreStoriesBefore = now.Add(-time.Hour)

	if !storyPassesRequiredFiltersAt(&item, source, now.Add(time.Hour)) {
		t.Fatal("absolute cutoff moved with evaluation time")
	}
}

func TestKeywordNormalization(t *testing.T) {
	t.Parallel()

	for _, words := range []bool{false, true} {
		if !sourceIncludesKeywords("Linux kernel", []string{" LiNuX "}, words) ||
			sourceIncludesKeywords("Linux kernel", []string{"", " "}, words) {
			t.Errorf("incorrect keyword normalization (words=%v)", words)
		}
	}
}

func TestStoryMatchesConfigWholeWordKeywords(t *testing.T) {
	t.Parallel()

	source := &config.Source{ //nolint:exhaustruct // only matching fields matter
		IgnoreStoriesBefore:  time.Now().Add(-time.Hour),
		MustIncludeKeywords:  []string{aiKeyword},
		MatchKeywordsAsWords: true,
	}

	tests := []struct {
		title string
		want  bool
	}{
		{title: "AI Chip Architectures", want: true},
		{title: "Building an AI-powered assistant", want: true},
		{title: "FDA clears blood test to aid evaluation", want: false},
		{title: "Repair rules take effect", want: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.title, func(t *testing.T) {
			t.Parallel()

			story := parser.Item{ //nolint:exhaustruct // matching uses title and parsed time
				Title:             testCase.title,
				PublishedAtParsed: time.Now(),
			}

			if got := storyMatchesConfig(&story, source); got != testCase.want {
				t.Errorf("storyMatchesConfig(%q) = %t, want %t", testCase.title, got, testCase.want)
			}
		})
	}
}

func TestNormalizeURL(t *testing.T) {
	t.Parallel()

	const baseURL = "https://example.com/a"

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"strips utm params", baseURL + "?utm_source=x&utm_medium=y", baseURL},
		{"strips fbclid", baseURL + "?fbclid=abc", baseURL},
		{"keeps content params", baseURL + "?id=42", baseURL + "?id=42"},
		{"drops fragment", baseURL + "#section", baseURL},
		{"lowercases host", "https://Example.COM/a", baseURL},
		{"mixed", "https://EX.com/p?id=1&utm_campaign=z#f", "https://ex.com/p?id=1"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := normalizeURL(testCase.input)
			if got != testCase.want {
				t.Errorf("normalizeURL(%q) = %q, want %q", testCase.input, got, testCase.want)
			}
		})
	}
}

func TestCleanSummary(t *testing.T) {
	t.Parallel()

	got := cleanSummary("<p>Hello &amp; <b>world</b></p>\n  of  news")

	want := "Hello & world of news"
	if got != want {
		t.Errorf("cleanSummary() = %q, want %q", got, want)
	}
}

func TestCleanSummaryStripsAggregatorBoilerplate(t *testing.T) {
	t.Parallel()

	// A typical hnrss description: it must not leak the comments link, points,
	// comment count, or that it came from HackerNews.
	raw := "A real summary sentence. " +
		"Article URL: https://example.com/a " +
		"Comments URL: https://news.ycombinator.com/item?id=123 " +
		"Points: 42 # Comments: 7"

	got := cleanSummary(raw)

	if got != "A real summary sentence." {
		t.Errorf("cleanSummary() = %q, want only the real sentence", got)
	}

	for _, leak := range []string{hnHost, "Points", "Comments URL", "# Comments"} {
		if strings.Contains(got, leak) {
			t.Errorf("summary leaks %q: %q", leak, got)
		}
	}
}
