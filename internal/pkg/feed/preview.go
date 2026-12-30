package feed

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"mynews/internal/pkg/article"
	"mynews/internal/pkg/safehttp"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	previewPrefix   = "/preview/"
	previewTimeout  = 8 * time.Second
	previewLifetime = 2 * time.Minute
	previewCooldown = 30 * time.Second
	maxPreviews     = 64
	maxFetching     = 4
	maxWaiting      = 32
	maxHTMLBytes    = 2 << 20
)

// Only called on the sanitized document, whose URLs have no credentials,
// query or fragment. In particular an HN item no longer identifies a story.
func previewLinks(doc Document) map[string]string {
	links := make(map[string]string, len(doc.Items))

	for _, item := range doc.Items {
		u, err := url.Parse(item.URL)
		if err != nil || u.Scheme != secureScheme || !domain.MatchString(u.Hostname()) ||
			(u.Port() != "" && u.Port() != "443") ||
			(strings.EqualFold(u.Hostname(), "news.ycombinator.com") && strings.TrimRight(u.Path, "/") == "/item") {
			continue
		}

		links[item.ID] = item.URL
	}

	return links
}

func (e *endpoint) servePreview(writer http.ResponseWriter, req *http.Request) {
	story, found := strings.CutPrefix(req.RequestURI, previewPrefix)
	if !found || !validID(story) {
		writer.WriteHeader(http.StatusNotFound)

		return
	}

	if req.Method != http.MethodGet {
		writer.Header().Set("Allow", http.MethodGet)
		writer.WriteHeader(http.StatusMethodNotAllowed)

		return
	}

	if !e.withinBudget(writer, req) {
		return
	}

	values := req.Header.Values("X-Mynews-Preview")
	if len(values) != 1 || values[0] != "1" {
		writer.WriteHeader(http.StatusForbidden)

		return
	}

	e.writePreview(writer, req, story)
}

func (e *endpoint) writePreview(writer http.ResponseWriter, req *http.Request, story string) {
	cache := e.cache.Load()
	if cache == nil {
		writer.WriteHeader(http.StatusServiceUnavailable)

		return
	}

	link := cache.links[story]
	if link == "" {
		writer.WriteHeader(http.StatusNotFound)

		return
	}

	entry := e.previews.get(req.Context(), link)

	switch {
	case e.cache.Load().links[story] != link: // changed or evicted while fetching
		writer.WriteHeader(http.StatusNotFound)
	case entry == nil || entry.expires.IsZero():
		writer.WriteHeader(http.StatusServiceUnavailable)
	case entry.body == nil:
		writer.WriteHeader(http.StatusBadGateway)
	default:
		writer.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = writer.Write(entry.body)
	}
}

type cachedPreview struct {
	done    chan struct{}
	body    []byte    // nil for failures
	expires time.Time // zero while fetching
}

type previewStore struct {
	client  *http.Client
	mu      sync.Mutex
	active  int
	urls    map[string]*cachedPreview
	waiting chan struct{}
}

func newPreviewStore() *previewStore {
	client := safehttp.Client(previewTimeout)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	if transport, ok := client.Transport.(*http.Transport); ok {
		transport.MaxIdleConns = maxFetching
		transport.IdleConnTimeout = previewCooldown
		transport.MaxResponseHeaderBytes = headerBytes
	}

	return &previewStore{
		client: client, mu: sync.Mutex{}, active: 0,
		urls: make(map[string]*cachedPreview), waiting: make(chan struct{}, maxWaiting),
	}
}

// All hits have the same lifetime, so the first to expire is the oldest
// completed success. Never evict pending entries or active failure cooldowns.
func (s *previewStore) pruneLocked() string {
	now := time.Now()
	oldest := ""

	for key, entry := range s.urls {
		switch {
		case entry.expires.IsZero():
			continue
		case !now.Before(entry.expires):
			delete(s.urls, key)
		case entry.body != nil && (oldest == "" || entry.expires.Before(s.urls[oldest].expires)):
			oldest = key
		}
	}

	return oldest
}

// Deduplicate even when different stories project to the same URL.
func (s *previewStore) reserve(link string) (*cachedPreview, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	oldest := s.pruneLocked()

	if p, ok := s.urls[link]; ok {
		return p, false
	}

	if s.active >= maxFetching || len(s.urls) >= maxPreviews && oldest == "" {
		return nil, false
	}

	if len(s.urls) >= maxPreviews {
		delete(s.urls, oldest)
	}

	pending := new(cachedPreview)
	pending.done = make(chan struct{})
	s.active++
	s.urls[link] = pending

	return pending, true
}

func (s *previewStore) get(ctx context.Context, link string) *cachedPreview {
	entry, fetch := s.reserve(link)
	if !fetch {
		return s.wait(ctx, entry)
	}

	// The first handler does the work, even if its visitor closes the popup.
	// Publish only complete results. A panic must free the slot and wake all
	// waiters before propagating to net/http.
	var (
		body    []byte
		expires time.Time
	)

	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()

		s.active--

		if expires.IsZero() {
			delete(s.urls, link)
		}

		entry.body, entry.expires = body, expires
		close(entry.done)
	}()

	publisherCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), previewTimeout)
	defer cancel()

	body = s.fetch(publisherCtx, link)
	expires = time.Now().Add(previewLifetime)

	if body == nil {
		expires = time.Now().Add(previewCooldown)
	}

	return entry
}

func (s *previewStore) wait(ctx context.Context, entry *cachedPreview) *cachedPreview {
	if entry == nil {
		return nil
	}

	select {
	case <-entry.done:
		return entry
	case s.waiting <- struct{}{}:
		defer func() { <-s.waiting }()
	default:
		return nil
	}

	select {
	case <-ctx.Done():
		return nil
	case <-entry.done:
		return entry
	}
}

func (s *previewStore) fetch(ctx context.Context, link string) []byte {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, http.NoBody)
	if err != nil {
		return nil
	}

	req.Header.Set("User-Agent", "Mynews/1.0")

	resp, err := s.client.Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()

	return previewBody(ctx, resp)
}

func previewBody(ctx context.Context, resp *http.Response) []byte {
	kind, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || kind != "text/html" || resp.StatusCode != http.StatusOK {
		return nil
	}

	// Transport transparently decompresses gzip before this limit.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHTMLBytes+1))
	if err != nil || len(body) > maxHTMLBytes || ctx.Err() != nil {
		return nil
	}

	text := article.ExtractPreview(body)
	if len(text.Paragraphs) == 0 || ctx.Err() != nil {
		return nil
	}

	data, err := json.Marshal(text)
	if err != nil {
		return nil
	}

	return data
}
