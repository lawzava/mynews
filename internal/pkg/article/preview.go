package article

import (
	"bytes"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	maxText       = 64 << 10
	maxParagraphs = 300
	minProse      = 40
	teaserBytes   = 160
	bodyRank      = 1
	mainRank      = 2
	articleRank   = 3
	classAttr     = "class"
	idAttr        = "id"
)

// Preview contains plain text only. Truncated refers to the extracted prose,
// never a partial download.
type Preview struct {
	Paragraphs []string `json:"paragraphs"`
	Truncated  bool     `json:"truncated"`
}

type section struct {
	Preview

	size int
	rank int
}

func (s *section) add(text string) {
	if text == "" || s.Truncated {
		return
	}

	if len(s.Paragraphs) == maxParagraphs {
		s.Truncated = true

		return
	}

	if left := maxText - s.size; len(text) > left {
		for left > 0 && !utf8.RuneStart(text[left]) {
			left--
		}

		s.Truncated = true
		text = strings.TrimSpace(text[:left])
	}

	if text != "" {
		s.Paragraphs = append(s.Paragraphs, text)
		s.size += len(text)
	}
}

var restricted = regexp.MustCompile(`(?i)\bisAccessibleForFree["']?\s*:\s*["']?false\b`)

// ExtractPreview prefers one article over a main region or the whole body.
// Fail closed for explicit access restrictions rather than reading a hidden
// copy, structured data, scripts, or fragments from behind a subscription gate.
func ExtractPreview(body []byte) Preview {
	text, _ := ExtractPage(body)

	return text
}

// ExtractPage reads publisher-provided head metadata separately from prose.
// Public link cards do not require or imply access to article text.
func ExtractPage(body []byte) (Preview, Metadata) {
	return extractPage(body, false)
}

// ExtractDiscussion reads a Hacker News item instead of generic article prose.
func ExtractDiscussion(body []byte) (Preview, Metadata) {
	return extractPage(body, true)
}

func extractPage(body []byte, discussion bool) (Preview, Metadata) {
	var empty Preview

	var meta Metadata

	if !utf8.Valid(body) {
		return empty, meta
	}

	root, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return empty, meta
	}

	meta = metadata(root)

	if restricted.Match(body) || gated(root, discussion) {
		return empty, meta
	}

	var best, document section
	if discussion {
		if document.discussion(root, nil) {
			document.Truncated = true
		}

		return document.Preview, meta
	}

	for child := range root.ChildNodes() {
		document.scan(child, &best)
	}

	return best.Preview, meta
}

// Each section owns only its own paragraphs. Keep the longest useful section
// at the highest rank instead of concatenating cards for unrelated articles.
func (s *section) scan(node *html.Node, best *section) {
	if node.Type != html.ElementNode || skip(node) {
		return
	}

	if node.Data == "p" {
		s.paragraph(node)

		return
	}

	current := s
	if rank := sectionRank(node.Data); rank != 0 {
		current = new(section)
		current.rank = rank
	}

	for child := range node.ChildNodes() {
		current.scan(child, best)
	}

	if current != s {
		best.consider(current)
	}
}

func sectionRank(tag string) int {
	switch tag {
	case "article":
		return articleRank
	case "main":
		return mainRank
	case "body":
		return bodyRank
	default:
		return 0
	}
}

func (s *section) consider(candidate *section) {
	// A short article card should compete on length with the surrounding
	// main story, not win solely because of its tag.
	if candidate.rank == articleRank && candidate.size < teaserBytes {
		candidate.rank = mainRank
	}

	if candidate.size >= minProse &&
		(candidate.rank > s.rank || candidate.rank == s.rank && candidate.size > s.size) {
		*s = *candidate
	}
}

var (
	restrictedClass = regexp.MustCompile(`(?i)paywall|subscribers?[-_]?only|members?[-_]?only|subscription[-_]?gate`)
	gate            = regexp.MustCompile(`(?i)(subscribe|signin|login)to(continue|read)|subscribersonly`)
)

