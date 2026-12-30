//nolint:testpackage // install a synthetic publisher transport on the public endpoint
package feed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const (
	storyID   = "0123456789abcdef0123456789abcdef"
	route     = "/preview/" + storyID
	header    = "X-Mynews-Preview"
	link      = "https://example.org/story"
	pageHTML  = "text/html; charset=utf-8"
	storyHTML = "<article><p>The publisher reports <b>actual news</b> today.</article>"
)

func previewRequest(t *testing.T, path string) *http.Request {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	req.Host, req.RemoteAddr = "127.0.0.1:8800", "192.0.2.1:3456"
	req.Header.Set(header, "1")

	return req
}

func checkPreview(t *testing.T, target http.Handler, req *http.Request, status int) *httptest.ResponseRecorder {
	t.Helper()

	rec := httptest.NewRecorder()
	target.ServeHTTP(rec, req)

	h := rec.Header()
	if rec.Code != status || (status != http.StatusOK && rec.Body.Len() != 0) ||
		h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" ||
		h.Get("Access-Control-Allow-Origin") != "" || h.Get("Set-Cookie") != "" || h.Get("Location") != "" {
		t.Fatalf("%s %s: got %d %v %q, want %d", req.Method, req.RequestURI, rec.Code, h, rec.Body, status)
	}

	return rec
}

func TestPreviewAccess(t *testing.T) {
	t.Parallel()

	private := NewPrivate(netip.MustParseAddr("192.0.2.1"), 8800)
	public := private.EnablePublic(netip.Addr{})
	checkPreview(t, private, previewRequest(t, route), http.StatusNotFound)
	checkPreview(t, new(Feed), previewRequest(t, route), http.StatusNotFound)
	checkPreview(t, public, previewRequest(t, route), http.StatusServiceUnavailable)

	for _, path := range []string{
		"/preview/", route + "/", route + "?", route + "?url=https://example.org", "/preview/%30" + storyID[1:],
		"/preview/z" + storyID[1:], "/preview/" + storyID[1:], "/preview//" + storyID, "/preview/../" + storyID,
	} {
		checkPreview(t, public, previewRequest(t, path), http.StatusNotFound)
	}

	for _, method := range []string{http.MethodHead, http.MethodPost, http.MethodOptions} {
		req := previewRequest(t, route)
		req.Method = method
		req.Header.Set("Origin", "https://other.example")
		req.Header.Set("Access-Control-Request-Method", http.MethodGet)
		req.Header.Set("Access-Control-Request-Headers", header)

		if checkPreview(t, public, req, http.StatusMethodNotAllowed).Header().Get("Allow") != http.MethodGet {
			t.Error("only GET should be allowed")
		}
	}

	for _, values := range [][]string{nil, {"0"}, {"1", "1"}} {
		req := previewRequest(t, route)
		req.Header.Del(header)

		for _, value := range values {
			req.Header.Add(header, value)
		}

		checkPreview(t, public, req, http.StatusForbidden)
	}
}

type publisher func(*http.Request) (*http.Response, error)

func (p publisher) RoundTrip(req *http.Request) (*http.Response, error) {
	return p(req)
}

func response(status int, contentType, body string) *http.Response {
	resp := new(http.Response)
	resp.Header = make(http.Header)
	resp.Header.Set("Content-Type", contentType)
	resp.StatusCode = status
	resp.Body = io.NopCloser(strings.NewReader(body))

	return resp
}

func project(t *testing.T, target *Feed, links ...string) {
	t.Helper()

	doc := Document{Version: version, Items: make([]*Item, len(links))}
	for index, raw := range links {
		key := storyID
		if index > 0 {
			key = fmt.Sprintf("%032x", index)
		}

		doc.Items[index] = &Item{
			ID: key, URL: raw, Title: "Title", Summary: "Private summary", PublishedAt: time.Unix(1, 0).UTC(),
		}
	}

	err := target.update(snapshot{Document: doc, Scores: nil}, false)
	if err != nil {
		t.Fatal(err)
	}
}

