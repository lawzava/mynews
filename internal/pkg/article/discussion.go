package article

import (
	"slices"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	postClass    = "toptext"
	commentClass = "commtext"
)

func discussionProse(node *html.Node) bool {
	return node.DataAtom == atom.Title ||
		matches(node, atom.Span, "titleline") || matches(node, atom.Span, "onstory") ||
		matches(node, atom.Div, postClass) || matches(node, atom.Div, commentClass)
}

// Keep each comment in one paragraph, with its author scoped to the row.
// Return whether there are more pages, without following the link.
func (s *section) discussion(parent *html.Node, author *string) bool {
	var more bool

	for node := range parent.ChildNodes() {
		if node.Type != html.ElementNode || skip(node) {
			continue
		}

		if s.discussionNode(node, author) {
			more = true
		}

		if s.Truncated {
			break
		}
	}

	return more
}

func (s *section) discussionNode(node *html.Node, author *string) bool {
	switch {
	case matches(node, atom.A, "morelink"):
		return true
	case commentRow(node):
		return s.discussion(node, new(string))
	case author != nil && authorLink(node):
		*author = discussionText(node)
	case matches(node, atom.Div, postClass):
		s.add(discussionText(node))
	case author != nil && matches(node, atom.Div, commentClass):
		s.add(commentText(node, *author))
	default:
		return s.discussion(node, author)
	}

	return false
}

func commentRow(node *html.Node) bool {
	if matches(node, atom.Tr, "comtr") {
		return true
	}

	// A standalone comment is the main item, not a row in the reply tree.
	if matches(node, atom.Tr, "athing") {
		for parent := range node.Ancestors() {
			if parent.DataAtom == atom.Table {
				return matches(parent, atom.Table, "fatitem")
			}
		}
	}

	return false
}

func commentText(node *html.Node, author string) string {
	text := discussionText(node)
	if text != "" && author != "" {
		return author + ": " + text
	}

	return text
}

func authorLink(node *html.Node) bool {
	return node.DataAtom == atom.A && matches(node.Parent, atom.Span, "comhead") &&
		strings.HasPrefix(attribute(node, "href"), "user?id=")
}

func discussionText(node *html.Node) string {
	var content strings.Builder

	writeDiscussion(&content, node)

	return strings.Join(strings.Fields(content.String()), " ")
}

// HN places direct text, paragraphs and code blocks in the same container.
func writeDiscussion(content *strings.Builder, node *html.Node) {
	for child := range node.ChildNodes() {
		if child.Type == html.TextNode {
			content.WriteString(child.Data)

			continue
		}

		if skip(child) && (child.DataAtom != atom.Pre || hiddenNode(child)) {
			continue
		}

		if slices.Contains([]atom.Atom{atom.P, atom.Pre, atom.Code, atom.Br}, child.DataAtom) {
			content.WriteByte(' ')
			writeDiscussion(content, child)
			content.WriteByte(' ')
		} else {
			writeDiscussion(content, child)
		}
	}
}

func matches(node *html.Node, tag atom.Atom, class string) bool {
	return node.DataAtom == tag && slices.Contains(strings.Fields(attribute(node, classAttr)), class)
}

func attribute(node *html.Node, key string) string {
	for _, attr := range node.Attr {
		if attr.Key == key {
			return attr.Val
		}
	}

	return ""
}
