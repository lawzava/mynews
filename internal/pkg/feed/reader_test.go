package feed_test

import (
	"mynews/internal/pkg/feed"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestReader(t *testing.T) {
	t.Parallel()

	private, public := mirrored(t, filepath.Join(t.TempDir(), "mirror"), netip.Addr{})
	publish(t, private, 1, "Headline", article+"?"+canary, "")

	const javascript = "text/javascript"

	for path, mime := range map[string]string{
		"/": "text/html", "/reader.css": "text/css", "/reader.mjs": javascript, "/model.mjs": javascript,
		"/icon.svg": "image/svg+xml",
	} {
		rec := request(t, public, http.MethodGet, path, "")

		headers := rec.Header()
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 || strings.Contains(rec.Body.String(), canary) ||
			headers.Get("Content-Type") != mime+"; charset=utf-8" || headers.Get("ETag") == "" ||
			headers.Get("Content-Length") != strconv.Itoa(rec.Body.Len()) {
			t.Fatalf("%s: %d %v", path, rec.Code, headers)
		}

		checkReaderHeaders(t, headers)
		checkCaching(t, public, path, headers.Get("ETag"))
		checkReaderMethods(t, public, path)

		for _, other := range []*feed.Feed{private, new(feed.Feed)} {
			if forwarded(t, other, socket, path, "").Code != http.StatusNotFound {
				t.Errorf("served %s on a non-public listener", path)
			}
		}
	}
}

func checkReaderHeaders(t *testing.T, headers http.Header) {
	t.Helper()

	policy := headers.Get("Content-Security-Policy")
	for _, directive := range []string{
		"default-src 'none'", "script-src 'self'", "style-src 'self'", "connect-src 'self'",
		"base-uri 'none'", "frame-ancestors 'none'", "form-action 'none'",
	} {
		if !strings.Contains(policy, directive) {
			t.Errorf("missing %s in %q", directive, policy)
		}
	}

	if strings.Contains(policy, "unsafe-") || headers.Get("Referrer-Policy") != "no-referrer" ||
		headers.Get("X-Content-Type-Options") != "nosniff" || headers.Get("Access-Control-Allow-Origin") != "" ||
		headers.Get("Cache-Control") != "no-cache" {
		t.Errorf("reader headers: %v", headers)
	}
}

func checkReaderMethods(t *testing.T, public *feed.Public, path string) {
	t.Helper()

	for _, method := range []string{http.MethodPost, http.MethodOptions} {
		req := httptest.NewRequestWithContext(t.Context(), method, path, nil)
		req.Header.Set("Origin", "https://example.org")
		req.Header.Set("Access-Control-Request-Method", http.MethodGet)

		rec := httptest.NewRecorder()
		public.ServeHTTP(rec, req)

		if rec.Code != http.StatusMethodNotAllowed || rec.Body.Len() != 0 ||
			rec.Header().Get("Allow") != http.MethodGet+", "+http.MethodHead ||
			rec.Header().Get("Cache-Control") != noStore {
			t.Errorf("%s %s: %d %v", method, path, rec.Code, rec.Header())
		}
	}
}

func TestReaderExactRoutesAndBudget(t *testing.T) {
	t.Parallel()

	_, public := mirrored(t, filepath.Join(t.TempDir(), "mirror"), netip.Addr{})
	for _, path := range []string{
		"/?x", "//", "/index.html", "/reader.css/", "/reader.mjs?", "/%72eader.mjs",
		"/reader.test.mjs", "/reader/reader.mjs", "/./model.mjs", "http://example.org/",
	} {
		rec := request(t, public, http.MethodGet, path, "")
		if rec.Code != http.StatusNotFound || rec.Body.Len() != 0 || rec.Header().Get("ETag") != "" ||
			rec.Header().Get("Cache-Control") != noStore || rec.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("unexpected reader route %s: %d %v", path, rec.Code, rec.Header())
		}
	}

	for range 60 {
		if request(t, public, http.MethodHead, "/", "").Code != http.StatusOK {
			t.Fatal("premature limit")
		}
	}

	expectLimited(t, request(t, public, http.MethodGet, jsonPath, ""))
}
