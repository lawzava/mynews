package parser

import (
	"net/url"
	"strings"
)

type atomItem struct {
	ID        string     `xml:"id"`
	Title     string     `xml:"title"`
	Published string     `xml:"published"`
	Updated   string     `xml:"updated"`
	Links     []atomLink `xml:"link"`
	Summary   string     `xml:"summary"`
	Content   string     `xml:"content"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Type string `xml:"type,attr"`
}

func (entry *atomItem) link() string {
	const alternateIRI = "http://www.iana.org/assignments/relation/alternate"

	var fallback string

	for _, link := range entry.Links {
		if (link.Rel != "" && link.Rel != "alternate" && link.Rel != alternateIRI) ||
			strings.TrimSpace(link.Href) == "" {
			continue
		}

		mediaType, _, _ := strings.Cut(link.Type, ";")
		switch strings.ToLower(strings.TrimSpace(mediaType)) {
		case "text/html", "application/xhtml+xml":
			return link.Href
		case "":
			fallback = link.Href
		default:
			if fallback == "" {
				fallback = link.Href
			}
		}
	}

	return fallback
}

func (entry *atomItem) item(base *url.URL) *Item {
	description := entry.Summary
	if description == "" {
		description = entry.Content
	}

	return &Item{ //nolint:exhaustruct // no comments; dates set by Result.add
		ID:          entry.ID,
		Title:       entry.Title,
		Link:        resolve(base, entry.link()),
		Description: description,
	}
}
