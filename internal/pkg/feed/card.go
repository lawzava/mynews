package feed

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/draw"
	_ "image/gif" // Register GIF for image.DecodeConfig and image.Decode.
	"image/jpeg"
	_ "image/png" // Register PNG for image.DecodeConfig and image.Decode.
	"io"
	"mime"
	"mynews/internal/pkg/article"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	imageTimeout  = 3 * time.Second
	jpegType      = "image/jpeg"
	maxImageBytes = 2 << 20
	maxEdge       = 4096
	maxPixels     = 4 << 20
	thumbSize     = 480
)

type storyCard struct {
	Site        string `json:"site,omitempty"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Excerpt     string `json:"excerpt,omitempty"`
	Thumbnail   string `json:"thumbnail,omitempty"`
}

func makeCard(meta article.Metadata, text article.Preview) storyCard {
	const (
		siteLimit    = 100
		titleLimit   = 300
		summaryLimit = 600
	)

	var card storyCard

	card.Site = cardText(meta.Site, siteLimit)
	card.Title = cardText(meta.Title, titleLimit)
	card.Description = cardText(meta.Description, summaryLimit)

	for _, line := range text.Paragraphs {
		if excerpt := cardText(line, summaryLimit); excerpt != "" {
			card.Excerpt = excerpt

			break
		}
	}

	return card
}

func cardText(value string, limit int) string {
	text := strings.Join(strings.Fields(publicText(value)), " ")
	if utf8.RuneCountInString(text) > limit {
		return string([]rune(text)[:limit]) + "…"
	}

	return text
}

func (s *previewStore) renderCard(ctx context.Context, page *cachedPreview) []byte {
	if page.empty() {
		return nil
	}

	// Page waiters can already read the article. Request an image only for
	// cards, with a separate timeout and cache key, never for a text preview.
	card := page.card
	if page.imageURL != "" && ctx.Err() == nil {
		thumb := s.get(ctx, page.imageURL, true)
		if thumb != nil && thumb.body != nil {
			card.Thumbnail = "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(thumb.body)
		}
	}

	data, err := json.Marshal(card)
	if err != nil {
		return nil
	}

	return data
}

func imageLink(base *url.URL, ref string) string {
	if ref == "" || strings.Contains(ref, `\`) {
		return ""
	}

	resolved, err := base.Parse(ref)
	if err != nil || resolved.Scheme != secureScheme || resolved.User != nil ||
		!domain.MatchString(resolved.Hostname()) || resolved.Port() != "" && resolved.Port() != "443" {
		return ""
	}

	return publicURL(resolved.String())
}

func thumbnailBody(ctx context.Context, resp *http.Response) []byte {
	kind, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || resp.StatusCode != http.StatusOK || !supportedImage(kind) {
		return nil
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
	if err != nil || len(data) > maxImageBytes || ctx.Err() != nil {
		return nil
	}

	if !validImage(ctx, data, kind) {
		return nil
	}

	source, _, err := image.Decode(newDecodeReader(ctx, data))
	if err != nil || ctx.Err() != nil {
		return nil
	}

	return resize(source)
}

func supportedImage(kind string) bool {
	return kind == jpegType || kind == "image/png" || kind == "image/gif"
}

// Fail closed even if metadata happens to contain a start-of-scan marker.
// Pixel and byte limits alone don't bound the number of progressive passes.
func withinScanBudget(data []byte) bool {
	const maxScans = 64

	return bytes.Count(data, []byte{0xff, 0xda}) <= maxScans
}

type decodeReader struct {
	data  []byte
	check func() error
}

func newDecodeReader(ctx context.Context, data []byte) *decodeReader {
	return &decodeReader{data: data, check: ctx.Err}
}

func (r *decodeReader) Read(buf []byte) (int, error) {
	err := r.check()
	if err != nil {
		return 0, fmt.Errorf("decoding thumbnail: %w", err)
	}

	if len(r.data) == 0 {
		return 0, io.EOF
	}

	count := copy(buf, r.data)
	r.data = r.data[count:]

	return count, nil
}

func validImage(ctx context.Context, data []byte, kind string) bool {
	if kind == jpegType && !withinScanBudget(data) {
		return false
	}

	cfg, format, err := image.DecodeConfig(newDecodeReader(ctx, data))

	return err == nil && "image/"+format == kind && cfg.Width > 0 && cfg.Height > 0 &&
		cfg.Width <= maxEdge && cfg.Height <= maxEdge && cfg.Width*cfg.Height <= maxPixels
}

func resize(source image.Image) []byte {
	bounds := source.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	scale := max(width, height, thumbSize)
	widthOut := max(1, width*thumbSize/scale)
	heightOut := max(1, height*thumbSize/scale)
	out := image.NewRGBA(image.Rect(0, 0, widthOut, heightOut))

	for y := range heightOut {
		for x := range widthOut {
			out.Set(x, y, source.At(bounds.Min.X+x*width/widthOut, bounds.Min.Y+y*height/heightOut))
		}
	}

	// JPEG has no alpha. Composite only after resizing to bound extra memory.
	opaque := image.NewRGBA(out.Bounds())
	draw.Draw(opaque, opaque.Bounds(), image.White, out.Bounds().Min, draw.Src)
	draw.Draw(opaque, opaque.Bounds(), out, out.Bounds().Min, draw.Over)

	var data bytes.Buffer
	if jpeg.Encode(&data, opaque, nil) != nil {
		return nil
	}

	return data.Bytes()
}
