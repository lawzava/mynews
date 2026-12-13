package scorer

import (
	"context"
	"regexp"
	"strings"
)

// Keep technical names like .NET, Node.js, C++ and C# intact. Hyphens and
// slashes separate terms, so "AI-powered" and "AI/ML" both contain "AI".
var (
	keywordRe = regexp.MustCompile(`\.?[\pL\pM\pN_]+(?:\.[\pL\pM\pN_]+)*(?:(?:\+\+|#)[\pL\pM\pN_]*)?`)
	pluralRe  = regexp.MustCompile(`^[a-z]{2,}[a-hj-rtv-z]s$`)
	cppRe     = regexp.MustCompile(`^c\+\+\d+$`)
)

func keywordTokens(text string) []string {
	terms := keywordRe.FindAllString(strings.ToLower(text), -1)
	for index, term := range terms {
		if term != ".net" {
			term = strings.TrimPrefix(term, ".")
		}

		// Fold only a simple final s on English words of at least four
		// letters. Leave short names and endings like ss, is and us alone.
		if pluralRe.MatchString(term) && !isStopWord(term) && !isStopWord(strings.TrimSuffix(term, "s")) {
			term = strings.TrimSuffix(term, "s")
		}

		terms[index] = term
	}

	return terms
}

// KeywordScorer scores stories using simple keyword matching against interests.
// This is a minimal fallback when embedding models are not desired.
type KeywordScorer struct {
	interests []keywordInterest
}

type keywordInterest struct {
	text  string
	terms []string
}

// NewKeywordScorer creates a keyword-based scorer.
func NewKeywordScorer(cfg Config) (*KeywordScorer, error) {
	keywordScorer := &KeywordScorer{
		interests: make([]keywordInterest, 0, len(cfg.Interests)),
	}

	// Extract keywords from each interest phrase
	for _, interest := range cfg.Interests {
		keywordScorer.interests = append(keywordScorer.interests, keywordInterest{
			text:  interest,
			terms: extractKeywords(interest),
		})
	}

	return keywordScorer, nil
}

// Score computes a relevance score based on keyword matching.
func (k *KeywordScorer) Score(_ context.Context, title string) (Score, error) {
	titleTerms := make(map[string]bool)
	for _, term := range keywordTokens(title) {
		titleTerms[term] = true
		if cppRe.MatchString(term) {
			titleTerms["c++"] = true
		}
	}

	maxScore := 0.0
	bestMatch := ""

	for _, interest := range k.interests {
		matchCount := 0

		for _, term := range interest.terms {
			if titleTerms[term] {
				matchCount++
			}
		}

		if matchCount > 0 {
			score := float64(matchCount) / float64(len(interest.terms))
			if score > maxScore {
				maxScore = score
				bestMatch = interest.text
			}
		}
	}

	return Score{
		Value:  maxScore,
		Reason: bestMatch,
	}, nil
}

// Name returns the scorer identifier.
func (k *KeywordScorer) Name() string {
	return ProviderKeyword
}

// Derive returns a keyword scorer for the given interests.
//
//nolint:ireturn // satisfies the Scorer factory contract
func (k *KeywordScorer) Derive(interests []string) (Scorer, error) {
	if len(interests) == 0 {
		return k, nil
	}

	derived, err := NewKeywordScorer(Config{
		Provider:  ProviderKeyword,
		Interests: interests,
		ModelDir:  "",
		ModelName: "",
	})
	if err != nil {
		return nil, err
	}

	return derived, nil
}

// Close is a no-op for keyword scorer.
func (k *KeywordScorer) Close() error {
	return nil
}

func isStopWord(word string) bool {
	switch word {
	case "as", "it", "if", "i", "this", "that", "a", "an", "the", "and", "or",
		"of", "in", "to", "for", "with", "on", "at", "by", "from", "is",
		"are", "was", "were", "be", "been", "being", "have", "has", "had", "do",
		"does", "did", "will", "would", "could", "should", "may", "might", "must", "shall",
		"about", "into", "through", "during", "before", "after", "above", "below",
		"between", "under", "again", "further", "then", "once", "here", "there", "when",
		"where", "why", "how", "all", "each", "few", "more", "most", "other", "some",
		"such", "no", "nor", "not", "only", "own", "same", "so", "than", "too",
		"very", "just", "also", "now", "new":
		return true
	default:
		return false
	}
}

// extractKeywords extracts meaningful keywords from an interest phrase.
func extractKeywords(phrase string) []string {
	words := keywordTokens(phrase)
	keywords := make([]string, 0, len(words))
	seen := make(map[string]bool)

	for _, word := range words {
		if isStopWord(word) || seen[word] {
			continue
		}

		keywords = append(keywords, word)
		seen[word] = true
	}

	return keywords
}
