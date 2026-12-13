package scorer //nolint:testpackage // Offline evaluation uses the production tokenizer and cosine.

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/csv"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

type evalStory struct {
	title, description, domain, topics, event, quality string
	age, points                                        float64
	vector                                             []float32
}

type evalHit struct {
	story *evalStory
	score float64
}

type evalMetrics struct {
	precision, recall, fpr, duplicates, age float64
	domains, useful, missing                int
}

func evalPositives(rows []evalHit, topic string) int {
	var count int

	for _, row := range rows {
		if strings.Contains(row.story.topics, topic) {
			count++
		}
	}

	return count
}

// Maximize F1 on descending scores. Evaluate only complete ties and prefer the higher cut.
func evalCalibrate(rows []evalHit, topic string) float64 {
	positives := evalPositives(rows, topic)

	var (
		hits      int
		best, cut float64
	)

	for idx, row := range rows {
		if row.score < 0 {
			break
		}

		if strings.Contains(row.story.topics, topic) {
			hits++
		}

		if idx+1 < len(rows) && rows[idx+1].score == row.score {
			continue
		}

		f1 := 2 * float64(hits) / float64(positives+idx+1)
		if f1 > best {
			best, cut = f1, row.score
		}
	}

	return cut
}

const (
	evalK      = 10
	evalUseful = "useful"
)

func evalMeasure(rows []evalHit, topic string, cut float64) evalMetrics {
	var result evalMetrics

	selected := sort.Search(len(rows), func(i int) bool { return rows[i].score < cut })
	hits := evalPositives(rows[:selected], topic)
	positives := evalPositives(rows, topic)
	result.recall = float64(hits) / float64(positives)
	result.fpr = float64(selected-hits) / float64(len(rows)-positives)
	result.precision = float64(evalPositives(rows[:evalK], topic)) / evalK

	events := make(map[string]bool)
	domains := make(map[string]bool)

	for _, row := range rows[:evalK] {
		story := row.story

		if story.event != "" && events[story.event] {
			result.duplicates++
		}

		events[story.event] = true
		domains[story.domain] = true
		result.age += story.age

		switch story.quality {
		case evalUseful:
			result.useful++
		case "":
			result.missing++
		}
	}

	result.duplicates /= evalK
	result.age /= evalK
	result.domains = len(domains)

	return result
}

func TestEvalMetrics(t *testing.T) {
	t.Parallel()

	// Two hits and one false alarm at threshold; one missed positive outside the ten.
	rows := make([]evalHit, 12)
	for i := range rows {
		rows[i].story = new(evalStory)
		rows[i].story.domain = "one"
		rows[i].story.age = 24
		rows[i].score = float64(len(rows) - i)
	}

	rows[0].story.topics = "AD"
	rows[1].story.topics = "A"
	rows[11].story.topics = "A"
	rows[0].story.domain = "two"
	rows[0].story.event = "1"
	rows[2].story.event = rows[0].story.event
	rows[1].story.quality = evalUseful
	rows[2].story.quality = "noise"
	rows[3].story.quality = "uncertain"

	got := evalMeasure(rows, "A", 10)
	want := evalMetrics{
		precision: 0.2, recall: 2.0 / 3, fpr: 1.0 / 9, duplicates: 0.1,
		age: 24, domains: 2, useful: 1, missing: 7,
	}

	if got != want {
		t.Errorf("metrics = %+v, want %+v", got, want)
	}

	// A tied negative must count with the positive. The best cut is now the first row.
	rows[2].score = rows[1].score
	rows[11].story.topics = ""

	for i := 3; i < 9; i++ {
		rows[i].score = rows[1].score
	}

	if cut := evalCalibrate(rows, "A"); cut != 12 {
		t.Errorf("threshold = %v, want 12", cut)
	}
}

func evalCheckedFile(t *testing.T, path, digest string) []byte {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if fmt.Sprintf("%x", sha256.Sum256(data)) != digest {
		t.Fatalf("unexpected SHA-256 for %s", path)
	}

	return data
}

// Verify the pinned files before calling the same local-only loader as production.
func evalModel(t *testing.T, root string) *model2Vec {
	t.Helper()

	t.Chdir(root)

	dir := sanitizeModelName(DefaultModelName)
	config := filepath.Join(dir, configFileName)
	vocabularyPath := filepath.Join(dir, tokenizerFileName)
	weights := filepath.Join(dir, modelFileName)

	evalCheckedFile(t, config, "63c00d90824c832c04ec1d02b6a983fb90489bf049f29fbff15ba481b8a432ee")
	evalCheckedFile(t, vocabularyPath, "7d75cbc54318138807c401b0f0c9721117c628b39de8e8e0edb6cb17e0ee7d18")
	evalCheckedFile(t, weights, "07609e5bd33aad37900b3fd62f4ec96f6daec88ca4d46b9d8b928bfababf6ea0")

	model, err := loadLocalModel2Vec(dir)
	if err != nil {
		t.Fatal(err)
	}

	return model
}

