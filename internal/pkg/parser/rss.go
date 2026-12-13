package parser

import (
	"net/url"
	"strings"
)

type rssChannel struct {
	Items []rssItem `xml:"item"`
}

type rssItem struct {
	GUID        rssGUID `xml:"guid"`
	Title       string  `xml:"title"`
	Link        string  `xml:"link"`
	Comments    string  `xml:"comments"`
	Description string  `xml:"description"`
	PubDate     string  `xml:"pubDate"`
}

type rssGUID struct {
	Value       string `xml:",chardata"`
	IsPermaLink string `xml:"isPermaLink,attr"`
}

func (guid rssGUID) permalink() string {
	if guid.IsPermaLink != "" && !strings.EqualFold(guid.IsPermaLink, "true") {
		return ""
	}

	link := strings.TrimSpace(guid.Value)

	ref, err := url.Parse(link)
	if err != nil || ref.Hostname() == "" || (ref.Scheme != "http" && ref.Scheme != "https") {
		return ""
	}

	return link
}

func (entry *rssItem) item(base *url.URL) *Item {
	link := resolve(base, entry.Link)
	if link == "" {
		link = entry.GUID.permalink()
	}

	return &Item{ //nolint:exhaustruct // dates set by Result.add
		ID:          entry.GUID.Value,
		Title:       entry.Title,
		Link:        link,
		CommentsURL: resolve(base, entry.Comments),
		Description: entry.Description,
	}
}
