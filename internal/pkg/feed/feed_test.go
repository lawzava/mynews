package feed_test

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"mynews/internal/pkg/broadcast"
	"mynews/internal/pkg/feed"
	"mynews/internal/pkg/storage"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const (
	jsonPath    = "/feed.json"
	xmlPath     = "/feed.xml"
	metricsPath = "/metrics"
	link        = "https://example.org/news?a=1&b=2"
	secret      = "private-interest"
	noStore     = "no-store"
)

func metadata(n int) broadcast.Delivery {
	return broadcast.Delivery{ID: fmt.Sprintf("%032x", n), PublishedAt: time.Unix(int64(n), 0)}
}

func story() broadcast.Story {
	return broadcast.Story{
		Title: "A & B <script>", URL: link, Summary: "<img src=x>", Score: 0.9, Reason: secret,
	}
}

func restore(t *testing.T, path string) *feed.Feed {
	t.Helper()

	target := new(feed.Feed)

	err := target.Restore(path)
	if err != nil {
		t.Fatal(err)
	}

	return target
}

func request(t *testing.T, target http.Handler, method, path, tag string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), method, path, nil)
	req.Header.Set("If-None-Match", tag)
	req.Header.Set("X-Forwarded-For", tag)

	rec := httptest.NewRecorder()
	target.ServeHTTP(rec, req)

	return rec
}

func TestHistory(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "history")

	var items []*feed.Item

	for n := 500; n > 0; n-- {
		s := metadata(n)
		items = append(items, &feed.Item{
			ID: s.ID, Title: story().Title, Summary: "", URL: link, PublishedAt: s.PublishedAt.UTC(),
		})
	}

	err := storage.WriteSnapshot(path, feed.Document{Version: 1, Items: items})
	if err != nil {
		t.Fatal(err)
	}

	target := restore(t, path)
	for _, n := range []int{501, 501, 0} {
		err = target.Send(broadcast.WithDelivery(t.Context(), metadata(n)), story())
		if err != nil {
			t.Fatal(err)
		}
	}

	rec := request(t, restore(t, path), http.MethodGet, jsonPath, "")

	var doc feed.Document

	err = json.Unmarshal(rec.Body.Bytes(), &doc)
	if err != nil || len(doc.Items) != 500 || doc.Items[0].ID != metadata(501).ID ||
		doc.Items[1].ID != metadata(500).ID || doc.Items[499].ID != metadata(2).ID {
		t.Fatalf("unexpected history after replay: %v, %d items", err, len(doc.Items))
	}
}

func TestWriteFailureAndUnsafeLinks(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "blocked")
	target := restore(t, path)
	ctx := broadcast.WithDelivery(t.Context(), metadata(1))

	for _, unsafe := range []string{"javascript:alert(1)", "https://user:pass@example.org", "", "//example.org"} {
		s := story()
		s.URL = unsafe

		err := target.Send(ctx, s)
		if !broadcast.IsPermanent(err) {
			t.Fatalf("expected permanent error for %q: %v", unsafe, err)
		}
	}

	err := os.Mkdir(path, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = target.Send(ctx, story())
	if err == nil || broadcast.IsPermanent(err) {
		t.Fatalf("expected retryable persistence error: %v", err)
	}

	if body := request(t, target, http.MethodGet, jsonPath, "").Body.String(); body != `{"version":1,"items":[]}` {
		t.Fatalf("published before durable: %s", body)
	}
}

func TestRepresentations(t *testing.T) {
	t.Parallel()

	target := restore(t, filepath.Join(t.TempDir(), "cache"))

	err := target.Send(broadcast.WithDelivery(t.Context(), metadata(1)), story())
	if err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{jsonPath, xmlPath} {
		rec := request(t, target, http.MethodGet, path, "")
		tag := rec.Header().Get("ETag")
		body := rec.Body.String()

		if !strings.Contains(rec.Header().Get("Cache-Control"), "stale-if-error=300") {
			t.Errorf("%s missing stale fallback", path)
		}

		if rec.Code != http.StatusOK || tag == "" || !strings.Contains(rec.Header().Get("Cache-Control"), "public") ||
			strings.Contains(body, secret) || strings.Contains(body, "score") || strings.Contains(body, "<script>") {
			t.Fatalf("unsafe or uncached response: %s", body)
		}

		checkCaching(t, target, path, tag)
	}

	checkRSS(t, target)
}