func checkPublisher(t *testing.T, req *http.Request) {
	t.Helper()

	if req.Method != http.MethodGet || req.URL.String() != link || req.Header.Get("Authorization") != "" ||
		req.Header.Get("Cookie") != "" || req.Header.Get(header) != "" || req.Header.Get("Referer") != "" {
		t.Errorf("unexpected publisher request: %s %s %v", req.Method, req.URL, req.Header)
	}
}

func TestPreviewProjection(t *testing.T) {
	t.Parallel()

	private := new(Feed)
	public := private.EnablePublic(netip.Addr{})

	var calls int

	public.previews.client.Transport = publisher(func(req *http.Request) (*http.Response, error) {
		calls++

		checkPublisher(t, req)

		return response(http.StatusOK, pageHTML, storyHTML), nil
	})

	for _, raw := range []string{
		"http://example.org/story", "https://example.org:8080/a", "https://8.8.8.8/a",
		"https://[2001:4860:4860::8888]/a", "https://example.org/../story",
		"https://NEWS.ycombinator.com/item?id=23", "https://example.local/news",
	} {
		project(t, private, raw)
		checkPreview(t, public, previewRequest(t, route), http.StatusNotFound)
	}

	project(t, private, link+"?key=private#secret", link)
	private.history.Items[0].URL = "https://other.example/private"

	for _, path := range []string{route, route, fmt.Sprintf("/preview/%032x", 1)} {
		req := previewRequest(t, path)
		req.Header.Set("Cookie", "session=private")
		req.Header.Set("Authorization", "Bearer private")
		req.Header.Set("Referer", "https://reader.example")
		rec := checkPreview(t, public, req, http.StatusOK)

		if rec.Body.String() != `{"paragraphs":["The publisher reports actual news today."],"truncated":false}` ||
			!strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("unexpected preview %q %v", rec.Body, rec.Header())
		}
	}

	project(t, private)
	checkPreview(t, public, previewRequest(t, route), http.StatusNotFound)

	if calls != 1 {
		t.Fatalf("got %d publisher requests, want one", calls)
	}
}

const (
	hnPage   = "https://news.ycombinator.com/item"
	hnThread = hnPage + "?id=51122670"
)

func TestHackerNewsProjection(t *testing.T) {
	t.Parallel()

	private := new(Feed)
	public := private.EnablePublic(netip.Addr{})
	raw := hnPage + "?token=private&id=51122670#private"
	project(t, private, raw, hnPage+"?id=2", link+"?id=3")

	checkSubscriptions(t, public.cache.Load())

	reader := httptest.NewRecorder()
	public.ServeHTTP(reader, previewRequest(t, "/reader.json"))

	var doc Document

	err := json.Unmarshal(reader.Body.Bytes(), &doc)
	if err != nil || len(doc.Items) != 3 ||
		doc.Items[0].ID != storyID || doc.Items[0].URL != hnThread || doc.Items[1].URL != hnPage+"?id=2" ||
		doc.Items[2].URL != link || private.history.Items[0].URL != raw {
		t.Errorf("unexpected reader projection: %s", reader.Body)
	}
}

func checkSubscriptions(t *testing.T, public *representations) {
	t.Helper()

	for _, body := range []string{string(public.json.data), string(public.rss.data)} {
		if !strings.Contains(body, hnPage) || strings.ContainsAny(body, "?#") {
			t.Errorf("unexpected subscription: %s", body)
		}
	}
}

