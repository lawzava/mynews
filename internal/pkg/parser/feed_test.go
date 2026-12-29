package parser_test

import (
	"encoding/xml"
	"errors"
	"mynews/internal/pkg/parser"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

const rss = `<rss><channel><item/><item><pubDate>bad</pubDate></item>
<item><title>ok</title><link>story</link><guid>article</guid><pubDate>2026-08-26</pubDate></item></channel></rss>`

func feedServer(t *testing.T, body string) string {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/" {
			http.Redirect(writer, req, "/news/feed", http.StatusFound)

			return
		}

		_, _ = writer.Write([]byte(body))
	}))
	t.Cleanup(server.Close)

	return server.URL
}

func TestMixedRSS(t *testing.T) {
	t.Parallel()

	url := feedServer(t, "\ufeff"+rss)

	items, err := parser.ParseURL(t.Context(), url)
	if err != nil || len(items) != 1 || items[0].Link != url+"/news/story" {
		t.Fatalf("want one resolved story, got %+v, %v", items, err)
	}
}

func TestCachedFeedLink(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			writer.WriteHeader(http.StatusNotModified)

			return
		}

		writer.Header().Set("ETag", `"self"`)
		_, _ = writer.Write([]byte(`<feed xmlns="http://www.w3.org/2005/Atom">
			<entry><link href="#entry"/><updated>2026-08-26</updated></entry>
			<entry><link href="?article=1"/><updated>2026-08-26</updated></entry></feed>`))
	}))
	defer server.Close()

	for _, path := range []string{"", "/a/../feed.xml"} {
		checkFeedLink(t, server.URL+path+"?token=signed")
	}
}

func checkFeedLink(t *testing.T, address string) {
	t.Helper()

	cache := parser.NewCache([]string{address})

	for _, replay := range []bool{false, true} {
		got, err := cache.Fetch(t.Context(), address)
		if err != nil || got.NotModified != replay || len(got.Items) != 2 ||
			!got.Items[0].IsFeedLink() || got.Items[1].IsFeedLink() {
			t.Fatalf("incorrect self-link classification on replay=%t: %v", replay, err)
		}
	}
}

func TestAtomPreferences(t *testing.T) {
	t.Parallel()

	url := feedServer(t, `<feed xmlns="http://www.w3.org/2005/Atom"><entry>
		<id>tag:1</id><published>2026-08-25</published><updated>2026-08-26</updated>
		<link rel="alternate" type="application/json" href="/json"/>
		<link rel="alternate" type="text/html" href="/page"/><link rel="self" href="/self"/>
		</entry><entry><link href="next"/><link rel="enclosure" href="audio"/>
		<published>invalid</published><updated>2026-08-27</updated></entry><entry/></feed>`)

	items, err := parser.ParseURL(t.Context(), url)
	if err != nil || len(items) != 2 || items[0].ID != "tag:1" || items[0].PublishedAt != "2026-08-25" ||
		items[0].Link != url+"/page" || items[1].Link != url+"/news/next" || items[1].PublishedAt != "2026-08-27" {
		t.Fatalf("unexpected Atom results: %+v, %v", items, err)
	}
}

func TestAtomAlternateIRI(t *testing.T) {
	t.Parallel()

	url := feedServer(t, `<feed xmlns="http://www.w3.org/2005/Atom"><entry>
		<updated>2026-08-26</updated><link rel="self" href="/self"/>
		<link rel="http://www.iana.org/assignments/relation/alternate" href="page"/>
		</entry></feed>`)

	items, err := parser.ParseURL(t.Context(), url)
	if err != nil || len(items) != 1 || items[0].Link != url+"/news/page" {
		t.Fatalf("alternate relation: %+v, %v", items, err)
	}
}

