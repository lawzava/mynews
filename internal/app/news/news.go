package news

import (
	"context"
	"errors"
	"fmt"
	"mynews/internal/pkg/article"
	"mynews/internal/pkg/config"
	"mynews/internal/pkg/hackernews"
	"mynews/internal/pkg/logger"
	"mynews/internal/pkg/metrics"
	"mynews/internal/pkg/parser"
	"mynews/internal/pkg/scorer"
	"path/filepath"
)

type hackerNewsScoreClient interface {
	StoryScore(ctx context.Context, commentsURL string) (int, error)
}

// News handles RSS feed parsing and broadcasting.
type News struct {
	cfg              *config.Config
	scorer           scorer.Scorer
	sourceScorers    map[*config.Source]scorer.Scorer
	digests          []*digest
	metrics          *metrics.Metrics
	hackerNewsClient hackerNewsScoreClient
	state            snapshot
	persistErr       error
	cache            *parser.Cache
	plan             feedPlan
	scores           recent[int]
	summaries        recent[string]
	fetchArticle     func(context.Context, string) (string, error)
}

// New creates a new News instance with optional scoring.
func New(cfg *config.Config, met *metrics.Metrics, log *logger.Log) (News, error) {
	state, err := loadSnapshot(cfg.StorageFilePath)
	if err != nil {
		return News{}, err
	}

	newsInstance := News{
		cfg:              cfg,
		scorer:           nil,
		sourceScorers:    nil,
		digests:          buildDigests(cfg),
		metrics:          met,
		hackerNewsClient: hackernews.NewClient(),
		state:            state,
		persistErr:       nil,
		cache:            nil,
		plan:             feedPlan{urls: nil, routes: nil},
		scores:           recent[int]{values: nil, keys: nil, next: 0},
		summaries:        recent[string]{values: nil, keys: nil, next: 0},
		fetchArticle:     article.FetchText,
	}
	newsInstance.restoreQueues()
	newsInstance.observeDepth()

	if cfg.Scoring != nil && cfg.Scoring.Enabled {
		modelDir := cfg.Scoring.ModelDir
		if modelDir == "" {
			modelDir = filepath.Join(filepath.Dir(cfg.StorageFilePath), "models")
		}

		log.Info(fmt.Sprintf("Initializing %s scorer with %d interests...", cfg.Scoring.Provider, len(cfg.Scoring.Interests)))

		storyScorer, err := scorer.NewScorer(scorer.Config{
			Provider:  cfg.Scoring.Provider,
			Interests: cfg.Scoring.Interests,
			ModelDir:  modelDir,
			ModelName: cfg.Scoring.ModelName,
		})
		if err != nil {
			return News{}, fmt.Errorf("failed to initialize scorer: %w", err)
		}

		newsInstance.scorer = storyScorer

		log.Info(fmt.Sprintf("Scorer initialized successfully (provider: %s)", storyScorer.Name()))

		// Derive a dedicated scorer for each source that overrides the global
		// interest list, reusing the already-loaded model.
		newsInstance.sourceScorers = make(map[*config.Source]scorer.Scorer)

		for _, app := range cfg.Apps {
			for _, source := range app.Sources {
				if len(source.Interests) == 0 {
					continue
				}

				derived, derr := storyScorer.Derive(source.Interests)
				if derr != nil {
					return News{}, fmt.Errorf("deriving scorer for source %q: %w", source.URL, derr)
				}

				newsInstance.sourceScorers[source] = derived
			}
		}
	}

	return newsInstance, nil
}

// Close checkpoints delivery and dedup state after polling stops, then releases
// the scorer even when persistence failed.
func (n *News) Close() error {
	err := n.checkpoint()
	if n.scorer != nil {
		closeErr := n.scorer.Close()
		if closeErr != nil {
			return errors.Join(err, fmt.Errorf("failed to close scorer: %w", closeErr))
		}
	}

	return err
}
