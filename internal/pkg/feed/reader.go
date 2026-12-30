package feed

import (
	_ "embed"
	"net/http"
)

const scriptType = "text/javascript; charset=utf-8"

var (
	//go:embed reader/index.html
	readerHTML []byte
	//go:embed reader/reader.css
	readerCSS []byte
	//go:embed reader/reader.mjs
	readerJS []byte
	//go:embed reader/model.mjs
	modelJS []byte
	//go:embed reader/icon.svg
	readerIcon []byte

	//nolint:gochecknoglobals // immutable, precompute ETags once like the feed
	readerAssets = map[string]representation{
		"/":           cached(readerHTML, "text/html; charset=utf-8"),
		"/reader.css": cached(readerCSS, "text/css; charset=utf-8"),
		"/reader.mjs": cached(readerJS, scriptType),
		"/model.mjs":  cached(modelJS, scriptType),
		"/icon.svg":   cached(readerIcon, "image/svg+xml; charset=utf-8"),
	}
)

func writeReader(writer http.ResponseWriter, req *http.Request, asset representation) {
	headers := writer.Header()
	headers.Set("Cache-Control", "no-cache")
	headers.Set("Referrer-Policy", "no-referrer")
	headers.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; "+
		"connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	asset.write(writer, req)
}
