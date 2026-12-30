package article

import (
	"cmp"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	nameAttr     = "name"
	contentAttr  = "content"
	propertyAttr = "property"
)

// Metadata is untrusted. Never serialize the raw image reference.
type Metadata struct {
	Site, Title, Description, Image string
}

func metadata(root *html.Node) Metadata {
	fields := make(map[string]string)

	for node := range root.Descendants() {
		if node.Type != html.ElementNode || node.DataAtom != atom.Head {
			continue
		}

		for child := range node.ChildNodes() {
			if child.DataAtom == atom.Title && child.FirstChild != nil {
				fields["title"] = strings.TrimSpace(child.FirstChild.Data)
			} else if child.DataAtom == atom.Meta {
				readField(fields, child)
			}
		}

		break
	}

	return Metadata{
		Site:        cmp.Or(fields["og:site_name"], fields["application-name"]),
		Title:       cmp.Or(fields["og:title"], fields["twitter:title"], fields["title"]),
		Description: cmp.Or(fields["og:description"], fields["twitter:description"], fields["description"]),
		Image: cmp.Or(fields["og:image:secure_url"], fields["og:image"], fields["og:image:url"],
			fields["twitter:image"], fields["twitter:image:src"]),
	}
}

func readField(fields map[string]string, node *html.Node) {
	const maxField = 4096

	var key, value string

	for _, attr := range node.Attr {
		switch attr.Key {
		case nameAttr, propertyAttr:
			key = strings.ToLower(strings.TrimSpace(attr.Val))
		case contentAttr:
			value = strings.TrimSpace(attr.Val)
		}
	}

	switch key {
	case "og:site_name", "application-name", "og:title", "twitter:title", "og:description", "twitter:description",
		"description", "og:image:secure_url", "og:image", "og:image:url", "twitter:image", "twitter:image:src":
		if len(value) <= maxField && fields[key] == "" {
			fields[key] = value
		}
	}
}
