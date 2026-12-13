//nolint:testpackage // exercises unexported helpers (normalizeURL, cleanSummary)
package news

import (
	"context"
	"errors"
	"fmt"
	"mynews/internal/pkg/broadcast"
	"mynews/internal/pkg/config"
	"mynews/internal/pkg/logger"
	"mynews/internal/pkg/parser"
	"mynews/internal/pkg/storage"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const aiKeyword = "ai"

const storyBase = "https://example.com/a"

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

func sendItems(t *testing.T, n *News, target *captureBroadcast, source *config.Source, items ...parser.Item) {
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
