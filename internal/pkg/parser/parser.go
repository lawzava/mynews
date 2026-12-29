package parser

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mynews/internal/pkg/timeparser"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/html/charset"
)

type Item struct {
	ID                string
	Title             string
	Link              string
	CommentsURL       string
	Description       string
	PublishedAt       string
	PublishedAtParsed time.Time
	feedLink          bool
}

// IsFeedLink reports whether the article points back to the final feed
// document. Keep only the result, not a possibly signed redirect URL.
func (item *Item) IsFeedLink() bool { return item.feedLink }

type Result struct {
	Items       []Item
	Skipped     int // Entries with no usable publication date.
	NotModified bool
}

var errInvalidFeed = errors.New("invalid feed document")

func ParseURL(ctx context.Context, address string) ([]Item, error) {
	result, err := fetch(ctx, address, nil)
	if err != nil {
		return nil, fmt.Errorf("parsing from url: %w", err)
	}

	return result.Items, nil
}

func parse(body []byte, base *url.URL) (Result, error) {
	decoder := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(body, []byte("\ufeff"))))
	decoder.CharsetReader = charset.NewReaderLabel

	var (
		feed document
		root xml.Name
	)

	// DecodeElement stops at the closing tag. Check the rest of the
	// document too, so a second root cannot silently replace a snapshot.
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return Result{}, fmt.Errorf("reading feed XML: %w", err)
		}

		switch tok := token.(type) {
		case xml.StartElement:
			if root.Local != "" {
				return Result{}, errInvalidFeed
			}

			err = decoder.DecodeElement(&feed, &tok)
			if err != nil {
				return Result{}, fmt.Errorf("decoding feed XML: %w", err)
			}

			root = tok.Name
		case xml.CharData:
			if len(bytes.TrimSpace(tok)) != 0 {
				return Result{}, errInvalidFeed
			}
		}
	}

	return feed.result(root, base)
}

type document struct {
	Channel *rssChannel `xml:"channel"`
	Entries []atomItem  `xml:"entry"`
}

func (feed *document) result(root xml.Name, base *url.URL) (Result, error) {
	var result Result

	switch {
	case root.Local == "rss" && feed.Channel != nil:
		for i := range feed.Channel.Items {
			entry := &feed.Channel.Items[i]
			result.add(entry.item(base), base, entry.PubDate)
		}
	case root.Local == "feed" && root.Space == "http://www.w3.org/2005/Atom":
		for i := range feed.Entries {
			entry := &feed.Entries[i]
			result.add(entry.item(base), base, entry.Published, entry.Updated)
		}
	default:
		return Result{}, fmt.Errorf("%w: %q", errInvalidFeed, root.Local)
	}

	return result, nil
}

func (result *Result) add(item *Item, base *url.URL, dates ...string) {
	for _, date := range dates {
		parsed, err := timeparser.ParseUTC(date)
		if err == nil {
			item.PublishedAt = date
			item.PublishedAtParsed = parsed
			item.feedLink = sameDocument(base, item.Link)
			result.Items = append(result.Items, *item)

			return
		}
	}

	result.Skipped++
}

func sameDocument(base *url.URL, link string) bool {
	if base == nil {
		return false
	}

	ref, err := url.Parse(link)
	if err != nil || ref.Scheme != base.Scheme || !strings.EqualFold(ref.Host, base.Host) ||
		ref.RawQuery != base.RawQuery {
		return false
	}

	// Fragment references may have removed dot segments from the base path.
	return ref.Path == base.Path || ref.Path == base.ResolveReference(new(url.URL)).Path
}

func resolve(base *url.URL, link string) string {
	link = strings.TrimSpace(link)
	if link == "" || base == nil {
		return link
	}

	ref, err := url.Parse(link)
	if err != nil || ref.IsAbs() {
		return link
	}

	return base.ResolveReference(ref).String()
}
