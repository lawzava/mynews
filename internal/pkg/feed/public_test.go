package feed_test

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"mynews/internal/pkg/broadcast"
	"mynews/internal/pkg/feed"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	canary      = "DO_NOT_SHARE"
	article     = "https://example.org/article"
	publicCache = "public, max-age=60, s-maxage=300, stale-while-revalidate=60, stale-if-error=300"
	clientIP    = "198.51.100.2"
)

func mirrored(t *testing.T, path string, proxy netip.Addr) (*feed.Feed, *feed.Public) {
	t.Helper()

	target := feed.NewPrivate(netip.MustParseAddr(peerIP), 8800)
	public := target.EnablePublic(proxy)

	err := target.Restore(path)
	if err != nil {
		t.Fatal(err)
	}

	return target, public
}

func publish(t *testing.T, target *feed.Feed, number int, title, raw, summary string) {
	t.Helper()

	item := story()
	item.Title, item.URL, item.Summary = title, raw, summary

	err := target.Send(broadcast.WithDelivery(t.Context(), metadata(number)), item)
	if err != nil {
		t.Fatalf("publishing fixture %d: %v", number, err)
	}
}

func TestPublicMirrorHistory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "mirror")
	target := feed.NewPrivate(netip.MustParseAddr(peerIP), 8800)

	err := target.Restore(path)
	if err != nil {
		t.Fatal(err)
	}

	publish(t, target, 1, "Original", article+"?token="+canary+"#"+canary, "Read https://user:"+canary+"@example.org")
	target, public := mirrored(t, path, netip.Addr{})
	initial := checkPublic(t, public, 1)

	publish(t, target, 2, "Read //example.org/#"+canary, "http://example.org/b#"+canary, "Plain & simple")
	publish(t, target, 2, "Duplicate", article, "")
	updated := checkPublic(t, public, 2)

	if initial == updated {
		t.Fatal("stale public ETag")
	}

	checkPrivateHistory(t, target, path)
}

func checkPrivateHistory(t *testing.T, target *feed.Feed, path string) {
	t.Helper()

	for _, route := range []string{jsonPath, xmlPath} {
		rec := forwarded(t, target, socket, route, "")
		if !strings.Contains(rec.Body.String(), canary) || rec.Header().Get("Access-Control-Allow-Origin") != "" ||
			rec.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatal("private history or access policy changed")
		}
	}

	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), canary) {
		t.Fatal("changed private snapshot")
	}

	files, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(files) != 1 {
		t.Fatal("unexpected second snapshot")
	}
}

func checkPublic(t *testing.T, public *feed.Public, count int) string {
	t.Helper()

	var tag string

	for _, path := range []string{jsonPath, xmlPath} {
		rec := request(t, public, http.MethodGet, path, "")

		body := rec.Body.String()
		if rec.Code != http.StatusOK || strings.Contains(body, canary) || strings.Contains(body, secret) ||
			strings.Contains(body, "score") || !strings.Contains(body, "Original") || !strings.Contains(body, article) {
			t.Fatalf("unsafe or missing public history: %s", body)
		}

		checkPublicHeaders(t, rec.Header())
		checkCaching(t, public, path, rec.Header().Get("ETag"))

		if path == jsonPath {
			tag = rec.Header().Get("ETag")

			checkPublicJSON(t, rec, count)
		} else {
			checkPublicRSS(t, rec, count)
		}
	}

	return tag
}

func checkPublicHeaders(t *testing.T, headers http.Header) {
	t.Helper()

	if headers.Get("Cache-Control") != publicCache || headers.Get("Access-Control-Allow-Origin") != "*" ||
		headers.Get("Access-Control-Expose-Headers") != "ETag, Retry-After" || headers.Get("ETag") == "" ||
		headers.Get("Access-Control-Allow-Credentials") != "" || headers.Get("Set-Cookie") != "" {
		t.Fatalf("public headers: %v", headers)
	}
}

func checkPublicRSS(t *testing.T, rec *httptest.ResponseRecorder, count int) {
	t.Helper()

	var rss struct {
		Links []string `xml:"channel>item>link"`
	}

	err := xml.Unmarshal(rec.Body.Bytes(), &rss)
	if err != nil || len(rss.Links) != count || rss.Links[count-1] != article {
		t.Fatalf("bad RSS: %s", rec.Body.String())
	}
}

func checkPublicJSON(t *testing.T, rec *httptest.ResponseRecorder, count int) {
	t.Helper()

	doc, err := feed.DecodeRemote(rec.Body)
	if err != nil || len(doc.Items) != count || doc.Items[count-1].URL != article ||
		doc.Items[count-1].Summary != "" || doc.Items[0].ID != metadata(count).ID {
		t.Fatalf("bad public document: %+v %v", doc, err)
	}

	if count == 2 && (doc.Items[0].URL != "http://example.org/b" || doc.Items[0].Summary != "Plain & simple") {
		t.Fatal("lost safe text or retained fragment")
	}
}