func TestHackerNewsPreviewAndCard(t *testing.T) {
	t.Parallel()

	private := new(Feed)
	public := private.EnablePublic(netip.Addr{})
	project(t, private, hnThread)

	var calls int

	public.previews.hnClient.Transport = publisher(func(req *http.Request) (*http.Response, error) {
		calls++

		if req.URL.String() != hnThread {
			t.Errorf("unexpected publisher URL %s", req.URL)
		}

		return response(http.StatusOK, pageHTML, `<div class="toptext">Which distro?</div>`), nil
	})

	card := checkPreview(t, public, previewRequest(t, cardRoute), http.StatusOK)
	preview := checkPreview(t, public, previewRequest(t, route), http.StatusOK)

	if calls != 1 || card.Body.String() != `{"excerpt":"Which distro?"}` ||
		preview.Body.String() != `{"paragraphs":["Which distro?"],"truncated":false}` {
		t.Fatalf("got %d calls, card %s, preview %s", calls, card.Body, preview.Body)
	}
}

func TestHackerNewsURLBoundary(t *testing.T) {
	t.Parallel()

	private := new(Feed)
	public := private.EnablePublic(netip.Addr{})

	for _, raw := range []string{
		hnPage, hnPage + "?id=", hnPage + "?id=0", hnPage + "?id=001", hnPage + "?id=-1", hnPage + "?id=+1",
		hnPage + "?id=12345678901", hnPage + "?id=1.2", hnPage + "?id=%31", hnPage + "?id=1&id=2",
		hnPage + "?id=1&%69d=1", hnPage + "?id=1&bad=%xx", hnPage + "/?id=1", hnPage + "#?id=1",
		"http://news.ycombinator.com/item?id=1", "https://news.ycombinator.com:443/item?id=1",
		"https://u@news.ycombinator.com/item?id=1", "https://news.ycombinator.com/%69tem?id=1",
	} {
		project(t, private, raw)

		if got := public.cache.Load(); got.links[storyID] != "" || strings.Contains(string(got.reader.data), "?") {
			t.Errorf("unexpected ID for %q: %s", raw, got.reader.data)
		}
	}

	for _, base := range []string{link, hnPage + "s", "https://news.ycombinator.com.example.org/item"} {
		project(t, private, base+"?id=1#test")

		if got := public.cache.Load(); got.links[storyID] != base || strings.Contains(string(got.reader.data), "?") {
			t.Errorf("unexpected link for %q: %s", base, got.reader.data)
		}
	}
}

func TestHackerNewsDiscussion(t *testing.T) {
	t.Parallel()

	const page = `<meta property="og:image" content="item?id=123#image">
		<p>Not the discussion. This paragraph belongs to the navigation.</p>
		<div class="toptext">Which <i>Linux</i> distro?<p>And why?</div>
		<table class="comment-tree"><tr class="athing comtr"><td>
		<span class="comhead"><a href="user?id=alice">alice</a> <a href="item?id=3">2 hours ago</a></span>
		<div class="comment"><div class="commtext c00">Debian &amp; Fedora.<p>Stable.<script>hidden</script></div>
		<div class="reply"><a href="reply?id=3">reply</a></div></div></td></tr>
		<tr class="athing comtr"><td><div class="commtext c5a">Arch.<span hidden>secret</span></div></td></tr>
		<tr class="athing comtr" hidden><td><div class="commtext">hidden reply</div></td></tr></table>`

	extract := func(raw, body string) previewContent {
		t.Helper()

		store := newPreviewStore()
		transport := publisher(func(*http.Request) (*http.Response, error) {
			return response(http.StatusOK, pageHTML, body), nil
		})
		store.client.Transport, store.hnClient.Transport = transport, transport

		return store.fetch(t.Context(), raw, false)
	}

	const want = `{"paragraphs":["Which Linux distro? And why?","alice: Debian \u0026 Fedora. Stable.","Arch."],` +
		`"truncated":false}`
	if got := extract(hnThread, page); string(got.body) != want || got.imageURL != hnPage {
		t.Errorf("unexpected discussion: %s, image %q", got.body, got.imageURL)
	}

	if got := extract(link, page); !strings.Contains(string(got.body), "Not the discussion") ||
		strings.Contains(string(got.body), "Debian") {
		t.Errorf("changed ordinary article extraction: %s", got.body)
	}

	for _, body := range []string{page + `<aside>Subscribe to continue</aside>`, page + "\xff", storyHTML} {
		if got := extract(hnThread, body); got.body != nil {
			t.Errorf("unexpected fallback: %s", got.body)
		}
	}
}