func TestRSSPermalinkFallback(t *testing.T) {
	t.Parallel()

	url := feedServer(t, `<rss><channel>
		<item><guid>https://example.org/a</guid><pubDate>2026-08-26</pubDate></item>
		<item><guid isPermaLink="true">http://example.org/b</guid><pubDate>2026-08-26</pubDate></item>
		<item><guid isPermaLink="false">https://example.org/c</guid><pubDate>2026-08-26</pubDate></item>
		<item><guid>https://example.org/d</guid><link>/story</link><pubDate>2026-08-26</pubDate></item>
		<item><guid>/relative</guid><pubDate>2026-08-26</pubDate></item>
		<item><guid>ftp://example.org/e</guid><pubDate>2026-08-26</pubDate></item>
		<item><guid>https:opaque</guid><pubDate>2026-08-26</pubDate></item>
		</channel></rss>`)

	items, err := parser.ParseURL(t.Context(), url)

	want := []string{"https://example.org/a", "http://example.org/b", "", url + "/story", "", "", ""}
	if err != nil || len(items) != len(want) || items[2].ID != "https://example.org/c" {
		t.Fatalf("GUIDs: %+v, %v", items, err)
	}

	for idx, link := range want {
		if items[idx].Link != link {
			t.Errorf("item %d: link %q, want %q", idx, items[idx].Link, link)
		}
	}
}

func conditionalServer(t *testing.T) *httptest.Server {
	t.Helper()

	const modified = "Wed, 26 Aug 2026 10:00:00 GMT"

	var calls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		call := calls.Add(1)
		if call == 1 {
			writer.Header().Set("ETag", `"good"`)
			writer.Header().Set("Last-Modified", modified)
			_, _ = writer.Write([]byte(rss))

			return
		}

		if req.Header.Get("If-None-Match") != `"good"` || req.Header.Get("If-Modified-Since") != modified {
			t.Errorf("lost validators: %v", req.Header)
		}

		if call == 2 {
			writer.Header().Set("ETag", `"broken"`)
			_, _ = writer.Write([]byte("<rss>"))

			return
		}

		writer.WriteHeader(http.StatusNotModified)
	}))
	t.Cleanup(server.Close)

	return server
}

func TestCacheReplay(t *testing.T) {
	t.Parallel()

	server := conditionalServer(t)
	cache := parser.NewCache([]string{server.URL})

	first, err := cache.Fetch(t.Context(), server.URL)
	if err != nil || first.NotModified || len(first.Items) != 1 || first.Skipped != 2 {
		t.Fatalf("first fetch = %+v, %v", first, err)
	}

	first.Items[0].ID = ""

	_, err = cache.Fetch(t.Context(), server.URL)
	if err == nil {
		t.Fatal("accepted malformed feed")
	}

	checkConcurrentReplay(t, cache, server.URL)
}

func checkConcurrentReplay(t *testing.T, cache *parser.Cache, address string) {
	t.Helper()

	var group sync.WaitGroup

	for range 4 {
		group.Go(func() {
			result, err := cache.Fetch(t.Context(), address)
			if err != nil || !result.NotModified || len(result.Items) != 1 ||
				result.Items[0].ID != "article" || result.Skipped != 2 {
				t.Errorf("replay = %+v, %v", result, err)

				return
			}

			result.Items[0].ID = ""
		})
	}

	group.Wait()
}

func TestXMLCharset(t *testing.T) {
	t.Parallel()

	const asciiTitle = "plain text"

	for _, test := range []struct{ label, title, want string }{
		{"ISO-8859-1", "caf\xe9", "café"},
		{"Windows-1252", "\x80", "€"},
		{"ASCII", asciiTitle, asciiTitle},
	} {
		url := feedServer(t, `<?xml version="1.0" encoding="`+test.label+`"?><rss><channel><item><title>`+
			test.title+`</title><pubDate>2026-08-26</pubDate></item></channel></rss>`)

		items, err := parser.ParseURL(t.Context(), url)
		if err != nil || len(items) != 1 || items[0].Title != test.want {
			t.Errorf("%s: %+v, %v", test.label, items, err)
		}
	}
}

func TestInvalidXML(t *testing.T) {
	t.Parallel()

	var syntax *xml.SyntaxError

	_, err := parser.ParseURL(t.Context(), feedServer(t, `<rss><channel></rss>`))
	if !errors.As(err, &syntax) {
		t.Errorf("want XML syntax error, got %v", err)
	}

	for _, invalid := range []string{`<rss/>`, `<html/>`, rss + `<more/>`, rss + `garbage`} {
		_, err = parser.ParseURL(t.Context(), feedServer(t, invalid))
		if err == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
}
