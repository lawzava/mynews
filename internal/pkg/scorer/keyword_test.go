package scorer_test

import (
	"mynews/internal/pkg/scorer"
	"testing"
)

func TestKeywordScorerBoundaries(t *testing.T) {
	t.Parallel()

	const (
		aiTerm   = "AI"
		news     = "news"
		llm      = "LLM"
		compiler = "compiler"
		aiTools  = "AI tools"
		goLang   = "Go"
		cpp      = "C++"
		dotNet   = ".NET"
	)

	for _, test := range []struct {
		interest string
		title    string
		want     float64
	}{
		{aiTools, "Gardening tools", 0.5},
		{aiTools, "Mailing toolsets", 0},
		{"AI/ML", "New (ai)-powered ML!", 1},
		{goLang, "Google and mango", 0},
		{goLang, "Learn GO: a guide", 1},
		{"the AI, AI and ML", "ML only", 0.5},
		{"AI as it is", aiTerm, 1},
		{"What does AI do", aiTerm, 0.5},
		{news, "Today's news", 1},
		{news, "A new development", 0},
		{aiTerm, "Data+AI", 1},
		{aiTerm, "What now...AI?", 1},
		{aiTerm, "Research +AI", 1},
		{llm, "The year in LLMs", 1},
		{"LLMs", "A local LLM", 1},
		{compiler, "When compilers surprise you", 1},
		{"compilers", "The compiler pipeline", 1},
		{compiler, "Decompilers and compilerism", 0},
		{llm, "Smalltalk and vLLMs", 0},
		{goLang, "Gos and ghosts", 0},
		{"loss", "Los Angeles", 0},
		{cpp, "Modern [c++], explained", 1},
		{cpp, "Modern C++20 explained", 1},
		{cpp, "Modern C++20ish explained", 0},
		{"C++20", "Modern C++23 explained", 0},
		{cpp, "Objective-C and C++ish", 0},
		{"C#", "C#'s new features", 1},
		{dotNet, "Net gains", 0},
		{dotNet, "Using .NET.", 1},
		{"Node.js", "Running NODE.JS!", 1},
		{"Rust", "trust and rusté", 0},
		{"the and for", "and for the", 0},
	} {
		cfg := scorer.Config{
			Provider: scorer.ProviderKeyword, Interests: []string{test.interest}, ModelDir: "", ModelName: "",
		}

		keywords, err := scorer.NewKeywordScorer(cfg)
		if err != nil {
			t.Fatal(err)
		}

		got, err := keywords.Score(t.Context(), test.title)
		if err != nil || got.Value != test.want {
			t.Errorf("%q against %q = %+v, %v; want %v", test.interest, test.title, got, err, test.want)
		}
	}
}

func TestKeywordScorerTie(t *testing.T) {
	t.Parallel()

	const first = "Rust"

	keywords, err := scorer.NewKeywordScorer(scorer.Config{
		Provider: scorer.ProviderKeyword, Interests: []string{first, "Python"}, ModelDir: "", ModelName: "",
	})
	if err != nil {
		t.Fatal(err)
	}

	for range 50 {
		got, scoreErr := keywords.Score(t.Context(), "Python and Rust")
		if scoreErr != nil || got.Reason != first {
			t.Fatalf("tie = %+v, %v; want first configured interest", got, scoreErr)
		}
	}
}