func TestHackerNewsHTTP1(t *testing.T) {
	t.Parallel()

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if req.ProtoMajor != 1 {
			t.Errorf("HN rejects %s", req.Proto)
		}

		writer.Header().Set("Content-Type", pageHTML)
		_, _ = io.WriteString(writer, `<div class="toptext">Which distro?</div>`)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)

	store := newPreviewStore()
	transport, _ := store.hnClient.Transport.(*http.Transport)
	testTransport, _ := server.Client().Transport.(*http.Transport)
	transport.TLSClientConfig = testTransport.TLSClientConfig.Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, network, server.Listener.Addr().String())
	}

	if got := store.fetch(t.Context(), hnThread, false); got.body == nil {
		t.Fatal("expected a discussion preview")
	}
}

func TestPreviewFailures(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		status int
		mime   string
		body   string
	}{
		{http.StatusOK, "application/json", storyHTML},
		{http.StatusPartialContent, pageHTML, storyHTML},
		{http.StatusForbidden, pageHTML, storyHTML},
		{http.StatusFound, pageHTML, storyHTML},
		{http.StatusOK, pageHTML, storyHTML + strings.Repeat(" ", 4<<20)},
		{http.StatusOK, pageHTML, "<script>secret</script>"},
		{http.StatusOK, pageHTML, storyHTML + "\xff"},
	} {
		private := new(Feed)
		public := private.EnablePublic(netip.Addr{})
		project(t, private, link)

		calls := 0
		public.previews.client.Transport = publisher(func(*http.Request) (*http.Response, error) {
			calls++

			resp := response(test.status, test.mime, test.body)
			resp.Header.Set("Location", "https://other.example/")
			resp.Header.Set("Set-Cookie", "publisher=private")

			return resp, nil
		})

		for range 2 {
			checkPreview(t, public, previewRequest(t, route), http.StatusBadGateway)
		}

		if calls != 1 {
			t.Errorf("retried unavailable response %d times", calls)
		}
	}
}

func TestPreviewBudget(t *testing.T) {
	t.Parallel()

	private := new(Feed)
	public := private.EnablePublic(netip.Addr{})
	project(t, private)

	for range 60 {
		req := previewRequest(t, "/")
		public.ServeHTTP(httptest.NewRecorder(), req)
	}

	if checkPreview(t, public, previewRequest(t, route), http.StatusTooManyRequests).Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After")
	}
}

func TestPreviewCooldown(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		private := new(Feed)
		public := private.EnablePublic(netip.Addr{})
		project(t, private, link)

		calls := 0
		public.previews.client.Transport = publisher(func(req *http.Request) (*http.Response, error) {
			calls++

			deadline, ok := req.Context().Deadline()
			if !ok || time.Until(deadline) > 8*time.Second {
				t.Error("missing or too long timeout")
			}

			if calls == 1 {
				<-req.Context().Done()

				return nil, req.Context().Err()
			}

			return response(http.StatusOK, pageHTML, storyHTML), nil
		})

		checkPreview(t, public, previewRequest(t, route), http.StatusBadGateway)
		time.Sleep(29 * time.Second)
		checkPreview(t, public, previewRequest(t, route), http.StatusBadGateway)
		time.Sleep(time.Second)
		checkPreview(t, public, previewRequest(t, route), http.StatusOK)
		time.Sleep(3 * time.Minute)
		checkPreview(t, public, previewRequest(t, route), http.StatusOK)

		if calls != 3 {
			t.Fatalf("unexpected publisher requests: %d", calls)
		}
	})
}

