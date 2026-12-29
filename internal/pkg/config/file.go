package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mynews/internal/pkg/broadcast"
	"mynews/internal/pkg/feed"
	"mynews/internal/pkg/logger"
	"mynews/internal/pkg/storage"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	sampleFeedURL       = "https://hnrss.org/newest.atom"
	stdoutBroadcastType = "stdout"
	feedBroadcastType   = "feed"
)

var errDuplicateBroadcast = errors.New("duplicate broadcast target across apps")

type fileStructure struct {
	SleepDurationBetweenFeedParsing string `json:"sleepDurationBetweenFeedParsing,omitempty"`
	SleepDurationBetweenBroadcasts  string `json:"sleepDurationBetweenBroadcasts,omitempty"`

	StorageFilePath string `json:"storageFilePath,omitempty"`

	MetricsAddr string `json:"metricsAddr,omitempty"`
	FeedAddr    string `json:"feedAddr,omitempty"`

	Elements []fileStructureElement `json:"apps"`

	Scoring               *fileStructureScoring `json:"scoring,omitempty"`
	ScoringErrorPolicy    ErrorPolicy           `json:"scoringErrorPolicy,omitempty"`
	HackerNewsErrorPolicy ErrorPolicy           `json:"hackerNewsErrorPolicy,omitempty"`

	// Used for backwards compatibility reasons
	// Deprecated: will be removed in v2

	LegacyBroadcastType       string `json:"broadcastType,omitempty"`
	LegacyTelegramBotAPIToken string `json:"telegramBotAPIToken,omitempty"`
	LegacyTelegramChatID      string `json:"telegramChatID,omitempty"`

	LegacySources []fileStructureSource `json:"sources,omitempty"`
}

type fileStructureScoring struct {
	Enabled   bool     `json:"enabled"`
	Provider  string   `json:"provider,omitempty"` // "embedding" (default) or "keyword"
	Interests []string `json:"interests"`          // Topics to score stories against
	ModelName string   `json:"modelName,omitempty"`
	ModelDir  string   `json:"modelDir,omitempty"`
	MinScore  float64  `json:"minScore,omitempty"` // Stories scoring below this (0-1) are dropped

	// DisableArticleSummaries turns off the default behavior of attaching an
	// extractive summary to stories whose feed entry has no description.
	DisableArticleSummaries bool `json:"disableArticleSummaries,omitempty"`
}

type fileStructureElement struct {
	BroadcastType       string `json:"broadcastType,omitempty"`
	TelegramBotAPIToken string `json:"telegramBotAPIToken,omitempty"`
	TelegramChatID      string `json:"telegramChatID,omitempty"`
	DiscordWebhookURL   string `json:"discordWebhookURL,omitempty"`
	SlackWebhookURL     string `json:"slackWebhookURL,omitempty"`
	WebhookURL          string `json:"webhookURL,omitempty"`

	Digest *fileStructureDigest `json:"digest,omitempty"`

	Sources []fileStructureSource `json:"sources"`
}

type fileStructureDigest struct {
	Every string `json:"every"`
	TopN  int    `json:"topN"`
}

type fileStructureSource struct {
	URL                  string   `json:"url"`
	IgnoreStoriesBefore  string   `json:"ignoreStoriesBefore,omitempty"`
	MustIncludeAnyOf     []string `json:"mustIncludeAnyOf,omitempty"`
	MustExcludeAnyOf     []string `json:"mustExcludeAnyOf,omitempty"`
	ExtraTrackingParams  []string `json:"extraTrackingParams,omitempty"`
	MatchKeywordsAsWords bool     `json:"matchKeywordsAsWords,omitempty"`
	MatchKeywordsOrScore bool     `json:"matchKeywordsOrScore,omitempty"`
	StatusPage           bool     `json:"statusPage,omitempty"`
	Interests            []string `json:"interests,omitempty"`
	MinScore             *float64 `json:"minScore,omitempty"`
	MinHackerNewsScore   *int     `json:"minHackerNewsScore,omitempty"`
}

func fromFile(configFilePath, storageFilePath string, log *logger.Log) (*Config, error) {
	file, err := readConfigFile(configFilePath, log)
	if err != nil {
		return nil, err
	}

	return file.toConfig(storageFilePath, log)
}