func TestPublicMirrorPreservesHeadlinePunctuation(t *testing.T) {
	t.Parallel()

	target, public := mirrored(t, filepath.Join(t.TempDir(), "mirror"), netip.Addr{})

	const headline = "Issue #123: 40% faster? Results from 90% of users"

	publish(t, target, 1, headline, article, "A 50% gain")

	for _, path := range []string{jsonPath, xmlPath} {
		body := request(t, public, http.MethodGet, path, "").Body.String()
		if !strings.Contains(body, headline) || !strings.Contains(body, "A 50% gain") {
			t.Fatalf("lost ordinary text on %s", path)
		}
	}
}

func TestPublicMirrorHeadlineEntities(t *testing.T) {
	t.Parallel()

	target, public := mirrored(t, filepath.Join(t.TempDir(), "mirror"), netip.Addr{})

	titles := []string{"Don&#8217;t panic", `"Is it safe?" experts ask`, "C# 14 released"}
	for i, title := range titles {
		publish(t, target, i+1, title, article, "")
	}

	var doc feed.Document

	var rss struct {
		Titles []string `xml:"channel>item>title"`
	}

	jsonResponse := request(t, public, http.MethodGet, jsonPath, "")
	xmlResponse := request(t, public, http.MethodGet, xmlPath, "")

	err := json.Unmarshal(jsonResponse.Body.Bytes(), &doc)
	if err != nil || len(doc.Items) != 3 {
		t.Fatal("invalid JSON")
	}

	err = xml.Unmarshal(xmlResponse.Body.Bytes(), &rss)
	if err != nil || len(rss.Titles) != 3 {
		t.Fatal("invalid RSS")
	}

	for i := range titles {
		title := titles[len(titles)-1-i]
		if doc.Items[i].Title != title || rss.Titles[i] != title {
			t.Errorf("lost %q", title)
		}
	}
}

func TestPublicMirrorAtSegment(t *testing.T) {
	t.Parallel()

	target, public := mirrored(t, filepath.Join(t.TempDir(), "mirror"), netip.Addr{})

	links := []string{
		"https://example.org/@/article", "https://example.org/@author/post", "https://example.org/web/@user/1",
	}
	for i, linkWithAt := range links {
		publish(t, target, i+1, "Headline", linkWithAt+"?token="+canary, "")
	}

	for _, path := range []string{jsonPath, xmlPath} {
		body := request(t, public, http.MethodGet, path, "").Body.String()
		for _, linkWithAt := range links {
			if !strings.Contains(body, linkWithAt) || strings.Contains(body, canary) {
				t.Fatalf("unexpected link on %s", path)
			}
		}
	}
}

func TestPublicMirrorAmbiguity(t *testing.T) {
	t.Parallel()

	target, public := mirrored(t, filepath.Join(t.TempDir(), "mirror"), netip.Addr{})
	for index, raw := range []string{
		"https://bad..example.org/a", "http://127.1/a", "http://localhost/private",
		"https://example.org/%3Ftoken=", "https://example.org/%2523", "https://example.org/%0a",
		"https://example.org/%5c", "https://example.org//user:pass@", "https://example.org/../a",
		"https://example.org/a%2Fb", "https://example.org/a%2fb",
		"https://example.org/user:pass@host", "https://example.org/@/a@b", "https://example.org/@@x",
	} {
		publish(t, target, index+1, canary, raw+canary, "")
	}

	for index, text := range []string{
		"HTTP://user:" + canary + "@example.org", "example.org/news?token=" + canary, "?key=" + canary,
		"example.org#" + canary, "user:" + canary + "@example.org", "example.org%3ftoken=" + canary,
		"www.example.org&#63;token=" + canary, "<a href='//example.org?q=" + canary + "'>text</a>",
		"40% faster? example.org/1%3ftoken=" + canary, "Issue #123 example.org#123" + canary,
		"example.org&#63;token=" + canary, "example.org&#x23;" + canary,
	} {
		publish(t, target, index+20, text, article, text)
	}

	for _, path := range []string{jsonPath, xmlPath} {
		rec := request(t, public, http.MethodGet, path, "")
		if !strings.Contains(rec.Body.String(), article) || strings.Contains(rec.Body.String(), canary) {
			t.Fatalf("unsafe projection: %s", rec.Body.String())
		}
	}
}

func TestPublicMirrorRoutes(t *testing.T) {
	t.Parallel()

	_, public := mirrored(t, filepath.Join(t.TempDir(), "mirror"), netip.Addr{})
	for _, path := range []string{
		"/?", metricsPath, "/feed.json?", "/feed.xml?x", "/%66eed.xml", "/feed%2Exml", "//feed.xml",
		"/feed.json/", "http://example.org/feed.json",
	} {
		rec := request(t, public, http.MethodGet, path, "")
		if rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != noStore || rec.Body.Len() != 0 {
			t.Fatalf("exposed %s", path)
		}
	}

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodOptions} {
		if request(t, public, method, jsonPath, "").Code != http.StatusMethodNotAllowed {
			t.Errorf("allowed %s", method)
		}
	}
}

