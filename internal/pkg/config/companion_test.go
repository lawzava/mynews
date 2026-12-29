//nolint:testpackage // exercise the configuration boundary before starting a runner
package config

import (
	"fmt"
	"mynews/internal/pkg/broadcast"
	"mynews/internal/pkg/logger"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	testAddr       = "[::1]:8800"
	testURL        = "https://example.org/news"
	legacySettings = `{"metricsAddr":":8000","storageFilePath":%q,"sources":[{"url":"https://example.org/news"}]}`
)

func companionFixture(t *testing.T, data string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.json")

	err := os.WriteFile(path, []byte(data), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return path
}

func TestCompanionSources(t *testing.T) {
	t.Parallel()

	path := companionFixture(t, `{"metricsAddr":":8800","feedAddr":"127.0.0.1:8080",
		"sleepDurationBetweenFeedParsing":"7m","scoringErrorPolicy":"reject","hackerNewsErrorPolicy":"retry",
		"scoring":{"enabled":true,"interests":["global"],"modelName":"custom","modelDir":"/original","minScore":0.3},
		"sources":[{"url":"ignored"}],"apps":[
		{"broadcastType":"telegram","digest":{"every":"1h","topN":5},"sources":[
		{"url":"https://example.org/news","mustIncludeAnyOf":["GPU"],"matchKeywordsAsWords":true,
		"interests":["niche"],"minScore":0.7,"minHackerNewsScore":5,"matchKeywordsOrScore":true}]},
		{"broadcastType":"webhook","webhookURL":"invalid","sources":[
		{"url":"https://example.org/news","mustExcludeAnyOf":["sales"],"statusPage":true,
		"ignoreStoriesBefore":"1h","extraTrackingParams":["campaign"]}]}]}`)

	cfg, err := feedOnlyConfig(path, filepath.Join(t.TempDir(), "base"), testAddr)
	if err != nil {
		t.Fatal(err)
	}

	if cfg.FeedAddr != testAddr || cfg.MetricsAddr != "" || cfg.Feed == nil || len(cfg.Apps) != 1 ||
		cfg.Apps[0].Broadcast != cfg.Feed || cfg.Apps[0].Digest != nil {
		t.Fatal("expected only the immediate feed")
	}

	checkCompanionSettings(t, cfg)
}

func checkCompanionSettings(t *testing.T, cfg *Config) {
	t.Helper()

	scoring := &ScoringConfig{
		Enabled: true, Provider: "embedding", Interests: []string{"global"}, ModelName: "custom",
		ModelDir: "", MinScore: 0.3, SummarizeArticles: true,
	}

	if cfg.SleepDurationBetweenFeedParsing != 7*time.Minute || cfg.ScoringErrorPolicy != Reject ||
		cfg.HackerNewsErrorPolicy != Retry || !reflect.DeepEqual(cfg.Scoring, scoring) {
		t.Fatal("expected global settings with isolated model cache")
	}

	want := []*Source{
		{
			URL: testURL, StoryWindow: 24 * time.Hour, MustIncludeKeywords: []string{"gpu"},
			MustExcludeKeywords: []string{}, ExtraTrackingParams: []string{}, MatchKeywordsAsWords: true,
			Interests: []string{"niche"}, MinScore: new(0.7), MinHackerNewsScore: new(5), MatchKeywordsOrScore: true,
			IgnoreStoriesBefore: time.Time{}, StatusPage: false,
		},
		{
			URL: testURL, StoryWindow: time.Hour, MustIncludeKeywords: []string{}, Interests: []string{},
			MustExcludeKeywords: []string{"sales"}, ExtraTrackingParams: []string{"campaign"}, StatusPage: true,
			IgnoreStoriesBefore: time.Time{}, MinScore: nil, MinHackerNewsScore: nil,
			MatchKeywordsAsWords: false, MatchKeywordsOrScore: false,
		},
	}
	if !reflect.DeepEqual(cfg.Apps[0].Sources, want) {
		t.Fatal("expected both matching URL routes with their own filters, not legacy sources")
	}
}

func TestCompanionLegacyStorage(t *testing.T) {
	base := filepath.Join(t.TempDir(), "primary")
	t.Setenv(storageFilePathEnvironmentVariable, base)

	path := companionFixture(t, fmt.Sprintf(legacySettings, base))
	log := logger.New(logger.Error)

	err := os.WriteFile(base, []byte("untouched"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := feedOnlyConfig(path, base, testAddr)
	if err != nil {
		t.Fatal(err)
	}

	want := filepath.Join(base+".feed-only", companionState)
	if cfg.StorageFilePath != want || cfg.Feed == nil || cfg.Apps[0].Sources[0].URL != testURL {
		t.Fatal("missing legacy source or isolated state")
	}

	err = cfg.PrepareStorage(log)
	if err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(base)
	if err != nil || string(raw) != "untouched" {
		t.Fatal("changed primary storage")
	}
}

func TestCompanionAliases(t *testing.T) {
	base := filepath.Join(t.TempDir(), "primary")
	alias := companionFixture(t, fmt.Sprintf(legacySettings, base+".feed-only/./data.json"))

	_, err := feedOnlyConfig(alias, base, testAddr)
	if err == nil {
		t.Fatal("accepted configured primary storage inside companion namespace")
	}

	t.Setenv(storageFilePathEnvironmentVariable, filepath.Join(base+".feed-only", companionState))

	_, err = feedOnlyConfig(companionFixture(t, fmt.Sprintf(legacySettings, "")), base, testAddr)
	if err == nil {
		t.Fatal("accepted environment storage inside companion namespace")
	}
}

func TestCompanionMissingUnderAlias(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")

	err := os.Symlink(dir, alias)
	if err != nil {
		t.Fatal(err)
	}

	primary := filepath.Join(alias, "base.feed-only", companionState)
	path := companionFixture(t, fmt.Sprintf(legacySettings, primary))

	_, err = feedOnlyConfig(path, filepath.Join(dir, "base"), testAddr)
	if err == nil {
		t.Fatal("accepted primary under a symlinked ancestor of a missing directory")
	}

	missing := filepath.Join(dir, "missing")
	dangling := filepath.Join(dir, "dangling")

	err = os.Symlink(missing, dangling)
	if err != nil {
		t.Fatal(err)
	}

	path = companionFixture(t, fmt.Sprintf(legacySettings, filepath.Join(dangling, "base.feed-only", companionState)))

	_, err = feedOnlyConfig(path, filepath.Join(missing, "base"), testAddr)
	if err == nil {
		t.Fatal("accepted a dangling primary alias that would resolve after companion startup")
	}
}

func TestNormalStorage(t *testing.T) {
	t.Parallel()

	base := filepath.Join(t.TempDir(), "primary")
	path := companionFixture(t, fmt.Sprintf(legacySettings, base))

	normal, err := fromFile(path, "unused", logger.New(logger.Error))
	if err != nil || normal.Feed != nil || normal.StorageFilePath != base || normal.MetricsAddr != ":8000" {
		t.Fatalf("normal config changed: %v", err)
	}
}

func loadMirror(t *testing.T, data, base string) *Config {
	t.Helper()

	cfg, err := privateFeedConfig(companionFixture(t, data), base, testAddr, "::1")
	if err != nil || cfg.Feed == nil || cfg.FeedAddr != testAddr || cfg.Feed.Name() != "private-feed" {
		t.Fatalf("expected private feed: %v", err)
	}

	return cfg
}

func TestPrivateFeedTelegram(t *testing.T) {
	t.Parallel()

	const data = `{"metricsAddr":":8000","scoring":{"enabled":true,"provider":"keyword","interests":["global"]},
		"sources":[{"url":"ignored"}],"apps":[
		{"broadcastType":"telegram","telegramBotAPIToken":"first","telegramChatID":"one",
		 "digest":{"every":"1h","topN":5},"sources":[{"url":"https://example.org/news","interests":["gpu"]}]},
		{"broadcastType":"telegram","telegramBotAPIToken":"second","telegramChatID":"two",
		 "sources":[{"url":"https://example.org/news","mustExcludeAnyOf":["sale"]},{"url":"https://example.org/rss"}]}]}`

	base := filepath.Join(t.TempDir(), "primary")
	cfg := loadMirror(t, data, base)

	original, err := fromFile(companionFixture(t, data), base, logger.New(logger.Error))
	if err != nil || len(cfg.Apps) != 3 || !reflect.DeepEqual(cfg.Apps[:2], original.Apps) ||
		cfg.MetricsAddr != original.MetricsAddr || !reflect.DeepEqual(cfg.Scoring, original.Scoring) {
		t.Fatal("changed Telegram identity, order, digest, metrics or scoring")
	}

	mirror := cfg.Apps[2]
	if mirror.Broadcast != cfg.Feed || mirror.Digest != nil || len(mirror.Sources) != 3 ||
		!slices.Equal(mirror.Sources, slices.Concat(cfg.Apps[0].Sources, cfg.Apps[1].Sources)) {
		t.Fatal("expected one immediate mirror sharing all original source routes")
	}
}

func TestPrivateFeedLegacyRestart(t *testing.T) {
	t.Parallel()

	base := filepath.Join(t.TempDir(), "primary")
	data := fmt.Sprintf(legacySettings, base)

	cfg := loadMirror(t, data, "unused")
	if len(cfg.Apps) != 2 || cfg.Apps[0].Broadcast.Name() != "stdout" || cfg.Apps[1].Sources[0].URL != testURL {
		t.Fatal("missing legacy destination or mirror")
	}

	log := logger.New(logger.Error)

	err := cfg.PrepareStorage(log)
	if err != nil {
		t.Fatal(err)
	}

	var story broadcast.Story

	story.Title, story.URL = "Private", "https://example.org/story"

	ctx := broadcast.WithDelivery(t.Context(), broadcast.Delivery{ID: strings.Repeat("a", 32), PublishedAt: time.Now()})

	err = cfg.Feed.Send(ctx, story)
	if err != nil {
		t.Fatal(err)
	}

	// A public target on the same store must never restore the mirror's history or queue.
	public, err := fromFile(companionFixture(t, `{"feedAddr":"127.0.0.1:8800","broadcastType":"feed",
		"sources":[{"url":"https://example.org/rss"}]}`), base, log)
	if err != nil || public.Feed.Name() != "feed" {
		t.Fatalf("expected separate public queue: %v", err)
	}

	checkHistory(t, public, false)
	checkHistory(t, loadMirror(t, data, "unused"), true)
}

func checkHistory(t *testing.T, cfg *Config, want bool) {
	t.Helper()

	err := cfg.PrepareStorage(logger.New(logger.Error))
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/feed.json", nil)
	req.Host, req.RemoteAddr = testAddr, "[::1]:4000"
	rec := httptest.NewRecorder()
	cfg.Feed.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Private") != want {
		t.Fatalf("history isolation failed: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCompanionSymlink(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	base := filepath.Join(dir, "symlink")
	path := companionFixture(t, fmt.Sprintf(legacySettings, filepath.Join(dir, companionState)))

	err := os.Symlink(dir, filepath.Join(dir, "symlink.feed-only"))
	if err != nil {
		t.Fatal(err)
	}

	_, err = feedOnlyConfig(path, base, testAddr)
	if err == nil {
		t.Fatal("accepted companion directory symlinked to primary storage")
	}
}

func TestCompanionStateLink(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	state := filepath.Join(dir, "private.feed-only")
	original := filepath.Join(dir, "original")
	path := companionFixture(t, fmt.Sprintf(legacySettings, original))

	err := os.Mkdir(state, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(original, filepath.Join(state, companionState))
	if err != nil {
		t.Fatal(err)
	}

	_, err = feedOnlyConfig(path, filepath.Join(dir, "private"), testAddr)
	if err == nil {
		t.Fatal("accepted state linked to primary storage")
	}
}