func readConfigFile(configFilePath string, log *logger.Log) (*fileStructure, error) {
	var file fileStructure

	err := decodeConfigFile(configFilePath, log, &file)
	if err != nil {
		return nil, err
	}

	return &file, nil
}

func decodeConfigFile(configFilePath string, log *logger.Log, dest any) error {
	_, err := os.Stat(configFilePath)
	if os.IsNotExist(err) {
		log.Warn(fmt.Sprintf("File '%s' does not exist", configFilePath))

		return fmt.Errorf("file '%s' does not exist: %w", configFilePath, err)
	}

	configFile, err := os.Open(configFilePath)
	if err != nil {
		return fmt.Errorf("opening config file: %w", err)
	}

	defer func() { _ = configFile.Close() }()

	jsonParser := json.NewDecoder(configFile)
	jsonParser.DisallowUnknownFields()

	err = jsonParser.Decode(dest)
	if err != nil {
		return fmt.Errorf("decoding config file: %w", err)
	}

	if !errors.Is(jsonParser.Decode(new(any)), io.EOF) {
		return fmt.Errorf("%w: trailing data", errInvalidConfig)
	}

	return nil
}

func durationOr(value string, fallback time.Duration) (time.Duration, error) {
	if value == "" {
		return fallback, nil
	}

	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("%w: expected a positive duration, got %q", errInvalidConfig, value)
	}

	return duration, nil
}

// Keep relative windows relative: a daemon can run for much longer than one window.
func parseIgnoreBefore(value string) (time.Time, time.Duration, error) {
	value = strings.TrimSpace(value)

	timestamp, err := time.Parse(time.RFC3339, value)
	if err == nil {
		return timestamp, 0, nil
	}

	window, err := durationOr(value, defaultIgnoreStoriesBefore)
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("ignoreStoriesBefore must be RFC3339 or a duration: %w", err)
	}

	return time.Time{}, window, nil
}

// resolveStorageFilePath picks the storage path from the config, then the CLI
// flag, then the env var, then the default location.
func resolveStorageFilePath(configured, cliFlag string) string {
	if configured != "" {
		return configured
	}

	if cliFlag != "" {
		return cliFlag
	}

	if env := os.Getenv(storageFilePathEnvironmentVariable); env != "" {
		return env
	}

	return os.ExpandEnv(storageFileDefaultLocation)
}

func (f *fileStructure) toConfig(storageFilePath string, log *logger.Log) (*Config, error) {
	var (
		config Config
		err    error
	)

	err = f.validate()
	if err != nil {
		return nil, err
	}

	config.SleepDurationBetweenFeedParsing, err = durationOr(f.SleepDurationBetweenFeedParsing, defaultFeedParsingInterval)
	if err != nil {
		return nil, fmt.Errorf("sleepDurationBetweenFeedParsing: %w", err)
	}

	config.SleepDurationBetweenBroadcasts, err = durationOr(f.SleepDurationBetweenBroadcasts, defaultBroadcastInterval)
	if err != nil {
		return nil, fmt.Errorf("sleepDurationBetweenBroadcasts: %w", err)
	}

	config.Store = storage.New()
	config.ScoringErrorPolicy = f.ScoringErrorPolicy
	config.HackerNewsErrorPolicy = f.HackerNewsErrorPolicy
	config.MetricsAddr = f.MetricsAddr
	config.FeedAddr = f.FeedAddr
	config.StorageFilePath = resolveStorageFilePath(f.StorageFilePath, storageFilePath)
	config.Scoring = f.scoringConfig()

	err = f.configureApps(&config, log)
	if err != nil {
		return nil, err
	}

	return &config, nil
}

