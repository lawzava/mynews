//nolint:testpackage // exercises the unexported splitSentences helper
package scorer

import "testing"

func TestSummarizeRequiresRelevantProse(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestModel(t, dir)

	scorer, err := NewEmbeddingScorer(Config{
		Provider: ProviderEmbedding, Interests: []string{testWorldToken}, ModelDir: dir, ModelName: testModelName,
	})
	if err != nil {
		t.Fatal(err)
	}

	const prose = "The world is changing rapidly as the climate warms."

	const policy = "Regulators around the world challenged the company's cookie policy."

	for _, test := range []struct{ title, body, want string }{
		{"unknown", prose, ""},
		{"Hello!", prose, ""},
		{testWorldToken, "This sentence contains nothing in the vocabulary.", ""},
		{testWorldToken, "We use cookies to improve your experience around the world. " + prose, prose},
		{testWorldToken, "By continuing to browse world news you agree to our use of cookies.", ""},
		{testWorldToken, "Our website uses cookies for visitors across the world. " + prose, prose},
		{testWorldToken, policy, policy},
		{testWorldToken, "Read our cookie policy for details about world news subscriptions.", ""},
		{testWorldToken, "Skip to main content and view the latest world headlines. " + prose, prose},
	} {
		got, summaryErr := scorer.Summarize(t.Context(), test.title, test.body)
		if summaryErr != nil || got != test.want {
			t.Errorf("summary for %q: %q, %v; want %q", test.title, got, summaryErr, test.want)
		}
	}
}

func TestSplitSentences(t *testing.T) {
	t.Parallel()

	body := "Too short to keep. " +
		"This sentence is comfortably longer than the minimum length threshold here! " +
		"And here is another sentence that also exceeds the minimum length requirement."

	got := splitSentences(body)

	if len(got) != 2 {
		t.Fatalf("got %d sentences, want 2: %#v", len(got), got)
	}

	for _, sentence := range got {
		if len(sentence) < minSentenceLen {
			t.Errorf("kept a too-short sentence: %q", sentence)
		}
	}
}
