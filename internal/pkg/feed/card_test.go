//nolint:testpackage // install a synthetic publisher transport
package feed

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"testing"
)

func TestJPEGScanBudget(t *testing.T) {
	t.Parallel()

	// Policy only: count marker pairs without constructing or decoding a JPEG.
	marker := []byte{0xff, 0xda}
	if !withinScanBudget(bytes.Repeat(marker, 64)) || withinScanBudget(bytes.Repeat(marker, 65)) {
		t.Fatal("expected at most 64 JPEG scan markers")
	}
}

func TestJPEGValidation(t *testing.T) {
	t.Parallel()

	data := resize(image.NewRGBA(image.Rect(0, 0, 16, 16)))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if !validImage(t.Context(), data, jpegType) || validImage(ctx, data, jpegType) {
		t.Fatal("only a live context should accept an ordinary JPEG")
	}

	// Trailing bytes leave the tiny image intact but count against the scan policy.
	padded := bytes.Join([][]byte{data, bytes.Repeat([]byte{0xff, 0xda}, 65)}, nil)
	if validImage(t.Context(), padded, jpegType) {
		t.Fatal("JPEG validation ignored the marker budget")
	}
}

func TestDecodeReaderCancellation(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	reader := newDecodeReader(ctx, []byte("hello"))
	buf := make([]byte, 1)

	count, err := reader.Read(buf)
	if count != 1 || err != nil {
		t.Fatal("first read failed")
	}

	cancel()

	count, err = reader.Read(buf)
	if count != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("read after cancellation: %d bytes, %v", count, err)
	}
}

func TestTransparentThumbnail(t *testing.T) {
	t.Parallel()

	src := image.NewRGBA(image.Rect(0, 0, 16, 16))

	got, err := jpeg.Decode(bytes.NewReader(resize(src)))
	if err != nil {
		t.Fatal(err)
	}

	red, green, blue, _ := got.At(0, 0).RGBA()
	if min(red, green, blue) < 0xf000 {
		t.Fatalf("transparent pixel should be white, got %x %x %x", red, green, blue)
	}
}

func TestThumbnailReservesPageSlot(t *testing.T) {
	t.Parallel()

	store := newPreviewStore()

	for i := range 3 {
		if _, ok := store.reserve(strconv.Itoa(i), true); !ok {
			t.Fatal("premature thumbnail limit")
		}
	}

	if _, ok := store.reserve("fourth", true); ok {
		t.Fatal("thumbnail consumed last page slot")
	}

	store.client.Transport = publisher(func(req *http.Request) (*http.Response, error) {
		checkPublisher(t, req)

		return response(http.StatusOK, pageHTML, storyHTML), nil
	})

	entry := store.get(t.Context(), link, false)
	if entry == nil || entry.body == nil {
		t.Fatal("three pending thumbnails blocked the page")
	}
}

const (
	cardRoute = "/card/" + storyID
	pngType   = "image/png"
	photoPath = "/photo"
	social    = `<title>Fallback</title><meta name="twitter:title" content="Twitter">
	<meta property="og:title" content="Engineering &amp; design">
	<meta property="og:site_name" content="Strict">
	<meta content="A different story" property="og:description">`
)

func TestCardAccess(t *testing.T) {
	t.Parallel()

	private := new(Feed)
	public := private.EnablePublic(netip.Addr{})
	project(t, private, "http://example.org")
	checkPreview(t, private, previewRequest(t, cardRoute), http.StatusNotFound)
	checkPreview(t, public, previewRequest(t, cardRoute), http.StatusNotFound)
	checkPreview(t, public, previewRequest(t, cardRoute+"?url=other"), http.StatusNotFound)

	req := previewRequest(t, cardRoute)
	req.Header.Del(header)
	checkPreview(t, public, req, http.StatusForbidden)
	req.Method = http.MethodHead
	checkPreview(t, public, req, http.StatusMethodNotAllowed)
}

func pngData(t *testing.T, width, height int) string {
	t.Helper()

	var data bytes.Buffer

	err := png.Encode(&data, image.NewGray(image.Rect(0, 0, width, height)))
	if err != nil {
		t.Fatal(err)
	}

	return data.String()
}

func TestSocialCard(t *testing.T) {
	t.Parallel()

	private := new(Feed)
	public := private.EnablePublic(netip.Addr{})
	project(t, private, link+"?private=1")

	var pages, images int

	public.previews.client.Transport = publisher(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == "https://cdn.example.org/photo.png" {
			images++

			if req.Header.Get("Authorization")+req.Header.Get("Cookie")+req.Header.Get("Referer") != "" {
				t.Fatal("leaked headers")
			}

			return response(http.StatusOK, pngType, pngData(t, 1200, 600)), nil
		}

		checkPublisher(t, req)

		pages++

		return response(http.StatusOK, pageHTML, social+
			`<meta name="twitter:image" content="//cdn.example.org/photo.png?private=1#fragment">`), nil
	})

	for range 2 {
		body := checkPreview(t, public, previewRequest(t, cardRoute), http.StatusOK).Body
		verifyCard(t, body)
	}

	checkPreview(t, public, previewRequest(t, route), http.StatusBadGateway)

	if pages != 1 || images != 1 {
		t.Fatalf("unexpected fetches: %d pages, %d images", pages, images)
	}
}