func (f *fileStructure) configureApps(config *Config, log *logger.Log) error {
	if len(f.Elements) == 0 {
		f.Elements = []fileStructureElement{f.legacyElement()}
	}

	seenBroadcasts := make(map[string]bool, len(f.Elements))

	for idx := range f.Elements {
		elementConfig, err := f.Elements[idx].prepareConfigElement(f.Scoring, log)
		if err != nil {
			return fmt.Errorf("apps[%d]: %w", idx, err)
		}

		// Apps share dedup/cleanup state per broadcast target, so two apps with
		// the same target would corrupt each other's seen-story tracking.
		name := elementConfig.Broadcast.Name()
		if seenBroadcasts[name] {
			return fmt.Errorf("%w: %q (merge their sources into one app)", errDuplicateBroadcast, name)
		}

		seenBroadcasts[name] = true

		if target, ok := elementConfig.Broadcast.(*feed.Feed); ok {
			config.Feed = target
		}

		config.Apps = append(config.Apps, elementConfig)
	}

	if (config.Feed != nil) != (config.FeedAddr != "") {
		return fmt.Errorf("%w: feedAddr and a single feed app must be configured together", errInvalidConfig)
	}

	return nil
}

func (f *fileStructure) legacyElement() fileStructureElement {
	return fileStructureElement{
		BroadcastType:       f.LegacyBroadcastType,
		TelegramBotAPIToken: f.LegacyTelegramBotAPIToken,
		TelegramChatID:      f.LegacyTelegramChatID,
		DiscordWebhookURL:   "",
		SlackWebhookURL:     "",
		WebhookURL:          "",
		Digest:              nil,
		Sources:             f.LegacySources,
	}
}

func (f *fileStructure) scoringConfig() *ScoringConfig {
	if f.Scoring != nil && f.Scoring.Enabled {
		return &ScoringConfig{
			Enabled:           f.Scoring.Enabled,
			Provider:          f.Scoring.Provider,
			Interests:         f.Scoring.Interests,
			ModelName:         f.Scoring.ModelName,
			ModelDir:          f.Scoring.ModelDir,
			MinScore:          f.Scoring.MinScore,
			SummarizeArticles: !f.Scoring.DisableArticleSummaries,
		}
	}

	return nil
}

// createSampleFile writes a minimal starter config that relies on defaults: feed
// parsing every 5m, a 24h story window, stdout output, scoring off. Optional
// fields are omitted (see config.sample.json / README for the full surface).
func createSampleFile(filePath string) error {
	sources := []fileStructureSource{
		{
			URL:                  sampleFeedURL,
			IgnoreStoriesBefore:  "",
			MustIncludeAnyOf:     []string{"linux", "golang"},
			MustExcludeAnyOf:     nil,
			ExtraTrackingParams:  nil,
			MatchKeywordsAsWords: false,
			MatchKeywordsOrScore: false,
			MinScore:             nil,
			StatusPage:           false,
			Interests:            nil,
			MinHackerNewsScore:   nil,
		},
	}

	sample := leanFileStructure(sources)

	return writeConfigFile(filePath, &sample)
}

// leanFileStructure wraps sources in a single stdout app and leaves every
// optional field at its default, producing a minimal config file.
func leanFileStructure(sources []fileStructureSource) fileStructure {
	return fileStructure{
		SleepDurationBetweenFeedParsing: "",
		SleepDurationBetweenBroadcasts:  "",
		StorageFilePath:                 "",
		MetricsAddr:                     "",
		FeedAddr:                        "",
		Elements:                        []fileStructureElement{stdoutElement(sources)},
		Scoring:                         nil,
		ScoringErrorPolicy:              "",
		HackerNewsErrorPolicy:           "",
		LegacyBroadcastType:             "",
		LegacyTelegramBotAPIToken:       "",
		LegacyTelegramChatID:            "",
		LegacySources:                   nil,
	}
}

// stdoutElement builds a stdout broadcast element with the given sources.
func stdoutElement(sources []fileStructureSource) fileStructureElement {
	return fileStructureElement{
		BroadcastType:       stdoutBroadcastType,
		Sources:             sources,
		TelegramBotAPIToken: "",
		TelegramChatID:      "",
		DiscordWebhookURL:   "",
		SlackWebhookURL:     "",
		WebhookURL:          "",
		Digest:              nil,
	}
}