func checkCaching(t *testing.T, target http.Handler, path, tag string) {
	t.Helper()

	head := request(t, target, http.MethodHead, path, "")
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("ETag") != tag {
		t.Fatal("invalid HEAD")
	}

	cached := request(t, target, http.MethodGet, path, "W/"+tag)
	if cached.Code != http.StatusNotModified || cached.Body.Len() != 0 {
		t.Fatal("cache miss")
	}
}

const (
	localHost = "127.0.0.1:8800"
	peerIP    = "172.20.0.1"
	socket    = peerIP + ":41000"
)

func TestPrivateFeedAccess(t *testing.T) {
	t.Parallel()

	target := feed.NewPrivate(netip.MustParseAddr(peerIP), 8800)

	err := target.Restore(filepath.Join(t.TempDir(), "mirror"))
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, jsonPath, nil)
	req.Host = localHost
	req.Header.Set("X-Forwarded-For", peerIP)
	req.Header.Set("Forwarded", "for="+peerIP)
	req.Header.Set("If-None-Match", "*")

	for _, remote := range []string{"", peerIP, "172.20.0.2:4000", peerIP + ":0", "[::ffff:172.20.0.1%lo]:41000"} {
		req.RemoteAddr = remote
		expectForbidden(t, target, req)
	}

	req.RemoteAddr = socket

	for _, host := range []string{"", "localhost:8800", "example.org", "127.0.0.1:80", "[::1%lo]:8800", "127.0.0.1:"} {
		req.Host = host
		expectForbidden(t, target, req)
	}

	for range 60 {
		expectForbidden(t, target, req)
	}

	req.Method, req.URL.Path = http.MethodPost, "/missing"
	expectForbidden(t, target, req)

	for _, path := range []string{jsonPath, xmlPath} {
		checkPrivateCaching(t, target, path)
	}
}

func expectForbidden(t *testing.T, target *feed.Feed, req *http.Request) {
	t.Helper()

	rec := httptest.NewRecorder()
	target.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden || rec.Body.Len() != 0 || rec.Header().Get("Cache-Control") != noStore ||
		rec.Header().Get("ETag") != "" || rec.Header().Get("Retry-After") != "" {
		t.Fatalf("%q %q: %d %v", req.Host, req.RemoteAddr, rec.Code, rec.Header())
	}
}

func checkPrivateCaching(t *testing.T, target *feed.Feed, path string) {
	t.Helper()

	const policy = "private, no-store"

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	req.Host, req.RemoteAddr = localHost, "[::ffff:172.20.0.1]:41000"
	req.Header.Set("X-Forwarded-For", "192.0.2.1")

	rec := httptest.NewRecorder()
	target.ServeHTTP(rec, req)

	tag := rec.Header().Get("ETag")
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 || tag == "" || rec.Header().Get("Cache-Control") != policy {
		t.Fatalf("private GET: %d %v", rec.Code, rec.Header())
	}

	req.Header.Set("If-None-Match", tag)
	req.Host, req.RemoteAddr = "127.0.0.1", socket
	rec = httptest.NewRecorder()
	target.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 || rec.Header().Get("Cache-Control") != policy ||
		rec.Header().Get("ETag") != tag {
		t.Fatalf("private conditional GET: %d %v", rec.Code, rec.Header())
	}
}

func checkRSS(t *testing.T, target *feed.Feed) {
	t.Helper()

	var rss struct {
		Description string `xml:"channel>item>description"`
		Link        string `xml:"channel>item>link"`
	}

	err := xml.Unmarshal(request(t, target, http.MethodGet, xmlPath, "").Body.Bytes(), &rss)
	if err != nil || rss.Link != link || rss.Description != "&lt;img src=x&gt;" {
		t.Fatalf("unsafe RSS: %+v %v", rss, err)
	}
}

