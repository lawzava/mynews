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
	cardPrefix      = "/card/"
	previewTimeout  = 8 * time.Second
	previewLifetime = 2 * time.Minute
	previewCooldown = 30 * time.Second
	maxPreviews     = 64
	maxFetching     = 4
	maxWaiting      = 32
	maxHTMLBytes    = 2 << 20
)

// Only called on the sanitized reader document. HN item pages require an ID.
func previewLinks(doc Document) map[string]string {
	links := make(map[string]string, len(doc.Items))

	for _, item := range doc.Items {
		u, err := url.Parse(item.URL)
		if err != nil || u.Scheme != secureScheme || !domain.MatchString(u.Hostname()) ||
			(u.Port() != "" && u.Port() != "443") ||
			(strings.EqualFold(u.Hostname(), "news.ycombinator.com") && strings.TrimRight(u.Path, "/") == "/item" &&
				!discussion.MatchString(item.URL)) {
			continue
		}

		links[item.ID] = item.URL
	}

	return links
}

func (e *endpoint) servePreview(writer http.ResponseWriter, req *http.Request) {
	prefix := previewPrefix
	if strings.HasPrefix(req.URL.Path, cardPrefix) {
		prefix = cardPrefix
	}

	story, found := strings.CutPrefix(req.RequestURI, prefix)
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

	e.writePreview(writer, req, story, prefix == cardPrefix)
}

func (e *endpoint) writePreview(writer http.ResponseWriter, req *http.Request, story string, card bool) {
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

	entry := e.previews.get(req.Context(), link, false)

	var data []byte
	if entry != nil {
		data = entry.body
		if card && e.cache.Load().links[story] == link {
			data = e.previews.renderCard(req.Context(), entry)
		}
	}

	writeResult(writer, entry, data, e.cache.Load().links[story] == link)
}

func writeResult(writer http.ResponseWriter, entry *cachedPreview, data []byte, current bool) {
	switch {
	case !current: // changed or evicted while fetching
		writer.WriteHeader(http.StatusNotFound)
	case entry == nil || entry.expires.IsZero():
		writer.WriteHeader(http.StatusServiceUnavailable)
	case data == nil:
		writer.WriteHeader(http.StatusBadGateway)
	default:
		writer.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = writer.Write(data)
	}
}

type cachedPreview struct {
	previewContent

	done    chan struct{}
	expires time.Time // zero while fetching
}

type previewContent struct {
	body     []byte // preview JSON or a re-encoded thumbnail
	card     storyCard
	imageURL string
}

func (p *previewContent) empty() bool {
	var empty storyCard

	return p.body == nil && p.card == empty && p.imageURL == ""
}

type previewStore struct {
	client   *http.Client
	hnClient *http.Client
	mu       sync.Mutex
	active   int
	urls     map[string]*cachedPreview
	waiting  chan struct{}
}

func previewClient(http1Only bool) *http.Client {
	client := safehttp.Client(previewTimeout)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	if transport, ok := client.Transport.(*http.Transport); ok {
		transport.MaxIdleConns = maxFetching
		transport.IdleConnTimeout = previewCooldown
		transport.MaxResponseHeaderBytes = headerBytes

		// HN returns 419 to Go's HTTP/2 client. Keep the safehttp dialer.
		if http1Only {
			transport.Protocols = new(http.Protocols)
			transport.Protocols.SetHTTP1(true)
		}
	}

	return client
}

func newPreviewStore() *previewStore {
	return &previewStore{
		client: previewClient(false), hnClient: previewClient(true), mu: sync.Mutex{}, active: 0,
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
		case !entry.empty() && (oldest == "" || entry.expires.Before(s.urls[oldest].expires)):
			oldest = key
		}
	}

	return oldest
}

// Deduplicate even when different stories project to the same URL.
func (s *previewStore) reserve(link string, thumbnail bool) (*cachedPreview, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	oldest := s.pruneLocked()

	if p, ok := s.urls[link]; ok {
		return p, false
	}

	// Never occupy all publisher slots with optional images.
	if s.active >= maxFetching || thumbnail && s.active >= maxFetching-1 || len(s.urls) >= maxPreviews && oldest == "" {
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

func (s *previewStore) get(ctx context.Context, link string, thumbnail bool) *cachedPreview {
	key, timeout := link, previewTimeout
	if thumbnail {
		key, timeout = "image:"+link, imageTimeout
	}

	entry, fetch := s.reserve(key, thumbnail)
	if !fetch {
		return s.wait(ctx, entry)
	}

	// The first handler does the work, even if its visitor closes the popup.
	// Publish only complete results. A panic must free the slot and wake all
	// waiters before propagating to net/http.
	var (
		content previewContent
		expires time.Time
	)

	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()

		s.active--

		if expires.IsZero() {
			delete(s.urls, key)
		}

		entry.previewContent, entry.expires = content, expires
		close(entry.done)
	}()

	publisherCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()

	content = s.fetch(publisherCtx, link, thumbnail)
	expires = time.Now().Add(previewLifetime)

	if content.empty() {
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

func (s *previewStore) fetch(ctx context.Context, link string, thumbnail bool) previewContent {
	var content previewContent

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, http.NoBody)
	if err != nil {
		return content
	}

	req.Header.Set("User-Agent", "Mynews/1.0")

	client, extract := s.client, article.ExtractPage
	if !thumbnail && discussion.MatchString(link) {
		client, extract = s.hnClient, article.ExtractDiscussion
	}

	resp, err := client.Do(req)
	if err != nil {
		return content
	}
	defer func() { _ = resp.Body.Close() }()

	if thumbnail {
		content.body = thumbnailBody(ctx, resp)

		return content
	}

	return previewBody(ctx, resp, req.URL, extract)
}

func previewBody(ctx context.Context, resp *http.Response, base *url.URL,
	extract func([]byte) (article.Preview, article.Metadata),
) previewContent {
	var content previewContent

	kind, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || kind != "text/html" || resp.StatusCode != http.StatusOK {
		return content
	}

	// Transport transparently decompresses gzip before this limit.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHTMLBytes+1))
	if err != nil || len(body) > maxHTMLBytes || ctx.Err() != nil {
		return content
	}

	text, meta := extract(body)

	if ctx.Err() != nil {
		return content
	}

	content.imageURL = imageLink(base, meta.Image)
	content.card = makeCard(meta, text)

	if len(text.Paragraphs) > 0 {
		data, err := json.Marshal(text)
		if err == nil {
			content.body = data
		}
	}

	return content
}
