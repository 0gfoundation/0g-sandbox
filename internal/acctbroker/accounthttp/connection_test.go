package accounthttp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

// forgetful passes connections on to addr. After forget every connection it has stays open and passes nothing any more, as
// behind a gateway that lost its table; new ones work.
type forgetful struct {
	net.Listener
	mu      sync.Mutex
	forgets []*atomic.Bool
}

func newForgetful(t *testing.T, addr string) *forgetful {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &forgetful{Listener: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", addr)
			if err != nil {
				in.Close()
				continue
			}
			forgotten := &atomic.Bool{}
			f.mu.Lock()
			f.forgets = append(f.forgets, forgotten)
			f.mu.Unlock()
			pass := func(to, from net.Conn) {
				buf := make([]byte, 32<<10)
				for {
					n, err := from.Read(buf)
					if err != nil {
						return
					}
					if forgotten.Load() {
						continue
					}
					if _, err := to.Write(buf[:n]); err != nil {
						return
					}
				}
			}
			go pass(in, out)
			go pass(out, in)
		}
	}()
	return f
}

func (f *forgetful) forget() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.forgets {
		b.Store(true)
	}
	return len(f.forgets)
}

func TestAConnectionThatDiedSilentlyIsGivenUp(t *testing.T) {
	oldAfter, oldLimit := pingAfter, pingLimit
	pingAfter, pingLimit = 300*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { pingAfter, pingLimit = oldAfter, oldLimit })
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("a call came over %s", r.Proto)
		}
		w.Write([]byte(`{}`))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	gate := newForgetful(t, srv.Listener.Addr().String())
	c := newTestClient(t, "https://"+gate.Addr().String(), testKey(t))
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	c.http.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool, ServerName: "example.com"}
	ask := func(limit time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		var out struct{}
		return c.call(ctx, http.MethodGet, "/v1/x", nil, nil, &out)
	}
	if err := ask(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if n := gate.forget(); n != 1 {
		t.Fatalf("%d connections stood before, want one", n)
	}
	start := time.Now()
	for ask(250*time.Millisecond) != nil {
		if time.Since(start) > 10*time.Second {
			t.Fatal("no call got through on a new connection while the old one stood silent")
		}
	}
}

func TestACutOffAnswerIsNoAnswer(t *testing.T) {
	key := testKey(t)
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Length", "1000")
		w.Write([]byte(`{"events":[`))
	})
	c := newTestClient(t, srv.URL, key)
	_, _, err := c.Feed(context.Background(), "")
	if !errors.Is(err, errNoAnswer) || errors.Is(err, ErrMalformedAnswer) {
		t.Fatalf("half an answer came back as %v", err)
	}
}

func TestAnErrorSaysWhyNobodyAnswered(t *testing.T) {
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := closed.Addr().String()
	closed.Close()
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(untrusted.Close)
	for _, tc := range []struct{ name, url, want string }{
		{"refused", "https://" + refused, "the connection was refused"},
		{"a certificate nobody trusts", untrusted.URL, "its certificate is not trusted"},
		{"no such name", "https://account.invalid", "its name is not known"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := newTestClient(t, tc.url, testKey(t)).ReclaimCheck(ctx, "a")
			if !errors.Is(err, errNoAnswer) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("the error is %v, want %q", err, tc.want)
			}
			for _, address := range []string{"127.0.0.1", "account.invalid", "https"} {
				if strings.Contains(err.Error(), address) {
					t.Fatalf("the error names the service's address: %v", err)
				}
			}
		})
	}
}

func TestAVerdictNobodyKnowsStopsNothing(t *testing.T) {
	key := testKey(t)
	const triple = `"account_id":"a","principal_id":"p","key_id":"k"`
	c := newTestClient(t, newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/v1/verdicts":
			w.Write([]byte(`{"verdicts":[{` + triple + `,"verdict":"pause"}],"cursor":7}`))
		case "/v1/usage":
			w.Write([]byte(`{"outcomes":[{"event_id":"e","outcome":"applied"}],"cursor":7,"verdicts":[
				{` + triple + `,"error":"not_found"},{` + triple + `,"verdict":"pause"},{` + triple + `,"verdict":"serve","payer_id":"a"}]}`))
		default:
			w.Write([]byte(`{"key":{"id":"k"},"principal":{"id":"p"},"account":{"id":"a"},"cursor":7,"verdict":{` + triple + `,"verdict":""}}`))
		}
	}).URL, key)
	if v, err := c.Verdict(context.Background(), "a", "p", "k"); !errors.Is(err, ErrMalformedAnswer) {
		t.Errorf("a verdict of an unknown word came back as %+v, %v", v, err)
	}
	if k, err := c.LookupKey(context.Background(), "0x00000000000000000000000000000000000000aa"); !errors.Is(err, ErrMalformedAnswer) {
		t.Errorf("a lookup with an empty verdict came back as %+v, %v", k, err)
	}
	outcomes, verdicts, err := c.ReportUsage(context.Background(), []acctbroker.UsageItemReport{{EventID: "e"}})
	if err != nil || len(outcomes) != 1 {
		t.Fatalf("the report came back with %v, %v", outcomes, err)
	}
	if len(verdicts) != 1 || !verdicts[0].Serve {
		t.Errorf("the report brought the verdicts %+v, want the one that is known", verdicts)
	}
}