func TestPublicMirrorNoFallback(t *testing.T) {
	t.Parallel()

	target := feed.NewPrivate(netip.MustParseAddr(peerIP), 8800)

	err := target.Restore(filepath.Join(t.TempDir(), "mirror"))
	if err != nil {
		t.Fatal(err)
	}

	publish(t, target, 1, "Private only", article+"?"+canary, "")

	public := target.EnablePublic(netip.Addr{}) // no public representation has been rendered

	for _, path := range []string{jsonPath, xmlPath} {
		rec := request(t, public, http.MethodGet, path, "*")
		if rec.Code != http.StatusServiceUnavailable || rec.Body.Len() != 0 || rec.Header().Get("ETag") != "" {
			t.Fatal("served data from an uninitialized public endpoint")
		}
	}
}

func forwarded(t *testing.T, handler http.Handler, remote, path, last string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	req.Host, req.RemoteAddr = localHost, remote
	req.Header.Set("X-Real-IP", clientIP)
	req.Header.Set("Forwarded", "for="+clientIP)

	if last != "" {
		req.Header.Add("X-Forwarded-For", clientIP)
		req.Header.Add("X-Forwarded-For", last)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	return rec
}

func TestPublicMirrorProxy(t *testing.T) {
	t.Parallel()

	target, public := mirrored(t, filepath.Join(t.TempDir(), "mirror"), netip.MustParseAddr(peerIP))

	for i := range 60 {
		last := fmt.Sprintf("192.0.2.%d, ::ffff:%s ", i, clientIP)
		if forwarded(t, public, socket, jsonPath, last).Code != http.StatusOK {
			t.Fatal("premature limit")
		}
	}

	expectLimited(t, forwarded(t, public, peerIP+":12345", xmlPath, "203.0.113.1, "+clientIP))

	if forwarded(t, public, socket, jsonPath, "2001:db8::1").Code != http.StatusOK {
		t.Fatal("different client behind the same proxy was limited")
	}

	for range 60 {
		if forwarded(t, public, socket, jsonPath, "").Code != http.StatusOK {
			t.Fatal("missing header did not fall back to socket")
		}
	}

	for _, last := range []string{"bad", "192.0.2.1:123", "192.0.2.1,", "fe80::1%lo", "0.0.0.0", "224.0.0.1"} {
		expectLimited(t, forwarded(t, public, socket, jsonPath, last))
	}

	checkPrivateCaching(t, target, jsonPath)
}

func TestPublicMirrorIPv6Budget(t *testing.T) {
	t.Parallel()

	_, public := mirrored(t, filepath.Join(t.TempDir(), "mirror"), netip.MustParseAddr(peerIP))
	for i := range 60 {
		if forwarded(t, public, socket, jsonPath, fmt.Sprintf("2001:db8:1::%x", i+1)).Code != http.StatusOK {
			t.Fatal("premature limit")
		}
	}

	expectLimited(t, forwarded(t, public, socket, xmlPath, "2001:db8:1::beef"))

	if forwarded(t, public, socket, xmlPath, "2001:db8:1:1::1").Code != http.StatusOK {
		t.Fatal("other subnet blocked")
	}
}

func TestHostedZonedSocket(t *testing.T) {
	t.Parallel()

	target := restore(t, filepath.Join(t.TempDir(), "plain"))

	const remote = "[fe80::1%eth0]:9050"

	for range 60 {
		if forwarded(t, target, remote, jsonPath, "").Code != http.StatusOK {
			t.Fatal("zoned socket rejected")
		}
	}

	if forwarded(t, target, remote, jsonPath, "").Code != http.StatusTooManyRequests {
		t.Fatal("zoned socket not limited")
	}
}

func TestPublicMirrorUntrusted(t *testing.T) {
	t.Parallel()

	for _, proxy := range []netip.Addr{{}, netip.MustParseAddr("192.0.2.7")} {
		_, public := mirrored(t, filepath.Join(t.TempDir(), "mirror"), proxy)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodOptions, jsonPath, nil)
		req.RemoteAddr = socket
		req.Header.Set("Origin", "https://example.org")
		req.Header.Set("Access-Control-Request-Method", "GET")
		req.Header.Set("Access-Control-Request-Headers", "if-none-match")

		for i := range 60 {
			req.Header.Set("X-Forwarded-For", fmt.Sprintf("192.0.2.%d", i))

			rec := httptest.NewRecorder()
			public.ServeHTTP(rec, req)

			if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 || rec.Header().Get("ETag") != "" ||
				rec.Header().Get("Access-Control-Allow-Headers") != "If-None-Match" ||
				rec.Header().Get("Access-Control-Allow-Methods") != "GET, HEAD" {
				t.Fatal("bad preflight")
			}
		}

		expectLimited(t, forwarded(t, public, socket, jsonPath, clientIP))
	}
}

func expectLimited(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()

	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" ||
		rec.Header().Get("Cache-Control") != noStore || rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("rate limit bypass: %d %v", rec.Code, rec.Header())
	}
}
