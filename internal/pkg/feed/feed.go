// Package feed publishes a bounded projection of delivered stories.
package feed

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mynews/internal/pkg/broadcast"
	"mynews/internal/pkg/storage"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	version      = 1
	maxItems     = 500
	maxTitle     = 1024
	maxURL       = 4096
	maxSummary   = 1280
	idBytes      = 16
	percent      = 100
	secureScheme = "https"
	// Covers 500 full-sized items even with six-byte JSON escape sequences.
	maxDocument = 20 << 20
)

var errInvalid = errors.New("invalid or incompatible feed snapshot")

type Document struct {
	Version int     `json:"version"`
	Items   []*Item `json:"items"`
}

// Only the mirror snapshot and reader include ratings. Subscription formats
// always serialize Document, and older snapshots simply have no ratings.
type snapshot struct {
	Document

	Scores map[string]int `json:"scores,omitempty"`
}

func (s snapshot) project(doc Document) snapshot {
	next := snapshot{Document: doc, Scores: make(map[string]int)}
	for _, item := range doc.Items {
		if value, ok := s.Scores[item.ID]; ok && value >= 0 && value <= percent {
			next.Scores[item.ID] = value
		}
	}

	return next
}

type Item struct {
	ID          string    `json:"id"`
	PublishedAt time.Time `json:"publishedAt"`
	Title       string    `json:"title"`
	URL         string    `json:"url"`
	Summary     string    `json:"summary,omitempty"`
}

func (item *Item) valid() bool {
	if !validID(item.ID) || item.PublishedAt.IsZero() || item.PublishedAt.Location() != time.UTC ||
		len(item.Title) > maxTitle || strings.TrimSpace(item.Title) == "" || len(item.Summary) > maxSummary {
		return false
	}

	return validURL(item.URL)
}

func validID(id string) bool {
	if len(id) != hex.EncodedLen(idBytes) {
		return false
	}

	_, err := hex.DecodeString(id)

	return err == nil
}

func validURL(raw string) bool {
	if len(raw) > maxURL || strings.ContainsAny(raw, " \t\r\n\\<>\"") {
		return false
	}

	link, err := url.Parse(raw)
	if err != nil || link.Hostname() == "" || link.User != nil || strings.HasSuffix(link.Host, ":") ||
		(link.Scheme != secureScheme && link.Scheme != "http") {
		return false
	}

	return validPort(link.Port())
}

func validPort(port string) bool {
	if port == "" {
		return true
	}

	value, err := strconv.ParseUint(port, 10, 16)

	return err == nil && value != 0
}

func order(a, b *Item) int {
	return cmp.Or(b.PublishedAt.Compare(a.PublishedAt), cmp.Compare(a.ID, b.ID))
}

func (doc Document) valid() bool {
	if doc.Version != version || doc.Items == nil || len(doc.Items) > maxItems {
		return false
	}

	seen := make(map[string]bool, len(doc.Items))
	for _, item := range doc.Items {
		if item == nil || !item.valid() || seen[item.ID] {
			return false
		}

		seen[item.ID] = true
	}

	return slices.IsSortedFunc(doc.Items, order)
}

// DecodeRemote accepts additive fields from newer v1 publishers.
func DecodeRemote(reader io.Reader) (Document, error) {
	doc, err := decode(reader, false)

	return doc.Document, err
}

func decode(reader io.Reader, strict bool) (snapshot, error) {
	var empty snapshot

	data, err := io.ReadAll(io.LimitReader(reader, maxDocument+1))
	if err != nil || len(data) > maxDocument || !utf8.Valid(data) {
		return empty, errInvalid
	}

	var doc snapshot

	var target any = &doc.Document

	decoder := json.NewDecoder(bytes.NewReader(data))

	if strict {
		target = &doc

		decoder.DisallowUnknownFields()
	}

	if decoder.Decode(target) != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) || !doc.valid() ||
		len(doc.Scores) != len(doc.project(doc.Document).Scores) {
		return empty, errInvalid
	}

	return doc, nil
}

// Feed has a single writer, the delivery loop. Readers see immutable representations
// and never wait for serialization, disk sync or other readers' network I/O.
type Feed struct {
	endpoint

	path    string
	history snapshot
	public  *Public
}

// Public is a read-only projection. It has no reference to the original
// history, on-disk snapshot, or private HTTP cache.
type Public struct{ endpoint }

// NewPrivate keeps the access policy separate from the public zero value.
func NewPrivate(peer netip.Addr, port uint16) *Feed {
	var target Feed

	target.private = &privateAccess{peer: peer.Unmap(), port: port}

	return &target
}

// EnablePublic must be called during configuration, before Restore.
func (f *Feed) EnablePublic(proxy netip.Addr) *Public {
	f.public = new(Public)
	f.public.sanitized = true
	f.public.proxy = proxy.Unmap()
	f.public.previews = newPreviewStore()

	return f.public
}

// IsPrivate identifies the in-process mirror that shares notification polling.
func (f *Feed) IsPrivate() bool { return f.private != nil }

// Name separates both the delivery queue and the on-disk history by audience.
func (f *Feed) Name() string {
	if f.IsPrivate() {
		return "private-feed"
	}

	return "feed"
}

func (f *Feed) Restore(path string) error {
	doc := snapshot{Document: Document{Version: version, Items: []*Item{}}, Scores: nil}

	file, err := os.Open(filepath.Clean(path))
	switch {
	case err == nil:
		defer func() { _ = file.Close() }()

		doc, err = decode(file, true)
		if err != nil {
			return err
		}
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("opening feed snapshot: %w", err)
	}

	err = f.update(doc, false)
	if err != nil {
		return err
	}

	f.path = path

	return nil
}

func (f *Feed) Send(ctx context.Context, message broadcast.Story) error {
	err := ctx.Err()
	if err != nil {
		return fmt.Errorf("publishing feed: %w", err)
	}

	delivery := broadcast.DeliveryFrom(ctx)

	item := &Item{
		ID: delivery.ID, PublishedAt: delivery.PublishedAt.UTC(),
		Title: message.Title, URL: message.URL, Summary: message.Summary,
	}
	if !item.valid() {
		return &broadcast.PermanentError{Err: errInvalid}
	}

	for i := range f.history.Items {
		if f.history.Items[i].ID == item.ID {
			return nil
		}
	}

	idx, _ := slices.BinarySearchFunc(f.history.Items, item, order)
	if idx == maxItems {
		return nil
	}

	items := slices.Insert(slices.Clone(f.history.Items), idx, item)
	next := f.history.project(Document{Version: version, Items: items[:min(len(items), maxItems)]})

	if (f.IsPrivate() || f.public != nil) && message.Score > 0 && message.Score <= 1 {
		// Match Telegram's %.0f rounding, including ties and small positives.
		next.Scores[item.ID] = int(math.RoundToEven(message.Score * percent))
	}

	return f.update(next, true)
}

func (f *Feed) update(next snapshot, persist bool) error {
	cache, err := render(next.Document)
	if err != nil {
		return err
	}

	var projection *representations

	if f.public != nil {
		projection, err = renderPublic(next)
		if err != nil {
			return err
		}
	}

	if persist {
		err = storage.WriteSnapshot(f.path, next)
		if err != nil {
			return fmt.Errorf("writing feed snapshot: %w", err)
		}
	}

	f.history = next
	f.cache.Store(cache)

	if projection != nil {
		f.public.cache.Store(projection)
	}

	return nil
}
