package acctbroker

import (
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/web"
)

func TestPageLoadsOnlyItsOwnFiles(t *testing.T) {
	h := (&Broker{}).Handler()
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}
	for path, contentType := range map[string]string{
		"/": "text/html", "/static/account.js": "text/javascript", "/static/lib.js": "text/javascript",
		"/static/account.css": "text/css", "/static/logo.svg": "image/svg+xml",
	} {
		w := get(path)
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), contentType) || w.Body.Len() == 0 {
			t.Errorf("%s: %d %s, %d bytes", path, w.Code, w.Header().Get("Content-Type"), w.Body.Len())
		}
		if w.Header().Get("Content-Security-Policy") != pagePolicy || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: headers %v", path, w.Header())
		}
	}
	for _, path := range []string{"/static/standin.mjs", "/static/fixtures.json", "/static/", "/index.html", "/static/../lib.js"} {
		if w := get(path); w.Code == http.StatusOK {
			t.Errorf("%s: served", path)
		}
	}
	index, err := web.AccountFiles.ReadFile("account/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range regexp.MustCompile(`(?:src|href|action)\s*=\s*"([^"#]*)`).FindAllStringSubmatch(string(index), -1) {
		if link[1] != "" && get(link[1]).Code != http.StatusOK {
			t.Errorf("index.html points at %q, which the broker does not serve", link[1])
		}
	}
	if regexp.MustCompile(`(?i)<style|\sstyle=|\son[a-z]+=|<script(?:[^>]*)>[^<]`).Match(index) {
		t.Error("index.html has inline script or style, which the policy blocks")
	}
	standin, err := os.ReadFile("../../web/account/standin.mjs")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(standin), pagePolicy) {
		t.Error("the stand-in serves the page under another policy than the broker")
	}
}