// writeConfigFile writes fileStruct as indented JSON to filePath, refusing to
// clobber an existing file.
func writeConfigFile(filePath string, fileStruct *fileStructure) error {
	const (
		privateDir  = 0o700
		privateFile = 0o600
	)

	filePath = filepath.Clean(filePath)

	err := os.MkdirAll(filepath.Dir(filePath), privateDir)
	if err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}

	file, err := os.OpenFile(filePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, privateFile)
	if err != nil {
		return fmt.Errorf("initializing config file: %w", err)
	}

	jsonWriter := json.NewEncoder(file)
	jsonWriter.SetIndent("", "	")

	err = jsonWriter.Encode(fileStruct)
	closeErr := file.Close()

	if err != nil {
		return fmt.Errorf("writing config: %w", err)
	}

	if closeErr != nil {
		return fmt.Errorf("closing config: %w", closeErr)
	}

	return nil
}

func (fe *fileStructureElement) prepareConfigElement(scoring *fileStructureScoring, log *logger.Log) (App, error) {
	var (
		cfg App
		err error
	)

	if len(fe.Sources) == 0 {
		return App{}, fmt.Errorf("%w: sources must not be empty", errInvalidConfig)
	}

	cfg.Sources = make([]*Source, len(fe.Sources))

	for sourceIdx := range fe.Sources {
		cfg.Sources[sourceIdx], err = fe.Sources[sourceIdx].source(scoring, log)
		if err != nil {
			return App{}, fmt.Errorf("sources[%d]: %w", sourceIdx, err)
		}
	}

	cfg.Broadcast, err = fe.broadcastClient()
	if err != nil {
		return App{}, fmt.Errorf("failed to create broadcast client: %w", err)
	}

	cfg.Digest, err = fe.digestConfig()
	if err != nil {
		return App{}, err
	}

	return cfg, nil
}

// digestConfig parses the optional digest settings for an element. A nil result
// means immediate (non-digest) broadcasting.
func (fe *fileStructureElement) digestConfig() (*DigestConfig, error) {
	if fe.Digest == nil {
		return nil, nil //nolint:nilnil // nil config legitimately means "no digest"
	}

	every, err := time.ParseDuration(fe.Digest.Every)
	if err != nil {
		return nil, fmt.Errorf("invalid digest interval %q: %w", fe.Digest.Every, err)
	}

	if every <= 0 || fe.Digest.TopN <= 0 {
		return nil, fmt.Errorf("%w: digest.every and digest.topN must be positive", errInvalidConfig)
	}

	return &DigestConfig{Every: every, TopN: fe.Digest.TopN}, nil
}

// broadcastClient builds the broadcast target for an element. The type is matched
// case-insensitively; only an omitted type defaults to stdout.
//
//nolint:ireturn // factory deliberately returns the Broadcast impl selected by type
func (fe *fileStructureElement) broadcastClient() (broadcast.Broadcast, error) {
	var (
		client broadcast.Broadcast
		err    error
	)

	const (
		discord = "discord"
		slack   = "slack"
		webhook = "webhook"
	)

	kind := strings.ToLower(fe.BroadcastType)

	webhooks := map[string]string{discord: fe.DiscordWebhookURL, slack: fe.SlackWebhookURL, webhook: fe.WebhookURL}
	if !validEndpoint(webhooks, kind) {
		return nil, fmt.Errorf("%w: invalid %s webhook URL", errInvalidConfig, kind)
	}

	switch kind {
	case feedBroadcastType:
		return new(feed.Feed), nil
	case "telegram":
		client, err = broadcast.NewTelegramClient(
			strings.TrimSpace(fe.TelegramBotAPIToken), strings.TrimSpace(fe.TelegramChatID))
	case discord:
		client, err = broadcast.NewDiscordClient(fe.DiscordWebhookURL)
	case slack:
		client, err = broadcast.NewSlackClient(fe.SlackWebhookURL)
	case webhook:
		client, err = broadcast.NewWebhookClient(fe.WebhookURL)
	case "", stdoutBroadcastType:
		return broadcast.NewStdOutClient(), nil
	default:
		return nil, fmt.Errorf("%w: unsupported broadcastType %q", errInvalidConfig, fe.BroadcastType)
	}

	if err != nil {
		return nil, fmt.Errorf("creating %q broadcast client: %w", fe.BroadcastType, err)
	}

	return client, nil
}

func validEndpoint(webhooks map[string]string, kind string) bool {
	endpoint, ok := webhooks[kind]

	return !ok || validHTTPURL(endpoint)
}
