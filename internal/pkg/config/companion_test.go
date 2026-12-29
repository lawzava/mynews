//nolint:testpackage // exercise the configuration boundary before starting a runner
package config

import (
	"fmt"
	"mynews/internal/pkg/logger"
	"os"
	"path/filepath"
	"reflect"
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