func TestRoutesAndPeerLimit(t *testing.T) {
	t.Parallel()

	target := restore(t, filepath.Join(t.TempDir(), "routes"))

	for _, path := range []string{
		metricsPath, "/healthz", "/mcp", "/feed.json?q=hi", "/feed.xml?", "/%66eed.json", "/feed%2exml",
	} {
		if request(t, target, http.MethodGet, path, "").Code != http.StatusNotFound {
			t.Errorf("exposed %s", path)
		}
	}

	if request(t, target, http.MethodPost, jsonPath, "").Code != http.StatusMethodNotAllowed {
		t.Fatal("POST allowed")
	}

	for n := range 60 {
		rec := request(t, target, http.MethodGet, jsonPath, fmt.Sprintf("10.0.0.%d", n))
		if rec.Code != http.StatusOK {
			t.Fatalf("valid request %d failed with status %d", n+1, rec.Code)
		}
	}

	rec := request(t, target, http.MethodHead, xmlPath, "*")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatal("spoofed forwarding header bypassed shared rate limit")
	}
}

func TestStrictSnapshot(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "snapshot")

	err := os.WriteFile(path, []byte(`{"version":1,"items":[],"extra":true}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if new(feed.Feed).Restore(path) == nil {
		t.Fatal("restored a snapshot with unknown fields")
	}
}

func TestRemoteValidation(t *testing.T) {
	t.Parallel()

	const valid = `{"version":1,"items":[],"extra":true}`
	for _, invalid := range []string{
		`{"version":2,"items":[]}`,
		`{"version":1,"items":[{"extra":true}]}`,
		valid + `{}`,
		valid + strings.Repeat(" ", 20<<20),
	} {
		_, err := feed.DecodeRemote(strings.NewReader(invalid))
		if err == nil {
			t.Fatal("accepted invalid remote document")
		}
	}
}

// Use a pipe so a blocked reader can outlive the entire drain in virtual time.
type pipeListener struct {
	conn   net.Conn
	ready  chan net.Conn
	closed chan struct{}
}

func (l *pipeListener) Addr() net.Addr { return l.conn.LocalAddr() }

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.ready:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	close(l.closed)

	return nil
}

func TestSlowReaderShutdown(t *testing.T) {
	t.Parallel()

	target := restore(t, filepath.Join(t.TempDir(), "slow"))
	synctest.Test(t, func(t *testing.T) {
		client, server := net.Pipe()
		defer func() { _ = client.Close() }()

		listener := &pipeListener{conn: server, ready: make(chan net.Conn, 1), closed: make(chan struct{})}
		listener.ready <- server

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		done := make(chan error, 1)

		go func() { done <- target.Serve(ctx, listener) }()

		_, err := io.WriteString(client, "GET /feed.json HTTP/1.1\r\nHost: localhost\r\n\r\n")
		if err != nil {
			t.Fatal(err)
		}

		_, err = client.Read(make([]byte, 1))
		if err != nil {
			t.Fatal(err)
		}

		cancel()

		err = <-done
		if err != nil {
			t.Fatalf("drain timeout failed normal shutdown: %v", err)
		}

		_, err = client.Read(make([]byte, 1))
		if err == nil {
			t.Fatal("response still open after shutdown")
		}
	})
}

func TestConcurrentRefresh(t *testing.T) {
	t.Parallel()

	target := restore(t, filepath.Join(t.TempDir(), "refresh"))
	before := request(t, target, http.MethodGet, jsonPath, "").Header().Get("ETag")

	var group sync.WaitGroup

	for range 4 {
		group.Go(func() {
			for range 10 {
				rec := request(t, target, http.MethodGet, jsonPath, "")
				if !json.Valid(rec.Body.Bytes()) {
					t.Error("incomplete document")
				}
			}
		})
	}

	err := target.Send(broadcast.WithDelivery(t.Context(), metadata(2)), story())

	group.Wait()

	after := request(t, target, http.MethodGet, jsonPath, before)
	if err != nil || after.Code != http.StatusOK || after.Header().Get("ETag") == before {
		t.Fatalf("stale representation: %v, %d", err, after.Code)
	}
}