// Exercise the real Serve deadlines in virtual time. A pipe needs a TCP-shaped
// peer address for the same client budget as a browser connection.
type browserConn struct{ net.Conn }

func (browserConn) RemoteAddr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.MustParseAddrPort("192.0.2.1:3456"))
}

type previewListener chan net.Conn

func (previewListener) Addr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:8800"))
}

func (l previewListener) Accept() (net.Conn, error) {
	conn, ok := <-l
	if !ok {
		return nil, net.ErrClosed
	}

	return conn, nil
}

func (l previewListener) Close() error {
	close(l)

	return nil
}

func (l previewListener) open(t *testing.T) net.Conn {
	t.Helper()

	client, server := net.Pipe()
	l <- browserConn{server}

	_, err := io.WriteString(client, "GET "+route+" HTTP/1.1\r\nHost: localhost\r\n"+
		header+": 1\r\nConnection: close\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}

	synctest.Wait()

	return client
}

func TestPreviewServeReopen(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		private := new(Feed)
		public := private.EnablePublic(netip.Addr{})
		project(t, private, link)

		var calls atomic.Int32

		public.previews.client.Transport = publisher(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)

			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case <-time.After(6 * time.Second):
				return response(http.StatusOK, pageHTML, storyHTML), nil
			}
		})

		listener := make(previewListener)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)

		go func() { done <- public.Serve(ctx, listener) }()

		defer func() {
			cancel()

			err := <-done
			if err != nil {
				t.Error(err)
			}
		}()

		start := time.Now()
		_ = listener.open(t).Close()

		synctest.Wait()

		reopened := listener.open(t)
		defer func() { _ = reopened.Close() }()

		data, err := io.ReadAll(reopened)
		if err != nil {
			t.Fatal(err)
		}

		if !strings.HasPrefix(string(data), "HTTP/1.1 200 ") || !strings.Contains(string(data), "actual news") ||
			calls.Load() != 1 || time.Since(start) != 6*time.Second {
			t.Fatalf("reopened after %s with %d calls: %s", time.Since(start), calls.Load(), data)
		}
	})
}

func TestPreviewParallelism(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		private := new(Feed)
		public := private.EnablePublic(netip.Addr{})
		project(t, private, link, link+"/1", link+"/2", link+"/3", link+"/4")

		release := make(chan struct{})

		var calls atomic.Int32

		public.previews.client.Transport = publisher(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			<-release

			return response(http.StatusOK, pageHTML, storyHTML), nil
		})

		var group sync.WaitGroup

		for _, path := range []string{
			route, fmt.Sprintf("/preview/%032x", 1), fmt.Sprintf("/preview/%032x", 2), fmt.Sprintf("/preview/%032x", 3),
		} {
			for range 2 {
				req := previewRequest(t, path)

				group.Go(func() {
					rec := httptest.NewRecorder()
					public.ServeHTTP(rec, req)

					if rec.Code != http.StatusNotFound || rec.Body.Len() != 0 {
						t.Error("served expired story or failed to join pending fetch")
					}
				})
				synctest.Wait()
			}
		}

		checkPreview(t, public, previewRequest(t, fmt.Sprintf("/preview/%032x", 4)), http.StatusServiceUnavailable)
		project(t, private, link+"/changed")
		close(release)
		group.Wait()
		checkPreview(t, public, previewRequest(t, route), http.StatusOK)

		if calls.Load() != 5 {
			t.Errorf("unexpected publisher request count %d", calls.Load())
		}
	})
}

