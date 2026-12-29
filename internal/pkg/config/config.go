package config

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"mynews/internal/pkg/broadcast"
	"mynews/internal/pkg/feed"
	"mynews/internal/pkg/logger"
	"mynews/internal/pkg/storage"
	"os"
	"time"
)

var (
	ErrCreatedNewFile = errors.New("created new file")
	ErrValidated      = errors.New("configuration validated")
	errMode           = errors.New("use only one of -create, -import-opml and -validate")
)

// ErrorPolicy applies when a score cannot be obtained, not when it is low.
// Accept passes the failed check (the default). Retry leaves the story unseen.
// Reject records it in the target's seen store for the usual dedup lifetime.
type ErrorPolicy string

const (
	Accept ErrorPolicy = "accept"
	Reject ErrorPolicy = "reject"
	Retry  ErrorPolicy = "retry"
)

type Source struct {
	URL                  string
	IgnoreStoriesBefore  time.Time
	StoryWindow          time.Duration // relative to each evaluation; zero uses IgnoreStoriesBefore
	MustIncludeKeywords  []string
	MustExcludeKeywords  []string
	ExtraTrackingParams  []string
	MatchKeywordsAsWords bool
	MatchKeywordsOrScore bool
	StatusPage           bool     // used when links in feed does not change but timestamp changes
	Interests            []string // per-source scoring interests; falls back to the global list
	MinScore             *float64 // optional per-source threshold; nil falls back to the global threshold
	MinHackerNewsScore   *int     // optional native HN points threshold
}

type Config struct {
	SleepDurationBetweenFeedParsing time.Duration
	SleepDurationBetweenBroadcasts  time.Duration

	Store           storage.Storage
	StorageFilePath string

	Apps []App

	Scoring               *ScoringConfig
	ScoringErrorPolicy    ErrorPolicy
	HackerNewsErrorPolicy ErrorPolicy

	// MetricsAddr, when set (e.g. ":8080"), serves /healthz and /metrics.
	MetricsAddr string
	FeedAddr    string
	Feed        *feed.Feed
}

type ScoringConfig struct {
	Enabled   bool
	Provider  string   // "embedding" or "keyword"
	Interests []string // Topics to score stories against
	ModelName string   // HuggingFace model name (for embedding provider)
	ModelDir  string   // Directory to cache models
	MinScore  float64  // Stories scoring below this (0-1) are not broadcast

	// SummarizeArticles, with the embedding provider, fetches the article and
	// attaches its title-most-relevant sentence when a feed entry has no summary.
	SummarizeArticles bool
}

type App struct {
	Sources   []*Source
	Broadcast broadcast.Broadcast
	Digest    *DigestConfig // when set, batch the top-N stories per interval
}

type DigestConfig struct {
	Every time.Duration // how often to emit a digest
	TopN  int           // how many highest-scoring stories to include
}

const (
	configFilePathEnvironmentVariable = "MYNEWS_CONFIG_FILE"
	configFileDefaultLocation         = "$HOME/.config/mynews/config.json"

	storageFilePathEnvironmentVariable = "MYNEWS_STORAGE_FILE"
	storageFileDefaultLocation         = "$HOME/.config/mynews/data.json"

	// Defaults applied when the corresponding config field is omitted, so a
	// minimal config works well out of the box.
	defaultFeedParsingInterval = 5 * time.Minute
	defaultBroadcastInterval   = 10 * time.Second
	defaultIgnoreStoriesBefore = 24 * time.Hour
)

func conflictingModes(createSample, validateOnly bool, importOPML string) bool {
	return (createSample && importOPML != "") || (validateOnly && (createSample || importOPML != ""))
}

