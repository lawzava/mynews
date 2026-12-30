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

func TestDiscussionLimits(t *testing.T) {
	t.Parallel()

	const comment = `<tr class="athing comtr"><td><div class="commtext">Short.</div></td></tr>`

	many, _ := article.ExtractDiscussion([]byte("<table>" + strings.Repeat(comment, 301) + "</table>"))
	if !many.Truncated || len(many.Paragraphs) != 300 {
		t.Fatalf("got %d comments, truncated=%t", len(many.Paragraphs), many.Truncated)
	}

	const limit = 64 << 10

	long, _ := article.ExtractDiscussion([]byte(`<div class="toptext">` + strings.Repeat("€", limit) + "</div>"))
	if !long.Truncated || !slices.Equal(long.Paragraphs, []string{strings.Repeat("€", limit/len("€"))}) {
		t.Fatal("expected the post to stop at the last complete character within 64 KiB")
	}
}

func TestDiscussionGateSignals(t *testing.T) {
	t.Parallel()

	const page = `<div class="toptext">Why <i>subscribe</i> to read?</div>
		<table><tr class="athing comtr"><td><div class="commtext c00">I subscribe to read the news.</div></td></tr></table>`

	got, _ := article.ExtractDiscussion([]byte(page))
	if !slices.Equal(got.Paragraphs, []string{"Why subscribe to read?", "I subscribe to read the news."}) {
		t.Errorf("mistook user prose for an access notice: %+v", got)
	}

	for _, notice := range []string{
		`<aside><em>Sign in</em> to continue</aside>`,
		`<title data-paywall>Restricted</title>`,
		`<span class="titleline"><a class="paywall">Restricted</a></span>`,
		`<span class="onstory"><em data-paywall>Restricted</em></span>`,
		`<div class="toptext"><span data-paywall>Restricted</span></div>`,
		`<div class="commtext"><b class="paywall">Restricted</b></div>`,
		`<script type="application/ld+json">{"isAccessibleForFree":false}</script>`,
	} {
		if blocked, _ := article.ExtractDiscussion([]byte(page + notice)); len(blocked.Paragraphs) != 0 {
			t.Errorf("ignored access marker %q", notice)
		}
	}

	const articleBody = `<p>Ordinary readable reporting should still be blocked by a gate.</p>`
	if ordinary := article.ExtractPreview([]byte(articleBody + page)); len(ordinary.Paragraphs) != 0 {
		t.Errorf("ordinary article bypassed gate: %+v", ordinary)
	}
}

func TestDiscussionTitleGates(t *testing.T) {
	t.Parallel()

	const content = `<div class="toptext">Why?</div><p>Enough ordinary article text for a preview to appear.</p>`

	for _, title := range []string{
		`<title>Subscribe to read | Hacker News</title>`,
		`<span class="titleline"><a>Sign in to continue</a></span>`,
		`<span class="onstory">on: <a>Subscribers only</a></span>`,
		`<a href="login">login</a><span class="titleline"><a>To read a book</a></span>`,
	} {
		page := []byte(title + content)

		got, _ := article.ExtractDiscussion(page)
		if !slices.Equal(got.Paragraphs, []string{"Why?"}) {
			t.Errorf("mistook title for an access notice: %s", title)
		}

		if ordinary := article.ExtractPreview(page); len(ordinary.Paragraphs) != 0 {
			t.Errorf("ordinary article bypassed gate: %s", title)
		}
	}
}

func TestDiscussionCode(t *testing.T) {
	t.Parallel()

	const page = `<div class="toptext">Run<pre>echo
		test</pre>then<code>exit</code>now.<pre hidden>hidden</pre></div>
		<table><tr class="athing comtr"><td><div class="commtext">
		<pre><code>ls &amp;&amp; pwd<span hidden>hidden</span></code></pre>
		<pre style="display: none">hidden</pre><code aria-hidden="true">hidden</code>
		</div></td></tr></table>`

	got, _ := article.ExtractDiscussion([]byte(page))
	if !slices.Equal(got.Paragraphs, []string{"Run echo test then exit now.", "ls && pwd"}) {
		t.Fatalf("unexpected discussion code: %+v", got)
	}
}

func TestDiscussionStandaloneComment(t *testing.T) {
	t.Parallel()

	const row = `<tr class="athing"><td><span class="comhead"><a href="user?id=bob">bob</a></span>
		<div class="commtext c00">Standalone comment.</div></td></tr>`

	got, _ := article.ExtractDiscussion([]byte(`<table class="fatitem">` + row + `</table><table>` + row + `</table>`))
	if !slices.Equal(got.Paragraphs, []string{"bob: Standalone comment."}) || got.Truncated {
		t.Fatalf("unexpected standalone comment: %+v", got)
	}
}

func TestDiscussionPagination(t *testing.T) {
	t.Parallel()

	const page = `<div class="toptext">Question?</div><a class="morelink" href="item?id=2&amp;p=2">More</a>`

	got, _ := article.ExtractDiscussion([]byte(page))
	if !got.Truncated || !slices.Equal(got.Paragraphs, []string{"Question?"}) {
		t.Fatalf("expected a partial discussion without pagination text: %+v", got)
	}
}