func verifyCard(t *testing.T, body *bytes.Buffer) {
	t.Helper()

	var card map[string]string

	err := json.Unmarshal(body.Bytes(), &card)
	if err != nil || card["site"] != "Strict" || card["title"] != "Engineering & design" ||
		card["description"] != "A different story" || strings.Contains(body.String(), "cdn.example") {
		t.Fatalf("invalid card: %v %v", card, err)
	}

	data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(card["thumbnail"], "data:image/jpeg;base64,"))
	if err != nil {
		t.Fatal(err)
	}

	config, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width > 480 || config.Width != 2*config.Height {
		t.Fatalf("bad thumbnail: %v %v", config, err)
	}
}

func TestUnsafeCardImages(t *testing.T) {
	t.Parallel()

	for _, src := range []string{
		"http://example.org/x", "https://a@cdn.example.org/x", "//127.0.0.1/x", "//test.local/x",
		"//example.org:8443/x", "data:image/png;base64,xx", "//localhost/x", "javascript:x",
	} {
		private := new(Feed)
		public := private.EnablePublic(netip.Addr{})
		project(t, private, link)

		public.previews.client.Transport = publisher(func(req *http.Request) (*http.Response, error) {
			checkPublisher(t, req)

			return response(http.StatusOK, pageHTML, `<meta property="og:image" content="`+src+
				`"><meta name="description" content="https://secret.example/?x=1">`+storyHTML), nil
		})

		body := checkPreview(t, public, previewRequest(t, cardRoute), http.StatusOK).Body.String()
		if strings.Contains(body, "secret") || strings.Contains(body, "thumbnail") || !strings.Contains(body, "actual news") {
			t.Errorf("unexpected fallback %s", body)
		}
	}
}

func TestBadThumbnailPreservesPreview(t *testing.T) {
	t.Parallel()

	for _, payload := range []string{"<svg/>", pngData(t, 10000, 50), pngData(t, 100, 50) + strings.Repeat("x", 2<<20)} {
		private := new(Feed)
		public := private.EnablePublic(netip.Addr{})
		project(t, private, link)

		var fetched bool

		public.previews.client.Transport = publisher(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://example.org/photo" {
				fetched = true

				checkPreview(t, public, previewRequest(t, route), http.StatusOK)

				return response(http.StatusOK, pngType, payload), nil
			}

			checkPublisher(t, req)

			return response(http.StatusOK, pageHTML, social+`<meta property="og:image" content="./photo">`+storyHTML), nil
		})

		body := checkPreview(t, public, previewRequest(t, cardRoute), http.StatusOK).Body.String()
		if !fetched || strings.Contains(body, "thumbnail") || !strings.Contains(body, "Strict") {
			t.Fatalf("unexpected card: %v", body)
		}
	}
}

func TestCardRechecksAfterImageFetch(t *testing.T) {
	t.Parallel()

	private := new(Feed)
	public := private.EnablePublic(netip.Addr{})
	project(t, private, link)

	public.previews.client.Transport = publisher(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == photoPath {
			project(t, private)

			return response(http.StatusOK, pngType, pngData(t, 40, 20)), nil
		}

		checkPublisher(t, req)

		return response(http.StatusOK, pageHTML, `<meta property="og:image" content="/photo">`+storyHTML), nil
	})

	checkPreview(t, public, previewRequest(t, cardRoute), http.StatusNotFound)
}

func TestCardRejectsImageRedirect(t *testing.T) {
	t.Parallel()

	private := new(Feed)
	public := private.EnablePublic(netip.Addr{})
	project(t, private, link)

	public.previews.client.Transport = publisher(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == photoPath {
			redirect := response(http.StatusFound, pngType, pngData(t, 60, 40))
			redirect.Header.Set("Location", "https://another.example.org/redirect")

			return redirect, nil
		}

		checkPublisher(t, req)

		return response(http.StatusOK, pageHTML, `<title>Public headline</title>
			<meta name="twitter:description" content="Teaser">
			<meta property="og:image" content="/photo">
			<meta itemprop="isAccessibleForFree" content="false">`+storyHTML), nil
	})

	body := checkPreview(t, public, previewRequest(t, cardRoute), http.StatusOK).Body.String()
	if body != `{"title":"Public headline","description":"Teaser"}` {
		t.Errorf("expected only public metadata, got %s", body)
	}

	checkPreview(t, public, previewRequest(t, route), http.StatusBadGateway)
}
