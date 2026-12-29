package news

import (
	"context"
	"errors"
	"html"
	"net/url"
	"regexp"
	"slices"

	//nolint:gosec // md5 used for key generation, nothing sensitive
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"mynews/internal/pkg/broadcast"
	"mynews/internal/pkg/config"
	"mynews/internal/pkg/logger"
	"mynews/internal/pkg/parser"
	"mynews/internal/pkg/scorer"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const scoringTimeout = 30 * time.Second

func (n *News) broadcastFeed(
	ctx context.Context,
	broadcastClient broadcast.Broadcast,
	dig *digest,
	stories []parser.Item,
	source *config.Source,
	log *logger.Log,
) error {
	var (
		failures []error
		refused  int
	)

	for storyIdx := range stories {
		stop, err := n.handleStory(ctx, broadcastClient, dig, &stories[storyIdx], source, log)
		if errors.Is(err, errBackpressure) {
			refused++
		} else if err != nil {
			failures = append(failures, fmt.Errorf("item %d: %w", storyIdx, err))
		}

		if stop {
			break
		}
	}

	if refused != 0 {
		n.metrics.Backpressure.Add(int64(refused))
		failures = append(failures, fmt.Errorf("%d items deferred: %w", refused, errBackpressure))
	}

	if dig != nil || len(n.queue(broadcastClient.Name()).Retries) != 0 {
		failures = append(failures, n.saveQueue())
	}

	return errors.Join(failures...)
}

// handleStory processes a single story: filter, dedup, score, then either buffer
// it for the digest or broadcast it immediately. It reports stop=true when the
// run context was canceled mid-broadcast (shutdown).
func (n *News) handleStory(
	ctx context.Context,
	broadcastClient broadcast.Broadcast,
	dig *digest,
	story *parser.Item,
	source *config.Source,
	log *logger.Log,
) (bool, error) {
	select {
	case <-ctx.Done():
		return true, nil // shutting down: stop before scoring/sending
	default:
	}

	filterResult := n.storyPassesSourceFilters(story, source)

	story = n.storyForTarget(broadcastClient, story, source.URL, filterResult.matchesSource)
	if story == nil {
		n.metrics.Filtered.Add(1)

		return false, nil
	}

	keys := storyKeys(story, source)

	skip, err := n.alreadyHandled(broadcastClient.Name(), keys)
	if err != nil {
		return false, err
	}

	if skip {
		n.metrics.Duplicates.Add(1)

		return false, nil
	}

	scored := n.scoreStory(ctx, source, story.Title, log)

	decision := n.scoreDecision(ctx, story, source, scored, filterResult.keywordPasses, log)

	select {
	case <-ctx.Done():
		return true, nil
	default:
	}

	if decision == config.Reject {
		return false, n.rejectVariant(broadcastClient, dig, keys.current)
	}

	if decision == config.Retry {
		n.metrics.ScoreDeferred.Add(1)

		return false, nil
	}

	message := broadcast.Story{
		Title:   story.Title,
		URL:     deliveryURL(story.Link),
		Summary: cleanSummary(story.Description),
		Score:   scored.value,
		Reason:  scored.reason,
	}

	entry := &digestEntry{Story: message, StoryID: keys.current, Published: story.PublishedAtParsed}

	return n.deliver(ctx, broadcastClient, dig, entry, log)
}

func (n *News) storyForTarget(
	target broadcast.Broadcast, story *parser.Item, subscription string, matches bool,
) *parser.Item {
	if !matches {
		return nil
	}

	if n.cfg.Feed == nil || target != n.cfg.Feed {
		return story
	}

	// A far-future timestamp could pin an item in the bounded history.
	const clockSkew = 5 * time.Minute
	if story.PublishedAtParsed.After(time.Now().Add(clockSkew)) || story.IsFeedLink() {
		return nil
	}

	// Sanitize before deriving the public ID, without changing other targets'
	// keys. A fragment may point back to the subscription with its private query.
	public := *story

	public.Link = deliveryURL(story.Link)
	if normalizeURL(public.Link) == normalizeURL(deliveryURL(subscription)) {
		return nil
	}

	return &public
}

func (n *News) rejectVariant(target broadcast.Broadcast, dig *digest, storyID string) error {
	n.metrics.ScoreRejected.Add(1)

	// A rejected variant cannot invalidate a pending winner. Other variants
	// must still reach scoring so a higher-ranked one can replace it.
	if dig != nil && slices.ContainsFunc(dig.Entries, func(e *digestEntry) bool { return e.StoryID == storyID }) {
		return nil
	}

	return n.markSent(target, storyID)
}

// Relative story links can inherit credentials from a private feed URL.
// Never persist or broadcast that userinfo.
func deliveryURL(raw string) string {
	link, err := url.Parse(raw)
	if err != nil {
		return ""
	}

	if link.User == nil {
		return raw
	}

	link.User = nil

	return link.String()
}

func (n *News) alreadyHandled(name string, keys storyIdentity) (bool, error) {
	sent, err := n.cfg.Store.ClaimKey(name, keys.current, keys.legacy)
	if err != nil {
		n.metrics.StorageFailure()

		return false, fmt.Errorf("checking if story was already sent: %w", err)
	}

	if sent || n.queue(name).contains(keys.current) {
		return true, nil
	}

	return n.dropped(name, keys.current)
}

func (n *News) deliver(ctx context.Context, broadcastClient broadcast.Broadcast, dig *digest,
	entry *digestEntry, log *logger.Log,
) (bool, error) {
	select {
	case <-ctx.Done():
		return true, nil
	default:
	}

	if dig != nil {
		dig.add(entry)
		n.observeDepth()

		return false, nil
	}

	q := n.queue(broadcastClient.Name())
	if len(q.Retries) >= maxRetries {
		return false, errBackpressure
	}

	err := n.admit(ctx, broadcastClient, entry, log)

	return ctx.Err() != nil || n.persistErr != nil, err
}

type sourceFilterResult struct {
	matchesSource bool
	keywordPasses bool
}

func (n *News) storyPassesSourceFilters(story *parser.Item, source *config.Source) sourceFilterResult {
	hasScoreAlternative := n.scorer != nil || source.MinHackerNewsScore != nil
	if source.MatchKeywordsOrScore && hasScoreAlternative {
		keywordPasses := sourceIncludesKeywords(
			story.Title, source.MustIncludeKeywords, source.MatchKeywordsAsWords)

		return sourceFilterResult{
			matchesSource: storyPassesRequiredFilters(story, source),
			keywordPasses: keywordPasses,
		}
	}

	return sourceFilterResult{
		matchesSource: storyMatchesConfig(story, source),
		keywordPasses: false,
	}
}

// A passing OR alternative wins. Otherwise only an explicit reject on error
// marks the story seen. Low scores can rise and always remain retryable.
func (n *News) scoreDecision(
	ctx context.Context,
	story *parser.Item,
	source *config.Source,
	scored scoredStory,
	keywordPasses bool,
	log *logger.Log,
) config.ErrorPolicy {
	if keywordPasses || scored.decision == config.Accept || ctx.Err() != nil {
		return config.Accept
	}

	if source.MinHackerNewsScore == nil {
		if scored.decision == "" {
			return config.Accept // no score filters
		}

		return scored.decision
	}

	hn := n.hackerNewsDecision(ctx, story, source, log)
	if hn == config.Retry && scored.decision == config.Reject {
		return config.Reject
	}

	return hn
}

func onError(policy config.ErrorPolicy) config.ErrorPolicy {
	if policy == "" {
		return config.Accept
	}

	return policy
}

func (n *News) hackerNewsDecision(
	ctx context.Context,
	story *parser.Item,
	source *config.Source,
	log *logger.Log,
) config.ErrorPolicy {
	policy := onError(n.cfg.HackerNewsErrorPolicy)
	if n.hackerNewsClient == nil {
		n.metrics.HNFailures.Add(1)
		log.Warn("Hacker News score client is unavailable; policy=" + string(policy))

		return policy
	}

	key := scoreKey(story.CommentsURL)

	entry, hit := n.scores.get(key)
	score := entry.value

	if !hit {
		var err error

		score, err = n.hackerNewsClient.StoryScore(ctx, story.CommentsURL)
		if err != nil {
			n.metrics.HNFailures.Add(1)
			log.WarnErr("fetching Hacker News story score; policy="+string(policy), err)

			return policy
		}

		if key != "" {
			n.scores.put(key, score, scoreTTL)
		}
	}

	if score < *source.MinHackerNewsScore {
		return config.Retry
	}

	return config.Accept
}

func (n *News) markSent(broadcastClient broadcast.Broadcast, storyID string) error {
	err := n.cfg.Store.PutKey(broadcastClient.Name(), storyID)
	if err != nil {
		n.metrics.StorageFailure()

		return fmt.Errorf("registering story as sent: %w", err)
	}

	return nil
}

type scoredStory struct {
	value    float64
	reason   string
	decision config.ErrorPolicy // empty when relevance scoring is disabled
}

// scoreStory keeps low scores retryable regardless of the error policy.
func (n *News) scoreStory(ctx context.Context, source *config.Source, title string, log *logger.Log) scoredStory {
	activeScorer := n.scorer
	if sourceScorer, ok := n.sourceScorers[source]; ok {
		activeScorer = sourceScorer
	}

	if activeScorer == nil {
		return scoredStory{value: 0, reason: "", decision: ""}
	}

	ctx, cancel := context.WithTimeout(ctx, scoringTimeout)
	defer cancel()

	score, err := activeScorer.Score(ctx, title)
	if err != nil {
		n.metrics.ScoreFailures.Add(1)

		policy := onError(n.cfg.ScoringErrorPolicy)
		log.WarnErr("scoring story; policy="+string(policy), err)

		return scoredStory{value: 0, reason: "", decision: policy}
	}

	minScore := n.cfg.Scoring.MinScore
	if source.MinScore != nil {
		minScore = *source.MinScore
	}

	decision := config.Retry
	if score.Value >= minScore {
		decision = config.Accept
	}

	return scoredStory{
		value:    score.Value,
		reason:   score.Reason,
		decision: decision,
	}
}

// storySummary returns the feed entry's own description when present, otherwise
// (if article summarization is enabled and an embedding scorer is available) it
// fetches the article and extracts its title-most-relevant sentence. Best-effort:
// any failure falls back to an empty summary.
func (n *News) storySummary(ctx context.Context, story broadcast.Story, log *logger.Log) string {
	if story.Summary != "" {
		return story.Summary
	}

	if n.cfg.Scoring == nil || !n.cfg.Scoring.SummarizeArticles {
		return ""
	}

	summarizer, ok := n.scorer.(scorer.Summarizer)
	if !ok {
		return "" // summarization needs the embedding provider
	}

	key := normalizeURL(story.URL)
	if key == "" {
		return ""
	}

	if summary, hit := n.summaries.get(key); hit {
		return summary.value
	}

	text, err := n.fetchArticle(ctx, story.URL)
	if err != nil {
		n.metrics.SummaryFailures.Add(1)
		log.WarnErr("fetching article for summary", err)

		return ""
	}

	sentence, err := summarizer.Summarize(ctx, story.Title, text)
	if err != nil {
		n.metrics.SummaryFailures.Add(1)
		log.WarnErr("summarizing article", err)

		return ""
	}

	summary := cleanSummary(sentence)
	if summary != "" {
		n.summaries.put(key, summary, summaryTTL)
	}

	return summary
}

const maxSummaryLen = 280

var (
	htmlTagRe = regexp.MustCompile(`<[^>]*>`)

	// feedBoilerplateRe matches aggregator metadata (notably hnrss) so we don't
	// leak the originating site, its comment links, points, or comment counts.
	feedBoilerplateRe = regexp.MustCompile(
		`(?i)\s*(?:article url|comments url)\s*:\s*\S+|\s*points\s*:\s*\d+|\s*#\s*comments\s*:\s*\d+`)
)

// cleanSummary strips HTML, aggregator boilerplate, and whitespace from a feed
// description, then truncates to a short single-line snippet for broadcasting.
func cleanSummary(raw string) string {
	if raw == "" {
		return ""
	}

	text := htmlTagRe.ReplaceAllString(raw, " ")
	text = html.UnescapeString(text)
	text = feedBoilerplateRe.ReplaceAllString(text, " ")
	text = strings.Join(strings.Fields(text), " ")

	runes := []rune(text)
	if len(runes) > maxSummaryLen {
		text = strings.TrimSpace(string(runes[:maxSummaryLen])) + "…"
	}

	return text
}

func storyMatchesConfig(story *parser.Item, source *config.Source) bool {
	if !storyPassesRequiredFilters(story, source) {
		return false
	}

	if len(source.MustIncludeKeywords) != 0 {
		if !sourceIncludesKeywords(story.Title, source.MustIncludeKeywords, source.MatchKeywordsAsWords) {
			return false
		}
	}

	return true
}

func storyPassesRequiredFilters(story *parser.Item, source *config.Source) bool {
	return storyPassesRequiredFiltersAt(story, source, time.Now())
}

func storyPassesRequiredFiltersAt(story *parser.Item, source *config.Source, now time.Time) bool {
	if story.PublishedAtParsed.IsZero() {
		return false
	}

	cutoff := source.IgnoreStoriesBefore
	if source.StoryWindow > 0 {
		cutoff = now.Add(-source.StoryWindow)
	}

	if story.PublishedAtParsed.Before(cutoff) {
		return false
	}

	if len(source.MustExcludeKeywords) != 0 {
		if sourceIncludesKeywords(story.Title, source.MustExcludeKeywords, source.MatchKeywordsAsWords) {
			return false
		}
	}

	return true
}

func sourceIncludesKeywords(target string, keywords []string, matchAsWords bool) bool {
	if matchAsWords {
		return includesWholeWordKeywords(target, keywords)
	}

	return includesKeywords(target, keywords)
}

func includesKeywords(target string, keywords []string) bool {
	if len(keywords) == 0 {
		return false
	}

	target = strings.ToLower(target)

	for _, keyword := range keywords {
		keyword = strings.ToLower(strings.TrimSpace(keyword))
		if keyword != "" && strings.Contains(target, keyword) {
			return true
		}
	}

	return false
}

func includesWholeWordKeywords(target string, keywords []string) bool {
	target = strings.ToLower(target)

	for _, keyword := range keywords {
		keyword = strings.ToLower(strings.TrimSpace(keyword))
		if keyword != "" && containsWholeKeyword(target, keyword) {
			return true
		}
	}

	return false
}

func containsWholeKeyword(target, keyword string) bool {
	for searchFrom := 0; searchFrom <= len(target); {
		relativeStart := strings.Index(target[searchFrom:], keyword)
		if relativeStart < 0 {
			return false
		}

		start := searchFrom + relativeStart
		end := start + len(keyword)
		beforeWord := false

		if start > 0 {
			before, _ := utf8.DecodeLastRuneInString(target[:start])
			beforeWord = isKeywordWordRune(before)
		}

		afterWord := false

		if end < len(target) {
			after, _ := utf8.DecodeRuneInString(target[end:])
			afterWord = isKeywordWordRune(after)
		}

		if !beforeWord && !afterWord {
			return true
		}

		searchFrom = end
	}

	return false
}

func isKeywordWordRune(value rune) bool {
	return unicode.IsLetter(value) || unicode.IsNumber(value) || value == '_'
}

type storyIdentity struct {
	current string
	legacy  string
}

func storyKeys(story *parser.Item, source *config.Source) storyIdentity {
	published := ""
	if source.StatusPage {
		published = story.PublishedAt
	}

	if strings.TrimSpace(story.Link) != "" {
		current := normalizeURL(story.Link, source.ExtraTrackingParams...)
		legacy := normalizeURL(story.Link, "ref", "source")

		return storyIdentity{current: hashStory(published + current), legacy: hashStory(published + legacy)}
	}

	// No old empty-link alias: it conflated unrelated feeds and stories.
	identity := "id\x00" + strings.TrimSpace(story.ID)
	if strings.TrimSpace(story.ID) == "" {
		date := story.PublishedAt
		if !story.PublishedAtParsed.IsZero() {
			date = story.PublishedAtParsed.UTC().Format(time.RFC3339Nano)
		}

		identity = "title\x00" + story.Title + "\x00" + date
	}

	return storyIdentity{
		current: hashStory("linkless\x00" + source.URL + "\x00" + published + "\x00" + identity),
		legacy:  "",
	}
}

func hashStory(value string) string {
	hash := md5.Sum([]byte(value)) //nolint:gosec // preserve existing story IDs

	return hex.EncodeToString(hash[:])
}

// trackingParams are query parameters that identify a referral, not the content,
// so the same article shared via different sources dedups to one story.
//
//nolint:gochecknoglobals // read-only lookup table
var trackingParams = map[string]bool{
	"fbclid": true, "gclid": true, "msclkid": true, "igshid": true,
	"mc_cid": true, "mc_eid": true, "ref_src": true,
	"cmpid": true, "spm": true,
}

// normalizeURL lower-cases the host and strips the fragment and tracking query
// parameters so cosmetically different links to the same article collide.
func normalizeURL(raw string, extra ...string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}

	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Fragment = ""

	if parsed.RawQuery != "" {
		query := parsed.Query()
		for key := range query {
			lowered := strings.ToLower(key)
			if strings.HasPrefix(lowered, "utm_") || trackingParams[lowered] || slices.Contains(extra, lowered) {
				query.Del(key)
			}
		}

		parsed.RawQuery = query.Encode()
	}

	return parsed.String()
}
