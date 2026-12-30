package article_test

import (
	"mynews/internal/pkg/article"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPreviewArticle(t *testing.T) {
	t.Parallel()

	const page = `<p>Not in the article.</p><main><p>Unrelated homepage copy.</p>
		<nav><article><p>This is a navigation panel disguised as an article.</p></article></nav>
		<article><header><p>By Someone</p></header>
		<p>Real <em>reporting</em> &amp; <a href="/news">analysis</a>.<script>alert(1)</script><br>Next line.</p>
		<div aria-hidden="TRUE"><p>Invisible</p></div><p hidden>Secret</p><p style="display: none !important">More</p>
		<p class="visually-hidden">Hidden</p><template><p>Template</p></template>
		<div id="cookie-notice"><p>We use tracking.</p></div><p>We use cookies to improve your experience.</p>
		<p><a href="/more">Find out more about today's top headlines in the news</a></p>
		<aside><p>More news</p></aside><footer><p>Footer</p></footer>
		<p>Second<span style="visibility: hidden"> invisible</span> paragraph with <strong>facts</strong>.
		<p>Third unfinished paragraph</article></main>`

	got := article.ExtractPreview([]byte(page))
	want := []string{
		"Real reporting & analysis. Next line.", "Second paragraph with facts.", "Third unfinished paragraph",
	}

	if got.Truncated || !slices.Equal(got.Paragraphs, want) {
		t.Fatalf("unexpected preview: %+v", got)
	}
}

func TestPreviewFallback(t *testing.T) {
	t.Parallel()

	const prose = "This is a full paragraph of ordinary reporting for interested readers."

	for _, page := range []string{
		"<main><p>" + prose + "</main><p>Other text",
		"<body><p>" + prose,
		"<article><p>Card</article><article><p>" + prose,
	} {
		got := article.ExtractPreview([]byte(page))
		if !slices.Equal(got.Paragraphs, []string{prose}) || got.Truncated {
			t.Errorf("unexpected fallback: %+v", got)
		}
	}
}

func TestPreviewUnavailable(t *testing.T) {
	t.Parallel()

	const restricted = `<p>Do not return this content, even if it looks exactly like ordinary prose.</p>`

	for _, page := range []string{
		"", `<html><nav>` + restricted, `<script>` + restricted, `<article hidden>` + restricted,
		`<main><p> </p><p><a href="/">Go home</a></p></main>`,
		`<section class="paywall">` + restricted,
		`<article>` + restricted + `<p>Subscribe to continue reading</p></article>`,
		`<article>` + restricted + `<h2>Sign in to continue reading</h2></article>`,
		`<meta itemprop="isAccessibleForFree" content="false">` + restricted,
		`<script type="application/ld+json">{"isAccessibleForFree":false}</script>` + restricted,
		`<article><p>We use cookies to provide you with our services.</p></article>`,
		`<div style="opacity:0">` + restricted,
		`<div class="d-none">` + restricted,
		`<div class="page hidden wrapper">` + restricted,
		`<div class="sr-only">` + restricted,
		`<div class="is-hidden">` + restricted,
		"<article><p>\xff" + restricted,
	} {
		if got := article.ExtractPreview([]byte(page)); len(got.Paragraphs) != 0 {
			t.Errorf("unexpected content for %q: %+v", page, got)
		}
	}
}

func TestPreviewGateSignals(t *testing.T) {
	t.Parallel()

	const body = `<main><p>Reporting behind a gate is not available for a public preview.</p></main>`

	for _, notice := range []string{
		`<aside><p>Subscribe to continue reading</p></aside>`,
		`<dialog><div class="paywall"><button>Unlock</button></div></dialog>`,
		`<form><button>Log in to read more</button></form>`,
		`<div hidden><span data-paywalled="true">Unlock</span></div>`,
		`<div aria-hidden="true"><p>Subscribers only</p></div>`,
		`<h2><a>Subscribe</a> to continue reading</h2>`,
		`<h2>Sign&nbsp;<em>in</em>   to <strong>read</strong> more</h2>`,
		`<aside><b>Sub</b>scribe to continue reading</aside>`,
	} {
		if got := article.ExtractPreview([]byte(body + notice)); len(got.Paragraphs) != 0 {
			t.Errorf("returned gated content for %q", notice)
		}
	}
}

func TestPreviewMainProse(t *testing.T) {
	t.Parallel()

	const (
		teaser = `<article><p>A brief teaser for an unrelated story with a long headline.</p></article>`
		story  = `The city council published the dates and costs for the new transit network.`
	)

	want := []string{story, story, story, story}
	main := `<main><p>` + strings.Join(want, `</p><p>`) + `</p></main>`

	for _, page := range []string{
		`<div class="container overflow-hidden relative">` + main + `</div>`,
		`<div class="md:hidden not-hidden">` + main + `</div>`,
		main + teaser, teaser + main,
	} {
		if got := article.ExtractPreview([]byte(page)); !slices.Equal(got.Paragraphs, want) {
			t.Errorf("lost main story: %+v", got)
		}
	}
}

func TestPreviewLimits(t *testing.T) {
	t.Parallel()

	const limit = 64 << 10

	long := article.ExtractPreview([]byte("<article><p>" + strings.Repeat("€", limit)))
	if !long.Truncated || len(long.Paragraphs) != 1 || len(long.Paragraphs[0]) != limit-1 ||
		!utf8.ValidString(long.Paragraphs[0]) {
		t.Fatal("expected UTF-8 safe truncation")
	}

	exact := article.ExtractPreview([]byte("<main><p>" + strings.Repeat("x", limit)))
	if exact.Truncated || len(exact.Paragraphs) != 1 || len(exact.Paragraphs[0]) != limit {
		t.Fatal("exact fit should not be truncated")
	}

	many := article.ExtractPreview([]byte(strings.Repeat("<p>Real reporting here.</p>", 301)))
	if !many.Truncated || len(many.Paragraphs) != 300 {
		t.Fatalf("got %d paragraphs, truncated=%t", len(many.Paragraphs), many.Truncated)
	}
}