type evalSplit struct {
	history, calibration, test []evalHit
}

func (split *evalSplit) add(story *evalStory, published time.Time) {
	end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	calibrationEnd := end.AddDate(0, 0, -6)
	hit := evalHit{story: story, score: 0}

	switch {
	case published.Before(calibrationEnd.AddDate(0, 0, -3)):
		split.history = append(split.history, hit)
	case published.Before(calibrationEnd):
		story.age = calibrationEnd.Sub(published).Hours()

		split.calibration = append(split.calibration, hit)
	default:
		story.age = end.Sub(published).Hours()

		split.test = append(split.test, hit)
	}
}

func evalCorpus(t *testing.T) evalSplit {
	t.Helper()

	const digest = "4d4552f781bfe648c07cc4105121f97f0e83b17d980b9a9c0088698c7db5e551"

	data := evalCheckedFile(t, "testdata/headlines.csv", digest)

	records, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	if err != nil {
		t.Fatal(err)
	}

	var (
		split    evalSplit
		snippets int
	)

	ids := make(map[string]bool)

	for _, row := range records[1:] {
		published, err := time.Parse(time.RFC3339, row[1])
		if err != nil {
			t.Fatal(err)
		}

		points, err := strconv.Atoi(row[3])
		if err != nil || ids[row[0]] {
			t.Fatalf("invalid record %s", row[0])
		}

		ids[row[0]] = true
		if row[5] != "" {
			snippets++
		}

		story := &evalStory{
			domain: row[2], points: float64(points), title: row[4], description: row[5],
			topics: row[6], event: row[7], quality: row[8], age: 0, vector: nil,
		}
		split.add(story, published)
	}

	if len(ids) != 350 || snippets != 40 {
		t.Fatalf("got %d IDs and %d snippets", len(ids), snippets)
	}

	return split
}

func evalScore(t *testing.T, scorer Scorer, text string) float64 {
	t.Helper()

	score, err := scorer.Score(t.Context(), text)
	if err != nil {
		t.Fatal(err)
	}

	return score.Value
}

func evalSort(rows []evalHit) {
	slices.SortStableFunc(rows, func(a, b evalHit) int { return cmp.Compare(b.score, a.score) })
}

// Suppressed items remain in the denominators but are never selected.
func evalSuppress(rows []evalHit) int {
	kept := make([]evalHit, 0, len(rows))

	for i, row := range rows {
		if slices.ContainsFunc(kept, func(other evalHit) bool {
			return cosineSimilarity(row.story.vector, other.story.vector) >= 0.8
		}) {
			rows[i].score = -1
		} else {
			kept = append(kept, row)
		}
	}

	evalSort(rows)

	return len(rows) - len(kept)
}

const (
	evalAI       = "AI"
	evalOriginal = "original"
)

type evalRanker struct {
	interests       []string
	keyword         *KeywordScorer
	title, feedback Scorer
}

// For these fixed profiles only, 8a8db21's punctuation and stop-word
// filters do nothing. Its length filter drops the whole "AI" interest.
func evalSubstring(interests []string, title string) float64 {
	title = strings.ToLower(title)
	best := 0.0

	for _, interest := range interests {
		if interest == evalAI {
			continue
		}

		words := strings.Fields(strings.ToLower(interest))
		matches := 0

		for _, word := range words {
			if strings.Contains(title, word) {
				matches++
			}
		}

		best = max(best, float64(matches)/float64(len(words)))
	}

	return best
}

func (r evalRanker) score(t *testing.T, method string, story *evalStory) float64 {
	t.Helper()

	if method == evalOriginal {
		return evalSubstring(r.interests, story.title)
	}

	keyword := evalScore(t, r.keyword, story.title)
	if method == ProviderKeyword {
		return keyword
	}

	title := evalScore(t, r.title, story.title)
	if method == "title" {
		return title
	}

	weighted := title
	if story.description != "" {
		weighted = 0.75*title + 0.25*evalScore(t, r.title, story.description)
	}

	if method == "weighted" {
		return weighted
	}

	popularity := math.Min(1, math.Log10(story.points/100))
	hybrid := 0.6*weighted + 0.2*keyword + 0.1*popularity + 0.1*math.Exp2(-story.age/48)

	if method == "feedback" {
		return 0.75*hybrid + 0.25*evalScore(t, r.feedback, story.title)
	}

	return hybrid
}

