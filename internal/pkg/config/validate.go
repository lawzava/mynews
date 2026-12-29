package config

import (
	"errors"
	"fmt"
	"mynews/internal/pkg/logger"
	"mynews/internal/pkg/scorer"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

var errInvalidConfig = errors.New("invalid configuration")

func (f *fileStructure) validate() error {
	if len(f.Elements) == 0 && len(f.LegacySources) == 0 {
		return fmt.Errorf("%w: apps must not be empty", errInvalidConfig)
	}

	err := f.validateListeners()
	if err != nil {
		return err
	}

	if !f.ScoringErrorPolicy.valid() || !f.HackerNewsErrorPolicy.valid() {
		return fmt.Errorf("%w: scoringErrorPolicy and hackerNewsErrorPolicy must be accept, reject or retry",
			errInvalidConfig)
	}

	if f.Scoring != nil {
		return f.Scoring.validate()
	}

	return nil
}

func (f *fileStructure) validateListeners() error {
	var metricsPort uint64

	if f.MetricsAddr != "" {
		host, port, err := net.SplitHostPort(f.MetricsAddr)
		if err != nil || strings.ContainsAny(host, " /\t\n") || !validPort(port) {
			return fmt.Errorf("%w: metricsAddr must be host:port", errInvalidConfig)
		}

		metricsPort, _ = strconv.ParseUint(port, 10, 16)
	}

	if f.FeedAddr != "" {
		addr, err := netip.ParseAddrPort(f.FeedAddr)
		if err != nil || addr.Port() == 0 || uint64(addr.Port()) == metricsPort {
			return fmt.Errorf("%w: feedAddr must be a separate IP:port with a nonzero port", errInvalidConfig)
		}
	}

	return nil
}

func (p ErrorPolicy) valid() bool {
	return p == "" || p == Accept || p == Reject || p == Retry
}

func (s *fileStructureScoring) validate() error {
	switch s.Provider {
	case "":
		s.Provider = scorer.ProviderEmbedding
	case scorer.ProviderEmbedding, scorer.ProviderKeyword:
	default:
		return fmt.Errorf("%w: unsupported scoring.provider %q", errInvalidConfig, s.Provider)
	}

	if s.MinScore < 0 || s.MinScore > 1 {
		return fmt.Errorf("%w: scoring.minScore must be between 0 and 1", errInvalidConfig)
	}

	s.Interests = nonBlank(s.Interests)
	if s.Enabled && len(s.Interests) == 0 {
		return fmt.Errorf("%w: scoring.interests required when enabled", errInvalidConfig)
	}

	return nil
}

func validPort(port string) bool {
	_, err := strconv.ParseUint(port, 10, 16)

	return err == nil
}

func validHTTPURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" || strings.HasSuffix(parsed.Host, ":") {
		return false
	}

	return (parsed.Scheme == "http" || parsed.Scheme == "https") &&
		(parsed.Port() == "" || validPort(parsed.Port()))
}

func nonBlank(values []string) []string {
	result := make([]string, 0, len(values))

	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			result = append(result, trimmed)
		}
	}

	return result
}

func keywords(values []string) []string {
	result := nonBlank(values)
	for idx := range result {
		result[idx] = strings.ToLower(result[idx])
	}

	return result
}

func (s *fileStructureSource) source(scoring *fileStructureScoring, log *logger.Log) (*Source, error) {
	if !validHTTPURL(s.URL) {
		return nil, fmt.Errorf("%w: url must be an absolute HTTP(S) URL", errInvalidConfig)
	}

	if s.MinScore != nil && (*s.MinScore < 0 || *s.MinScore > 1) {
		return nil, fmt.Errorf("%w: minScore must be between 0 and 1", errInvalidConfig)
	}

	if s.MinHackerNewsScore != nil && *s.MinHackerNewsScore < 0 {
		return nil, fmt.Errorf("%w: minHackerNewsScore cannot be negative", errInvalidConfig)
	}

	cutoff, window, err := parseIgnoreBefore(s.IgnoreStoriesBefore)
	if err != nil {
		return nil, err
	}

	if s.MatchKeywordsOrScore {
		s.warnZeroThreshold(scoring, log)
	}

	return &Source{
		URL:                  s.URL,
		IgnoreStoriesBefore:  cutoff,
		StoryWindow:          window,
		MustIncludeKeywords:  keywords(s.MustIncludeAnyOf),
		MustExcludeKeywords:  keywords(s.MustExcludeAnyOf),
		ExtraTrackingParams:  keywords(s.ExtraTrackingParams),
		MatchKeywordsAsWords: s.MatchKeywordsAsWords,
		MatchKeywordsOrScore: s.MatchKeywordsOrScore,
		StatusPage:           s.StatusPage,
		Interests:            nonBlank(s.Interests),
		MinScore:             s.MinScore,
		MinHackerNewsScore:   s.MinHackerNewsScore,
	}, nil
}

func (s *fileStructureSource) warnZeroThreshold(scoring *fileStructureScoring, log *logger.Log) {
	if s.MinHackerNewsScore != nil && *s.MinHackerNewsScore == 0 {
		log.Warn("matchKeywordsOrScore with minHackerNewsScore 0 lets every scored story pass")
	}

	if scoring == nil || !scoring.Enabled {
		return
	}

	threshold := scoring.MinScore
	if s.MinScore != nil {
		threshold = *s.MinScore
	}

	if threshold == 0 {
		log.Warn("matchKeywordsOrScore with minScore 0 lets every scored story pass")
	}
}
