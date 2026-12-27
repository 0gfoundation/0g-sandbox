package accounthttp

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCheckURLAcceptsAndRefuses(t *testing.T) {
	ok := []string{"https://account.example", "https://account.example:8443", "https://account.example/",
		"http://127.0.0.1:9090"}
	for _, raw := range ok {
		if err := CheckURL(raw, true); err != nil {
			t.Errorf("CheckURL(%q, true) = %v, want nil", raw, err)
		}
	}
	if err := CheckURL("https://account.example", false); err != nil {
		t.Errorf("CheckURL of an https URL without AllowHTTP: %v", err)
	}
	bad := map[string]bool{
		"https://account.example/v1":      true,
		"https://account.example?x=1":     true,
		"https://account.example#f":       true,
		"https://user:pw@account.example": true,
		"account.example":                 true,
		"ftp://account.example":           true,
		"":                                true,
	}
	for raw := range bad {
		if err := CheckURL(raw, true); err == nil {
			t.Errorf("CheckURL(%q, true) accepted it", raw)
		}
	}
	if err := CheckURL("http://127.0.0.1:9090", false); err == nil {
		t.Error("CheckURL accepted http without AllowHTTP")
	}
}

func TestCheckURLErrorNeverNamesTheURL(t *testing.T) {
	secret := "https://hunter:swordfish@account.example:8443/root"
	for _, raw := range []string{secret, "https://account.example:8443/path?x=1"} {
		err := CheckURL(raw, false)
		if err == nil {
			t.Fatalf("CheckURL(%q) accepted it", raw)
		}
		if strings.Contains(err.Error(), "hunter") || strings.Contains(err.Error(), "account.example") ||
			strings.Contains(err.Error(), "8443") {
			t.Fatalf("CheckURL's error names the URL: %v", err)
		}
	}
}

func newTestClient(t *testing.T, raw string, key *ecdsa.PrivateKey) *Client {
	t.Helper()
	c, err := New(Config{URL: raw, AllowHTTP: strings.HasPrefix(raw, "http://"), Key: key,
		AppID: "sandbox-1", Now: func() time.Time { return time.Unix(1800000000, 0).UTC() }})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNewDropsATrailingSlashAndKeepsSchemeAndHost(t *testing.T) {
	c := newTestClient(t, "https://account.example:8443/", testKey(t))
	if c.host != "account.example:8443" || c.scheme != "https" {
		t.Fatalf("client built for %s://%s", c.scheme, c.host)
	}
	c2 := newTestClient(t, "https://account.example", testKey(t))
	if c2.host != "account.example" {
		t.Fatalf("client built for host %q", c2.host)
	}
}

func TestNewRefusesWhatCheckURLRefuses(t *testing.T) {
	if _, err := New(Config{URL: "https://account.example/path", Key: testKey(t)}); err == nil {
		t.Fatal("New accepted a URL with a path")
	}
	if _, err := New(Config{URL: "http://account.example", Key: testKey(t)}); err == nil {
		t.Fatal("New accepted http without AllowHTTP")
	}
	if _, err := New(Config{URL: "https://account.example"}); err == nil {
		t.Fatal("New accepted a config without a key")
	}
}

func TestClientTransportIsKeptAndUnproxied(t *testing.T) {
	c := newTestClient(t, "https://account.example", testKey(t))
	tr, ok := c.http.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("the client does not carry its own transport: %T", c.http.Transport)
	}
	if tr.Proxy != nil {
		t.Fatal("the client's transport takes a proxy from the environment")
	}
	if tr.MaxIdleConnsPerHost < 16 {
		t.Fatalf("the transport keeps %d idle connections per host, want at least 16", tr.MaxIdleConnsPerHost)
	}
	if !tr.ForceAttemptHTTP2 {
		t.Fatal("the transport does not allow HTTP/2")
	}
	if c.http.CheckRedirect == nil {
		t.Fatal("the client follows redirects")
	}
}

func TestCallIgnoresTheEnvironmentProxy(t *testing.T) {
	key := testKey(t)
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Write([]byte(`{}`))
	})
	t.Setenv("HTTPS_PROXY", "http://192.0.2.1:1")
	t.Setenv("HTTP_PROXY", "http://192.0.2.1:1")
	t.Setenv("http_proxy", "http://192.0.2.1:1")
	c := newTestClient(t, srv.URL, key)
	var out struct{}
	if err := c.call(context.Background(), http.MethodPost, "/v1/anything", nil, map[string]string{}, &out); err != nil {
		t.Fatalf("a call through a set proxy failed: %v", err)
	}
}