func New(log *logger.Log) (*Config, error) {
	var (
		configFileLocation, storageFileLocation, importOPML, feedAddr string
		privateAddr, privatePeer                                      string
		createSample, validateOnly                                    bool
	)

	flag.StringVar(&configFileLocation, "config", "",
		fmt.Sprintf("Path to config file. Defaults to '%s'.", configFileDefaultLocation))

	flag.StringVar(&storageFileLocation, "storage", "",
		fmt.Sprintf("Path to storage file. Defaults to '%s'.", storageFileDefaultLocation))

	flag.BoolVar(&createSample, "create", false, `Creates a sample config file.`)
	flag.BoolVar(&validateOnly, "validate", false, "Check the config without starting mynews or reading state.")
	flag.StringVar(&importOPML, "import-opml", "", "Path to an OPML file to import feeds from into a new config.")
	flag.StringVar(&feedAddr, feedOnlyFlag, "", "Serve all configured sources on IP:port using isolated -storage PATH.")
	flag.StringVar(&privateAddr, privateAddrFlag, "", "Mirror notifications on IP:port with -private-feed-peer.")
	flag.StringVar(&privatePeer, privatePeerFlag, "", "Allow one socket peer IP on -private-feed-addr.")
	flag.Parse()

	if countFlag(privateAddrFlag)+countFlag(privatePeerFlag) != 0 {
		return privateFeedCLI(configFileLocation, storageFileLocation, privateAddr, privatePeer, validateOnly, log)
	}

	switch countFlag(feedOnlyFlag) {
	case 0: // ordinary notification mode
	case 1:
		return feedOnlyCLI(configFileLocation, storageFileLocation, feedAddr, validateOnly, log)
	default:
		return nil, errFeedAddr
	}

	return regularCLI(configPath(configFileLocation), storageFileLocation, importOPML, createSample, validateOnly, log)
}

func regularCLI(configFileLocation, storageFileLocation, importOPML string,
	createSample, validateOnly bool, log *logger.Log,
) (*Config, error) {
	if conflictingModes(createSample, validateOnly, importOPML) {
		return nil, errMode
	}

	if createSample {
		err := createSampleFile(configFileLocation)
		if err != nil {
			return nil, fmt.Errorf("creating new sample config: %w", err)
		}

		log.Info(fmt.Sprintf(`Created a sample config file at '%s'`, configFileLocation))

		return nil, fmt.Errorf("created sample config file: %w", ErrCreatedNewFile)
	}

	if importOPML != "" {
		err := importOPMLFile(importOPML, configFileLocation, log)
		if err != nil {
			return nil, fmt.Errorf("importing OPML: %w", err)
		}

		log.Info(fmt.Sprintf(`Created config from OPML at '%s'`, configFileLocation))

		return nil, fmt.Errorf("created config from OPML: %w", ErrCreatedNewFile)
	}

	return loadConfig(configFileLocation, storageFileLocation, validateOnly, log)
}

func configPath(path string) string {
	return cmp.Or(path, os.Getenv(configFilePathEnvironmentVariable), os.ExpandEnv(configFileDefaultLocation))
}

func loadConfig(configFileLocation, storageFileLocation string, validateOnly bool, log *logger.Log) (*Config, error) {
	config, err := fromFile(configFileLocation, storageFileLocation, log)
	if err != nil {
		return nil, fmt.Errorf("parsing config from file: %w", err)
	}

	if validateOnly {
		log.Info("Configuration is valid")

		return nil, ErrValidated
	}

	return config, nil
}

// PrepareStorage proves we can replace a snapshot before starting any delivery.
// Only write after recovery: a corrupt or unreadable store must not be reset.
func (c *Config) PrepareStorage(log *logger.Log) error {
	if c.Feed != nil {
		err := c.Feed.Restore(c.StorageFilePath + "." + c.Feed.Name() + ".json")
		if err != nil {
			return fmt.Errorf("recovering feed snapshot: %w", err)
		}
	}

	err := c.Store.RecoverFromFile(c.StorageFilePath, log, c.Apps[0].Broadcast.Name())
	if err != nil {
		return fmt.Errorf("recovering storage: %w", err)
	}

	err = c.Store.DumpToFile(c.StorageFilePath)
	if err != nil {
		return fmt.Errorf("saving initial snapshot: %w", err)
	}

	return nil
}
