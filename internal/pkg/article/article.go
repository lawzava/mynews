// Package article fetches a web page and extracts its readable paragraph text,
// used as a best-effort source for summarizing stories whose feed entry has no
// description of its own.
package article

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mynews/internal/pkg/safehttp"
	"net/http"
	"strings"
	"time"

	"golang.org/x/net/html"
)

const (
	fetchTimeout    = 20 * time.Second
	maxArticleBytes = 4 << 20 // 4 MiB is plenty for an article's HTML
	styleTag        = "style"
	breakTag        = "br"
)

var errBadResponseCode = errors.New("bad response code")

//nolint:gochecknoglobals // reuse the guarded transport and its connection pool
var client = safehttp.Client(fetchTimeout)

// FetchText downloads url and returns the concatenated text of its <p> elements.
func FetchText(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return "", fmt.Errorf("building article request: %w", err)
	}

	req.Header.Set("User-Agent", "Mynews/1.0")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetching article: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", errBadResponseCode
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxArticleBytes))
	if err != nil {
		return "", fmt.Errorf("reading article body: %w", err)
	}

	return extractText(body), nil
}

// extractText keeps visible paragraph text, including inline formatting.
func extractText(htmlBytes []byte) string {
	doc, err := html.Parse(bytes.NewReader(htmlBytes))
	if err != nil {
		return ""
	}

	var builder strings.Builder

	appendParagraphs(&builder, doc, false)

	return strings.Join(strings.Fields(builder.String()), " ")
}

func appendParagraphs(builder *strings.Builder, node *html.Node, inParagraph bool) {
	if node.Type == html.TextNode {
		if inParagraph {
			builder.WriteString(node.Data)
		}

		return
	}

	if nonProse(node.Data) {
		return
	}

	switch node.Data {
	case "p":
		inParagraph = true

		builder.WriteByte(' ')
	case breakTag:
		builder.WriteByte(' ')
	}

	for child := range node.ChildNodes() {
		appendParagraphs(builder, child, inParagraph)
	}
}

func nonProse(tag string) bool {
	switch tag {
	case "nav", "aside", "footer", "script", styleTag, "template", "noscript", "pre", "picture", "svg",
		"button", "input", "label", "select", "textarea", "datalist", "output":
		return true
	default:
		return false
	}
}