func TestPreviewCacheBound(t *testing.T) {
	t.Parallel()

	private := new(Feed)
	public := private.EnablePublic(netip.Addr{})
	links := make([]string, 65)

	for index := range links {
		links[index] = fmt.Sprintf("%s/%d", link, index)
	}

	project(t, private, links...)

	calls := make(map[string]int)
	public.previews.client.Transport = publisher(func(req *http.Request) (*http.Response, error) {
		calls[req.URL.String()]++

		if req.URL.String() == links[0] {
			return response(http.StatusForbidden, pageHTML, storyHTML), nil
		}

		return response(http.StatusOK, pageHTML, storyHTML), nil
	})

	checkPreview(t, public, previewRequest(t, route), http.StatusBadGateway)

	for index := 1; index < len(links); index++ {
		req := previewRequest(t, fmt.Sprintf("/preview/%032x", index))
		req.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", index)

		checkPreview(t, public, req, http.StatusOK)
	}

	checkPreview(t, public, previewRequest(t, route), http.StatusBadGateway)
	checkPreview(t, public, previewRequest(t, fmt.Sprintf("/preview/%032x", 2)), http.StatusOK)
	checkPreview(t, public, previewRequest(t, fmt.Sprintf("/preview/%032x", 1)), http.StatusOK)

	if calls[links[0]] != 1 || calls[links[1]] != 2 || calls[links[2]] != 1 || len(public.previews.urls) != 64 {
		t.Error("expected only the oldest positive entry to be evicted")
	}
}

type panicReader struct{}

func (panicReader) Read([]byte) (int, error) {
	panic(http.ErrAbortHandler)
}

func TestPreviewPanic(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		private := new(Feed)
		public := private.EnablePublic(netip.Addr{})
		project(t, private, link)

		release := make(chan struct{})
		public.previews.client.Transport = publisher(func(*http.Request) (*http.Response, error) {
			<-release

			resp := response(http.StatusOK, pageHTML, "")
			resp.Body = io.NopCloser(panicReader{})

			return resp, nil
		})

		caught := make(chan any, 1)
		req := previewRequest(t, route)

		go func() {
			defer func() { caught <- recover() }()

			public.ServeHTTP(httptest.NewRecorder(), req)
		}()

		synctest.Wait()

		waiter := httptest.NewRecorder()
		waitReq := previewRequest(t, route)

		go public.ServeHTTP(waiter, waitReq)

		synctest.Wait()

		close(release)
		synctest.Wait()

		err, ok := (<-caught).(error)
		if !ok || !errors.Is(err, http.ErrAbortHandler) || public.previews.active != 0 || len(public.previews.urls) != 0 ||
			waiter.Code != http.StatusServiceUnavailable {
			t.Fatal("publisher panic swallowed, waiter stuck or slot leaked")
		}
	})
}

func TestPreviewWaiters(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		private := new(Feed)
		public := private.EnablePublic(netip.Addr{})
		project(t, private, link)

		release := make(chan struct{})
		public.previews.client.Transport = publisher(func(*http.Request) (*http.Response, error) {
			<-release

			return response(http.StatusOK, pageHTML, storyHTML), nil
		})

		go public.ServeHTTP(httptest.NewRecorder(), previewRequest(t, route))

		synctest.Wait()

		ctx, cancel := context.WithCancel(t.Context())
		waiters := make([]*httptest.ResponseRecorder, 32)

		for i := range waiters {
			waiters[i] = httptest.NewRecorder()

			go public.ServeHTTP(waiters[i], previewRequest(t, route).WithContext(ctx))
		}

		synctest.Wait()

		if len(public.previews.waiting) != len(waiters) {
			t.Error("waiters did not join the pending request")
		}

		checkPreview(t, public, previewRequest(t, route), http.StatusServiceUnavailable)
		cancel()
		synctest.Wait()

		for _, waiter := range waiters {
			if waiter.Code != http.StatusServiceUnavailable || waiter.Body.Len() != 0 {
				t.Error("waiter did not exit on cancellation")
			}
		}

		close(release)
		synctest.Wait()
		checkPreview(t, public, previewRequest(t, route), http.StatusOK)
	})
}
