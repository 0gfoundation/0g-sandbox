package acctbroker

import (
	"net/http"

	"github.com/0gfoundation/0g-sandbox/web"
)

// pagePolicy keeps everything but the broker's own files out of the page:
// provider names and notes are written by strangers.
const pagePolicy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

func servePage(mux *http.ServeMux) {
	serve := func(pattern, contentType string, body []byte) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("Content-Type", contentType)
			h.Set("Content-Security-Policy", pagePolicy)
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("Referrer-Policy", "no-referrer")
			h.Set("Cache-Control", "no-cache")
			w.Write(body)
		})
	}
	for _, f := range []struct{ pattern, file, contentType string }{
		{"GET /{$}", "index.html", "text/html; charset=utf-8"},
		{"GET /static/account.js", "account.js", "text/javascript; charset=utf-8"},
		{"GET /static/lib.js", "lib.js", "text/javascript; charset=utf-8"},
		{"GET /static/account.css", "account.css", "text/css; charset=utf-8"},
	} {
		body, err := web.AccountFiles.ReadFile("account/" + f.file)
		if err != nil {
			panic(err)
		}
		serve(f.pattern, f.contentType, body)
	}
	serve("GET /static/logo.svg", "image/svg+xml", web.LogoSVG)
}
