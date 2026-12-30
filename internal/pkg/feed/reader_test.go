package feed_test

import (
	"encoding/json"
	"mynews/internal/pkg/broadcast"
	"mynews/internal/pkg/feed"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const readerPath = "/reader.json"

func TestReaderScores(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "mirror")
	legacy := `{"version":1,"items":[{"id":"` + metadata(1).ID + `","title":"Old","url":"` +
		article + `","publishedAt":"1970-01-01T00:00:01Z"}]}`

	err := os.WriteFile(path, []byte(legacy), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	private, _ := mirrored(t, path, netip.Addr{})

	for i, score := range []float64{0.056, 0, 0.001, 0.125} {
		message := story()
		message.URL, message.Score = article+"?"+canary, score

		err = private.Send(broadcast.WithDelivery(t.Context(), metadata(i+2)), message)
		if err != nil {
			t.Fatal(err)
		}
	}

	publish(t, private, 6, canary, "https://localhost/news", "")
	private, public := mirrored(t, path, netip.Addr{})
	rec := request(t, public, http.MethodGet, readerPath, "")

	checkScores(t, rec)
	checkReaderHeaders(t, rec.Header())
	checkReaderMethods(t, public, readerPath)
	checkCaching(t, public, readerPath, rec.Header().Get("ETag"))

	if forwarded(t, private, socket, readerPath, "").Code != http.StatusNotFound ||
		request(t, public, http.MethodGet, readerPath+"?", "").Code != http.StatusNotFound {
		t.Fatal("unexpected reader route")
	}

	for _, route := range []string{jsonPath, xmlPath} {
		if strings.Contains(forwarded(t, private, socket, route, "").Body.String(), "score") ||
			strings.Contains(request(t, public, http.MethodGet, route, "").Body.String(), "score") {
			t.Fatal("reader scores leaked to subscribers")
		}
	}
}

func checkScores(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()

	var data struct {
		feed.Document

		Scores map[string]int `json:"scores"`
	}

	err := json.Unmarshal(rec.Body.Bytes(), &data)
	if err != nil || len(data.Items) != 5 || len(data.Scores) != 3 || data.Scores[metadata(2).ID] != 6 ||
		data.Scores[metadata(5).ID] != 12 || strings.Contains(rec.Body.String(), canary) ||
		strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("unexpected reader data %s: %v", rec.Body, err)
	}

	if value, ok := data.Scores[metadata(4).ID]; !ok || value != 0 {
		t.Fatal("lost positive score rounding to zero")
	}
}

func TestDefaultView(t *testing.T) {
	t.Parallel()

	_, public := mirrored(t, filepath.Join(t.TempDir(), "mirror"), netip.Addr{})

	rec := request(t, public, http.MethodGet, "/", "")
	if !strings.Contains(rec.Body.String(), `value="unread" aria-pressed="true"`) {
		t.Fatal("reader must start on Unread")
	}
}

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
		"default-src 'none'", "script-src 'self'", "style-src 'self'", "connect-src 'self'", "img-src 'self' data:;",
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