func (r evalRanker) report(t *testing.T, split evalSplit, topic, method string) string {
	t.Helper()

	rank := func(rows []evalHit) ([]evalHit, int) {
		ranked := slices.Clone(rows)
		for i, row := range ranked {
			ranked[i].score = r.score(t, method, row.story)
		}

		evalSort(ranked)

		if method == "dedup" {
			return ranked, evalSuppress(ranked)
		}

		return ranked, 0
	}
	calibration, _ := rank(split.calibration)
	cut := evalCalibrate(calibration, topic)
	test, removed := rank(split.test)
	metrics := evalMeasure(test, topic, cut)
	report := fmt.Sprintf("%s %-8s %.5f %.2f %6.3f %.3f %.2f %5.1f %7d %6d %7d %7d",
		topic, method, cut, metrics.precision, metrics.recall, metrics.fpr, metrics.duplicates,
		metrics.age, metrics.domains, metrics.useful, metrics.missing, removed)
	t.Log(report)

	if method == ProviderKeyword {
		want := map[string]float64{"A": 0.9, "D": 0.8, "P": 0.1}
		if metrics.precision != want[topic] {
			t.Errorf("%s keyword P@10 = %v, want %v", topic, metrics.precision, want[topic])
		}
	}

	return report
}

//nolint:ireturn // Derive returns the production Scorer interface.
func evalDerived(t *testing.T, model *model2Vec, interests []string) Scorer {
	t.Helper()

	base := EmbeddingScorer{model: model, interestTexts: nil, interestEmbeddings: nil}

	derived, err := base.Derive(interests)
	if err != nil {
		t.Fatal(err)
	}

	return derived
}

func evalExpectedReport(t *testing.T, withModel bool) []string {
	t.Helper()

	readme, err := os.ReadFile("testdata/README.md")
	if err != nil {
		t.Fatal(err)
	}

	_, table, _ := strings.Cut(string(readme), "```text\n")
	table, _, _ = strings.Cut(table, "\n```")

	var want []string

	for _, line := range strings.Split(table, "\n")[1:] {
		fields := strings.Fields(line)
		if withModel || (len(fields) > 1 && (fields[1] == evalOriginal || fields[1] == ProviderKeyword)) {
			want = append(want, line)
		}
	}

	return want
}

//nolint:paralleltest // Loading the pinned local model uses t.Chdir.
func TestEvalHeadlines(t *testing.T) {
	split := evalCorpus(t)
	methods := []string{evalOriginal, ProviderKeyword}
	root := os.Getenv("MYNEWS_EVAL_MODEL_DIR")
	want := evalExpectedReport(t, root != "")

	var model *model2Vec

	if root != "" {
		model = evalModel(t, root)

		methods = append(methods, "title", "weighted", "hybrid", "dedup", "feedback")

		for _, row := range slices.Concat(split.calibration, split.test) {
			row.story.vector = model.encode(row.story.title)
		}
	}

	t.Logf("history=%d calibration=%d test=%d", len(split.history), len(split.calibration), len(split.test))

	profiles := []struct {
		topic     string
		interests []string
	}{
		{"A", []string{"artificial intelligence", "machine learning", evalAI, "LLM"}},
		{"D", []string{"developer tools", "programming languages", "compiler", "debugger"}},
		{"P", []string{"digital privacy", "personal data", "surveillance", "tracking"}},
	}
	reports := make([]string, 0, len(methods)*len(profiles))

	for _, profile := range profiles {
		var likes []string

		for _, row := range split.history {
			if strings.Contains(row.story.topics, profile.topic) {
				likes = append(likes, row.story.title)
			}
		}

		t.Logf("%s positives: %d / %d / %d", profile.topic, len(likes),
			evalPositives(split.calibration, profile.topic), evalPositives(split.test, profile.topic))

		keyword, err := NewKeywordScorer(Config{
			Provider: ProviderKeyword, Interests: profile.interests,
			ModelName: "", ModelDir: "",
		})
		if err != nil {
			t.Fatal(err)
		}

		ranker := evalRanker{interests: profile.interests, keyword: keyword, title: nil, feedback: nil}

		if model != nil {
			ranker.title = evalDerived(t, model, profile.interests)
			ranker.feedback = evalDerived(t, model, likes)
		}

		for _, method := range methods {
			reports = append(reports, ranker.report(t, split, profile.topic, method))
		}
	}

	if !slices.Equal(reports, want) {
		t.Errorf("metrics differ from testdata/README.md; expected:\n%s", strings.Join(want, "\n"))
	}
}