func TestCallSignsAtTheConfiguredNow(t *testing.T) {
	key := testKey(t)
	var stamp string
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		stamp = r.Header.Get(timestampHeader)
		w.Write([]byte(`{}`))
	})
	c := newTestClient(t, srv.URL, key)
	var out struct{}
	if err := c.call(context.Background(), http.MethodGet, "/v1/anything", nil, nil, &out); err != nil {
		t.Fatal(err)
	}
	if stamp != "1800000000" {
		t.Fatalf("the call carried the timestamp %q, want the configured Now's", stamp)
	}
}

func TestARedirectIsAnErrorAndTheOtherServerSeesNothing(t *testing.T) {
	key := testKey(t)
	var otherSeen int
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherSeen++
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(other.Close)
	first := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Location", other.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	c := newTestClient(t, first.URL, key)
	var out struct{}
	err := c.call(context.Background(), http.MethodGet, "/v1/anything", nil, nil, &out)
	if err == nil {
		t.Fatal("a redirect was followed")
	}
	if otherSeen != 0 {
		t.Fatalf("the redirected-to server saw %d requests", otherSeen)
	}
	var se *statusError
	if !errors.As(err, &se) || se.Status != http.StatusTemporaryRedirect {
		t.Fatalf("the redirect came back as %v", err)
	}
	if strings.Contains(err.Error(), other.URL) || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("the redirect's error names where it pointed: %v", err)
	}
}

func TestFailureTextsCarryNoAddressOrSignature(t *testing.T) {
	cases := []struct {
		name   string
		server func(t *testing.T) *httptest.Server
	}{{
		name: "refused connection",
		server: func(t *testing.T) *httptest.Server {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
			srv.Close()
			return srv
		},
	}, {
		name: "tls",
		server: func(t *testing.T) *httptest.Server {
			return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(`{}`))
			}))
		},
	}, {
		name: "time-out",
		server: func(t *testing.T) *httptest.Server {
			return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
			}))
		},
	}, {
		name: "a 500",
		server: func(t *testing.T) *httptest.Server {
			return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(500)
				w.Write([]byte("upstream exploded at https://account.internal:9000"))
			}))
		},
	}, {
		name: "html with 200",
		server: func(t *testing.T) *httptest.Server {
			return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte("<html><body>maintenance at 10.1.2.3:8080</body></html>"))
			}))
		},
	}, {
		name: "a cut-off body",
		server: func(t *testing.T) *httptest.Server {
			return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, rw, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Errorf("hijack: %v", err)
					return
				}
				rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n" +
					"Content-Type: application/json\r\n\r\n{\"answer\":")
				rw.Flush()
				conn.Close()
			}))
		},
	}, {
		name: "json of another shape",
		server: func(t *testing.T) *httptest.Server {
			return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(`{"items":[]}`))
			}))
		},
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := tc.server(t)
			t.Cleanup(srv.Close)
			c := newTestClient(t, srv.URL, testKey(t))
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			var out []map[string]any
			err := c.call(ctx, http.MethodGet, "/v1/anything", nil, nil, &out)
			if err == nil {
				t.Fatalf("the call passed")
			}
			if strings.Contains(err.Error(), srv.URL) || strings.Contains(err.Error(), "127.0.0.1") {
				t.Fatalf("the error names the service's address: %v", err)
			}
			if _, port, _ := net.SplitHostPort(srv.Listener.Addr().String()); port != "" &&
				strings.Contains(err.Error(), port) {
				t.Fatalf("the error names the service's port %s: %v", port, err)
			}
			if strings.Contains(err.Error(), "0x60") || strings.Contains(err.Error(), "signature") {
				t.Fatalf("the error names a signature: %v", err)
			}
		})
	}
}

func TestAnAnswerOverTheBoundIsMalformed(t *testing.T) {
	key := testKey(t)
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Write([]byte("[]" + strings.Repeat(" ", 30)))
	})
	c := newTestClient(t, srv.URL, key)
	c.maxAnswer = 16
	var out []map[string]any
	err := c.call(context.Background(), http.MethodGet, "/v1/anything", nil, nil, &out)
	if !errors.Is(err, ErrMalformedAnswer) {
		t.Fatalf("an over-bound answer came back as %v", err)
	}
}
