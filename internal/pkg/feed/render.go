package feed

import (
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"time"
)

type representation struct {
	data        []byte
	contentType string
	tag         string
}

type representations struct {
	json, rss, reader representation
	links             map[string]string // eligible sanitized URLs, public projection only
}

func cached(data []byte, contentType string) representation {
	return representation{data: data, contentType: contentType, tag: fmt.Sprintf(`"%x"`, sha256.Sum256(data))}
}

type rss struct {
	XMLName     xml.Name  `xml:"rss"`
	Version     string    `xml:"version,attr"`
	Title       string    `xml:"channel>title"`
	Link        string    `xml:"channel>link"`
	Description string    `xml:"channel>description"`
	Items       []rssItem `xml:"channel>item"`
}

type rssItem struct {
	GUID        guid   `xml:"guid"`
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	Date        string `xml:"pubDate"`
	Description string `xml:"description,omitempty"`
}

type guid struct {
	PermaLink bool   `xml:"isPermaLink,attr"`
	ID        string `xml:",chardata"`
}

func renderPublic(next snapshot) (*representations, error) {
	safe := sanitize(next.Document)

	projection, err := render(safe.subscriptions)
	if err != nil {
		return nil, err
	}

	data, err := json.Marshal(next.project(safe.reader))
	if err != nil {
		return nil, fmt.Errorf("rendering reader: %w", err)
	}

	projection.reader = cached(data, projection.json.contentType)
	projection.links = previewLinks(safe.reader)

	return projection, nil
}

func render(doc Document) (*representations, error) {
	data, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("rendering JSON: %w", err)
	}

	channel := rss{
		XMLName: xml.Name{Space: "", Local: "rss"}, Version: "2.0", Title: "MyNews",
		Link: "https://github.com/lawzava/mynews", Description: "Selected news stories",
		Items: make([]rssItem, len(doc.Items)),
	}
	for i := range doc.Items {
		item := doc.Items[i]
		// Readers commonly interpret descriptions as HTML after XML decoding.
		channel.Items[i] = rssItem{
			GUID: guid{PermaLink: false, ID: item.ID}, Title: item.Title, Link: item.URL,
			Date: item.PublishedAt.Format(time.RFC1123Z), Description: html.EscapeString(item.Summary),
		}
	}

	body, err := xml.Marshal(channel)
	if err != nil {
		return nil, fmt.Errorf("rendering RSS: %w", err)
	}

	var reader representation

	return &representations{
		json:   cached(data, "application/json; charset=utf-8"),
		rss:    cached(body, "application/rss+xml; charset=utf-8"),
		reader: reader,
		links:  nil,
	}, nil
}