// Inspect access markers even in containers excluded from the preview.
// Keep only enough overlap for a gate phrase split across inline elements;
// never collect these nodes as article text or rescan entire subtrees.
func gated(root *html.Node, discussion bool) bool {
	tail := ""

	return gateIn(root, discussion, &tail)
}

// HN users may discuss subscription prompts. Ignore only their words, not
// structural access markers or notices elsewhere on the page.
func gateIn(parent *html.Node, discussion bool, tail *string) bool {
	for node := range parent.ChildNodes() {
		if node.Type == html.ElementNode {
			words := tail
			if discussion && (matches(node, atom.Div, postClass) || matches(node, atom.Div, commentClass)) {
				words = nil
			}

			if !accessible(node) || gateIn(node, discussion, words) {
				return true
			}
		} else if node.Type == html.TextNode && gateText(node, tail) {
			return true
		}
	}

	return false
}

func gateText(node *html.Node, tail *string) bool {
	const overlap = 32 // longer than the longest whitespace-free gate phrase

	if tail == nil || node.Parent.DataAtom == atom.Script || node.Parent.DataAtom == atom.Style {
		return false
	}

	text := *tail + strings.Join(strings.Fields(node.Data), "")
	*tail = text[max(0, len(text)-overlap):]

	return gate.MatchString(text)
}

func accessible(node *html.Node) bool {
	var accessField, denied bool

	for _, attr := range node.Attr {
		switch attr.Key {
		case classAttr, idAttr:
			if restrictedClass.MatchString(attr.Val) {
				return false
			}
		case "itemprop", propertyAttr, nameAttr:
			accessField = accessField || strings.EqualFold(attr.Val, "isAccessibleForFree")
		case contentAttr:
			denied = strings.EqualFold(attr.Val, "false")
		case "data-paywall", "data-paywalled":
			return false
		}
	}

	return !accessField || !denied
}

var (
	ignoredClass = regexp.MustCompile(`(?i)(^|\s)(hidden|is-hidden|u-hidden|visually-?hidden|d-none|sr-only|` +
		`screen-reader-only|invisible)(\s|$)|cookie|newsletter|related-|social-|share-|advert|comments`)
	ignoredRole = regexp.MustCompile(`(?i)^(navigation|dialog|menu|banner|contentinfo|complementary)$`)
	hiddenStyle = regexp.MustCompile(`(?i)display:none|visibility:(hidden|collapse)|opacity:0([;!]|$)|filter:blur`)
)

func skip(node *html.Node) bool {
	if nonProse(node.Data) {
		return true
	}

	switch node.Data {
	case "header", "dialog", "form", "iframe", "video", "audio", "object", "canvas", "details", "menu", "figcaption":
		return true
	}

	return hiddenNode(node)
}

func hiddenNode(node *html.Node) bool {
	for _, attr := range node.Attr {
		if hidden(attr.Key, attr.Val) {
			return true
		}
	}

	return false
}

func hidden(key, value string) bool {
	switch key {
	case "hidden", "inert":
		return true
	case "aria-hidden":
		return strings.EqualFold(value, "true")
	case classAttr, idAttr:
		return ignoredClass.MatchString(value)
	case "role":
		return ignoredRole.MatchString(value)
	case styleTag:
		return hiddenStyle.MatchString(strings.Join(strings.Fields(value), ""))
	}

	return false
}

type prose struct {
	strings.Builder

	linked int
}

func (p *prose) inline(node *html.Node) {
	if node.Type == html.TextNode {
		p.WriteString(node.Data)

		return
	}

	if skip(node) {
		return
	}

	if node.Data == breakTag {
		p.WriteByte(' ')
	}

	before := p.Len()
	for child := range node.ChildNodes() {
		p.inline(child)
	}

	if node.Data == "a" {
		p.linked += p.Len() - before
	}
}

var boilerplate = regexp.MustCompile(`(?i)we use cookies|accept cookies|^read more|^sign up for`)

func (s *section) paragraph(node *html.Node) {
	var content prose

	content.inline(node)

	text := strings.Join(strings.Fields(content.String()), " ")
	if content.linked*2 >= len(text) || boilerplate.MatchString(text) {
		return
	}

	s.add(text)
}
