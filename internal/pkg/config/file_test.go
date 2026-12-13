//nolint:testpackage // this test exercises unexported file decoding
package config

import (
	"mynews/internal/pkg/logger"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestInvalidConfig(t *testing.T) {
	t.Parallel()

	const sources = `"sources":[{"url":"https://example.org/rss"}]`

	for name, text := range map[string]string{
		"empty":        `{}`,
		"apps":         `{"apps":[]}`,
		"sources":      `{"apps":[{"sources":[]}]}`,
		"unknown":      `{"apps":[{` + sources + `,"digets":{}}]}`,
		"trailing":     `{` + sources + `} {}`,
		"duration":     `{"sleepDurationBetweenFeedParsing":"oops",` + sources + `}`,
		"zero":         `{"sleepDurationBetweenBroadcasts":"0s",` + sources + `}`,
		"metrics":      `{"metricsAddr":":65536",` + sources + `}`,
		"target":       `{"broadcastType":"typo",` + sources + `}`,
		"bad webhook":  `{"apps":[{"broadcastType":"slack","slackWebhookURL":"bad",` + sources + `}]}`,
		"blank token":  `{"broadcastType":"telegram","telegramBotAPIToken":" ","telegramChatID":"x",` + sources + `}`,
		"digest":       `{"apps":[{"digest":{"every":"1h","topN":0},` + sources + `}]}`,
		"provider":     `{"scoring":{"provider":"typo"},` + sources + `}`,
		"interests":    `{"scoring":{"enabled":true,"interests":[" "]},` + sources + `}`,
		"score":        `{"scoring":{"minScore":1.1},` + sources + `}`,
		"source score": `{"sources":[{"url":"https://example.org","minScore":-1}]}`,
		"points":       `{"sources":[{"url":"https://example.org","minHackerNewsScore":-1}]}`,
		"date":         `{"sources":[{"url":"https://example.org","ignoreStoriesBefore":"2025-02-31"}]}`,
		"negative":     `{"sources":[{"url":"https://example.org","ignoreStoriesBefore":"-1h"}]}`,
		"scheme":       `{"sources":[{"url":"file:///feed"}]}`,
		"host":         `{"sources":[{"url":"https:///feed"}]}`,
		"policy":       `{"scoringErrorPolicy":"unknown",` + sources + `}`,
		"hn policy":    `{"hackerNewsErrorPolicy":"unknown",` + sources + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path := filepath.Join(dir, "config.json")

			err := os.WriteFile(path, []byte(text), 0o600)
			if err != nil {
				t.Fatal(err)
			}

			_, err = fromFile(path, filepath.Join(dir, "state"), logger.New(logger.Error))
			if err == nil {
				t.Fatalf("accepted %s", text)
			}
		})
	}
}

func TestLegacySourceDefaults(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.json")
	text := `{"scoringErrorPolicy":"reject","hackerNewsErrorPolicy":"retry",
		"sources":[{"url":"https://example.org","mustIncludeAnyOf":[" AI ","","  "],
		"mustExcludeAnyOf":[" "," Spam "],"extraTrackingParams":[" Ref ",""]}]}`

	err := os.WriteFile(path, []byte(text), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := fromFile(path, filepath.Join(t.TempDir(), "data"), logger.New(logger.Error))
	if err != nil {
		t.Fatal(err)
	}

	source := cfg.Apps[0].Sources[0]
	if source.StoryWindow != 24*time.Hour || cfg.ScoringErrorPolicy != Reject || cfg.HackerNewsErrorPolicy != Retry {
		t.Fatal("expected rolling default window and configured error policies")
	}

	if !slices.Equal(source.MustIncludeKeywords, []string{"ai"}) ||
		!slices.Equal(source.ExtraTrackingParams, []string{"ref"}) ||
		!slices.Equal(source.MustExcludeKeywords, []string{"spam"}) ||
		cfg.SleepDurationBetweenFeedParsing != 5*time.Minute {
		t.Fatalf("unexpected defaults or keywords: %+v", source)
	}
}

func TestStoragePreflight(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "missing", "state.json")
	sample := filepath.Join(t.TempDir(), "config.json")

	err := createSampleFile(sample)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := fromFile(sample, path, logger.New(logger.Error))
	if err != nil {
		t.Fatal(err)
	}

	err = cfg.PrepareStorage(logger.New(logger.Error))
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil || string(data) != "{}\n" {
		t.Fatalf("initial snapshot: %q, %v", data, err)
	}

	checkCorruptSnapshot(t, cfg, path)

	cfg.StorageFilePath = filepath.Join(path, "impossible")
	if cfg.PrepareStorage(logger.New(logger.Error)) == nil {
		t.Fatal("accepted non-directory storage parent")
	}
}

func checkCorruptSnapshot(t *testing.T, cfg *Config, path string) {
	t.Helper()

	err := os.WriteFile(path, []byte("corrupt"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if cfg.PrepareStorage(logger.New(logger.Error)) == nil {
		t.Fatal("accepted corrupt storage")
	}

	data, err := os.ReadFile(path)
	if err != nil || string(data) != "corrupt" {
		t.Fatalf("corrupt snapshot was replaced: %q, %v", data, err)
	}
}

func TestSourceScoringOptionsLoadFromFileStructure(t *testing.T) {
	t.Parallel()

	minScore := 0.12
	minHackerNewsScore := 10
	file := fileStructure{ //nolint:exhaustruct // the test exercises only source options
		Elements: []fileStructureElement{
			{ //nolint:exhaustruct // unrelated app fields use defaults
				BroadcastType: stdoutBroadcastType,
				Sources: []fileStructureSource{
					{ //nolint:exhaustruct // unrelated source fields use defaults
						URL:                  "https://news.ycombinator.com/rss",
						MinScore:             &minScore,
						MatchKeywordsAsWords: true,
						MatchKeywordsOrScore: true,
						MinHackerNewsScore:   &minHackerNewsScore,
					},
				},
			},
		},
	}

	cfg, err := file.toConfig(filepath.Join(t.TempDir(), "data.json"), logger.New(logger.Error))
	if err != nil {
		t.Fatalf("toConfig: %v", err)
	}

	source := cfg.Apps[0].Sources[0]
	if source.MinScore == nil || *source.MinScore != minScore {
		t.Fatalf("source MinScore = %v, want %v", source.MinScore, minScore)
	}

	if !source.MatchKeywordsAsWords {
		t.Fatal("source MatchKeywordsAsWords = false, want true")
	}

	if !source.MatchKeywordsOrScore {
		t.Fatal("source MatchKeywordsOrScore = false, want true")
	}

	if source.MinHackerNewsScore == nil || *source.MinHackerNewsScore != minHackerNewsScore {
		t.Fatalf("source MinHackerNewsScore = %v, want %d", source.MinHackerNewsScore, minHackerNewsScore)
	}
}
