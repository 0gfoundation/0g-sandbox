package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/auth"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

func enterArgs(f *cliFixture, args ...string) []string {
	return append(args, "--api", f.brokerURL, "--key", f.keyHex, "--id", f.sandboxID)
}

func TestCLISaysWhenAnAnswerBreaksOff(t *testing.T) {
	f := newCLIFixtureAt(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)                                             //nolint:errcheck
		io.WriteString(w, `{"exitCode":0,"result":"the first half of the file`) //nolint:errcheck
		w.(http.Flusher).Flush()
		time.Sleep(100 * time.Millisecond)
		panic(http.ErrAbortHandler)
	})
	for _, args := range [][]string{{"toolbox", "--action", "files/download?path=/a"}, {"exec", "--cmd", "make"}} {
		out, err := runCLI(t, f, enterArgs(f, args...)...)
		if err == nil || !strings.Contains(out, "the answer broke off") {
			t.Errorf("%s: exit %v, says %q", args[0], err, out)
		}
	}
}

func TestCLISignsThePathItSends(t *testing.T) {
	var asked atomic.Value
	f := newCLIFixtureAt(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Store(r.RequestURI)
		io.WriteString(w, `{"ok":true}`) //nolint:errcheck
	})
	gin.SetMode(gin.TestMode)
	wallet := gin.New()
	wallet.Any("/api/toolbox/:id/*rest", auth.Middleware(redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})),
		func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	direct := httptest.NewServer(wallet)
	defer direct.Close()
	for _, action := range []string{"process/session/my session", "process/session/s1", "files?path=/a b", "files/find?path=/x&pattern=a%26b", "files?path=/a#b", "process/session/a#b"} {
		for name, api := range map[string]string{"the broker": f.brokerURL, "a provider's wallet route": direct.URL} {
			args := []string{"toolbox", "--action", action, "--api", api, "--key", f.keyHex, "--id", f.sandboxID}
			if out, err := runCLI(t, f, args...); err != nil {
				t.Errorf("%q at %s: %v %s", action, name, err, out)
			}
		}
		if want := "/api/toolbox/" + f.sandboxID + "/toolbox/" + strings.NewReplacer(" ", "%20", "#", "%23").Replace(action); asked.Load() != want {
			t.Errorf("the provider was asked for %q, want %q", asked.Load(), want)
		}
	}
}

func TestCLIPrintsAFileAsItIs(t *testing.T) {
	for _, tc := range []struct{ kind, sent, prints string }{
		{"application/octet-stream", "hello\n", "hello\n"},
		{"application/octet-stream", `{"a":1}`, `{"a":1}`},
		{"application/json", `{"a":1}`, "{\n  \"a\": 1\n}\n"},
		{"application/json; charset=utf-8", "no json", "no json"},
	} {
		f := newCLIFixtureAt(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", tc.kind)
			io.WriteString(w, tc.sent) //nolint:errcheck
		})
		out, err := runCLI(t, f, enterArgs(f, "toolbox", "--action", "files/download?path=/a")...)
		if err != nil || out != tc.prints {
			t.Errorf("%s %q: %v, prints %q", tc.kind, tc.sent, err, out)
		}
	}
}

func TestSSHCommandForThisServer(t *testing.T) {
	for _, tc := range []struct{ says, api, prints string }{
		{"ssh -p 2222 tok@localhost", "https://provider.example:8443", "ssh -p 2222 tok@provider.example"},
		{"ssh -p 2222 tok@localhost", "https://[2606:4700::1111]:8443", "ssh -p 2222 tok@2606:4700::1111"},
		{"ssh tok@localhost", "http://127.0.0.1:8080", "ssh tok@127.0.0.1"},
		{"ssh -p 2222 localhost-7f@ssh.localhost.example", "https://provider.example", "ssh -p 2222 localhost-7f@ssh.localhost.example"},
	} {
		if got := sshCommandAt(tc.says, tc.api); got != tc.prints {
			t.Errorf("%q at %s: %q", tc.says, tc.api, got)
		}
	}
}
