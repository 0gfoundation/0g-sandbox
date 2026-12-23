package acctbroker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// rawProvider answers a call about a sandbox with the bytes a test writes; its
// connections stay open until the test ends.
type rawProvider struct {
	ln    net.Listener
	asked atomic.Int64
	open  atomic.Int64
	mu    sync.Mutex
	conns []net.Conn
}

func newRawProvider(t *testing.T, answer func(net.Conn, *http.Request)) *rawProvider {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &rawProvider{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			p.conns = append(p.conns, c)
			p.mu.Unlock()
			go func() {
				in, called := bufio.NewReader(c), false
				for {
					r, err := http.ReadRequest(in)
					if err != nil {
						return
					}
					io.Copy(io.Discard, r.Body) //nolint:errcheck
					if !aboutASandbox(r) {
						io.WriteString(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n") //nolint:errcheck
						continue
					}
					p.asked.Add(1)
					if !called {
						called = true
						p.open.Add(1)
						defer p.open.Add(-1)
					}
					answer(c, r)
				}
			}()
		}
	}()
	return p
}

func aboutASandbox(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, "/api/toolbox/") || strings.HasPrefix(r.URL.Path, "/api/sandbox")
}

func toolboxOnly(answer http.HandlerFunc) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/toolbox/", answer)
	return mux
}

func (p *rawProvider) stop() {
	p.ln.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.Close()
	}
}

func (p *rawProvider) url() string { return "http://" + p.ln.Addr().String() }

func says(text string) func(net.Conn, *http.Request) {
	return func(c net.Conn, _ *http.Request) { io.WriteString(c, text) } //nolint:errcheck
}

// brokerFor is a broker whose account has the open sandbox sbx-own at a provider
// at this address. setup changes the server before it starts.
func brokerFor(t *testing.T, providerURL string, setup func(*httptest.Server)) (*userFixture, *httptest.Server) {
	t.Helper()
	f := newUserFixture(t)
	f.srv1.URL = providerURL
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	seedOpenOrder(t, f, "prov-1", "acc-1", "pr-1", f.addr, "sbx-own")
	srv := httptest.NewUnstartedServer(f.br.Handler())
	if setup != nil {
		setup(srv)
	}
	if srv.EnableHTTP2 {
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	return f, srv
}

func overHTTP2(srv *httptest.Server) { srv.EnableHTTP2 = true }

func (f *userFixture) placesTaken() int {
	f.br.enterMu.Lock()
	defer f.br.enterMu.Unlock()
	return f.br.enterTotal
}

func (f *userFixture) placesAreFreeWithin(t *testing.T, limit time.Duration) {
	t.Helper()
	for end := time.Now().Add(limit); f.placesTaken() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d places are still taken after %s", f.placesTaken(), limit)
		}
	}
}

const toolboxPath = "/api/toolbox/sbx-own/toolbox/process/execute"

// A 101 hands the raw connection over, and then neither the span of a call nor
// the user's leaving ends it.
func TestAProviderThatSwitchesProtocolsHoldsNothing(t *testing.T) {
	setLimit(t, &otherCallLimit, 300*time.Millisecond)
	setLimit(t, &listCallLimit, 300*time.Millisecond)
	setLimit(t, &enterStreamSpan, 300*time.Millisecond)
	p := newRawProvider(t, says("HTTP/1.1 101 Switching Protocols\r\nUpgrade: x\r\nConnection: Upgrade\r\n\r\n"))
	f, srv := brokerFor(t, p.url(), nil)
	t.Cleanup(p.stop)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	for _, ask := range []struct {
		method, path string
		want         int
	}{
		{http.MethodPost, toolboxPath, http.StatusBadGateway},
		{http.MethodPost, "/api/sandbox/sbx-own/ssh-access", http.StatusBadGateway},
		{http.MethodPost, "/api/sandbox/sbx-own/stop", http.StatusBadGateway},
		{http.MethodGet, "/api/sandbox", http.StatusOK},
	} {
		resp, err := client.Do(liveSignedRequest(t, f, ask.method, srv.URL, ask.path, nil, f.key))
		if err != nil {
			t.Fatalf("%s %s: %v", ask.method, ask.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != ask.want {
			t.Errorf("%s %s: %d %s", ask.method, ask.path, resp.StatusCode, body)
		}
	}
	f.placesAreFreeWithin(t, time.Second)
	for end := time.Now().Add(2 * time.Second); p.open.Load() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d connections to the provider are still open", p.open.Load())
		}
	}
}

// endless answers a toolbox call with bytes until nobody takes them.
func endless(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body) //nolint:errcheck
	piece := make([]byte, 64<<10)
	for {
		if _, err := w.Write(piece); err != nil {
			return
		}
	}
}

// smallWindow asks over its own connection, so that the test decides when it reads.
func smallWindow(t *testing.T, srv *httptest.Server, req *http.Request) net.Conn {
	t.Helper()
	d := net.Dialer{Control: func(_, _ string, rc syscall.RawConn) error {
		return rc.Control(func(fd uintptr) {
			syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096) //nolint:errcheck
		})
	}}
	c, err := d.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := req.Write(c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAUserWhoStopsReadingLosesThePlace(t *testing.T) {
	setLimit(t, &enterStallLimit, 300*time.Millisecond)
	prov := httptest.NewServer(toolboxOnly(endless))
	t.Cleanup(prov.Close)
	t.Run("HTTP/1.1", func(t *testing.T) {
		f, srv := brokerFor(t, prov.URL, nil)
		for i := 0; i < enterAccountPlaceLimit; i++ {
			smallWindow(t, srv, liveSignedRequest(t, f, http.MethodPost, srv.URL, toolboxPath, []byte(`{}`), f.key))
		}
		time.Sleep(100 * time.Millisecond)
		f.placesAreFreeWithin(t, 10*time.Second)
	})
	t.Run("HTTP/2", func(t *testing.T) {
		f, srv := brokerFor(t, prov.URL, overHTTP2)
		for i := 0; i < enterAccountPlaceLimit; i++ {
			resp, err := srv.Client().Do(liveSignedRequest(t, f, http.MethodPost, srv.URL, toolboxPath, []byte(`{}`), f.key))
			if err != nil || resp.ProtoMajor != 2 {
				t.Fatalf("%v %v", resp, err)
			}
		}
		f.placesAreFreeWithin(t, 10*time.Second)
	})
	// A window that never fills: only the connection stands still, not the stream.
	t.Run("HTTP/2, the whole connection", func(t *testing.T) {
		f, srv := brokerFor(t, prov.URL, func(s *httptest.Server) {
			s.EnableHTTP2, s.Config.HTTP2 = true, &http.HTTP2Config{WriteByteTimeout: 300 * time.Millisecond}
		})
		tr := srv.Client().Transport.(*http.Transport).Clone()
		tr.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerConnection: 1 << 30, MaxReceiveBufferPerStream: 1 << 30}
		held := &heldConn{open: make(chan struct{})}
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			held.Conn = c
			return held, err
		}
		resp, err := (&http.Client{Transport: tr}).Do(liveSignedRequest(t, f, http.MethodPost, srv.URL, toolboxPath, []byte(`{}`), f.key))
		if err != nil || resp.ProtoMajor != 2 {
			t.Fatalf("%v %v", resp, err)
		}
		held.stopped.Store(true)
		t.Cleanup(func() { held.Close(); close(held.open) })
		time.Sleep(100 * time.Millisecond)
		f.placesAreFreeWithin(t, 10*time.Second)
	})
}

// heldConn reads nothing more once it is stopped.
type heldConn struct {
	net.Conn
	stopped atomic.Bool
	open    chan struct{}
}

func (h *heldConn) Read(b []byte) (int, error) {
	if h.stopped.Load() {
		<-h.open
	}
	return h.Conn.Read(b)
}

// Slow is allowed, on both sides and in both directions, longer than the
// server's own limits: only standing still is not.
func TestSlowTransfersArriveWhole(t *testing.T) {
	setLimit(t, &enterStallLimit, 700*time.Millisecond)
	up := []byte(strings.Repeat("u", 1<<20))
	for _, tc := range []struct {
		name string
		h2   bool
		body []byte
	}{{"HTTP/1.1, no body", false, nil}, {"HTTP/1.1, 1 MiB", false, up}, {"HTTP/2, no body", true, nil}, {"HTTP/2, 1 MiB", true, up}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := make(chan int, 1)
			prov := httptest.NewServer(toolboxOnly(func(w http.ResponseWriter, r *http.Request) {
				n, _ := io.Copy(io.Discard, r.Body)
				got <- int(n)
				time.Sleep(1500 * time.Millisecond) // a command that says nothing for a while
				for i := 0; i < 5; i++ {
					fmt.Fprintf(w, "line %d\n", i)
					w.(http.Flusher).Flush()
					time.Sleep(300 * time.Millisecond)
				}
			}))
			t.Cleanup(prov.Close)
			f, srv := brokerFor(t, prov.URL, func(s *httptest.Server) {
				s.Config.ReadTimeout, s.Config.WriteTimeout, s.EnableHTTP2 = time.Second, time.Second, tc.h2
			})
			from, to := io.Pipe()
			go func() {
				for i := 0; i < len(tc.body); i += 64 << 10 {
					if _, err := to.Write(tc.body[i : i+64<<10]); err != nil {
						return
					}
					time.Sleep(100 * time.Millisecond)
				}
				to.Close()
			}()
			req := liveSignedRequest(t, f, http.MethodPost, srv.URL, toolboxPath, tc.body, f.key)
			if tc.body != nil {
				req.Body, req.ContentLength = from, int64(len(tc.body))
			}
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			answer, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusOK || strings.Count(string(answer), "\n") != 5 {
				t.Fatalf("%d %q %v", resp.StatusCode, answer, err)
			}
			if n := <-got; n != len(tc.body) {
				t.Errorf("%d of %d bytes arrived", n, len(tc.body))
			}
		})
	}
}

// Whoever follows a log has taken all there is. That the sandbox says nothing
// more for longer than enterStallLimit is no reason to hang up on them.
func TestAQuietSandboxCostsTheUserNothing(t *testing.T) {
	setLimit(t, &enterStallLimit, 300*time.Millisecond)
	for _, tc := range []struct{ name, first, last string }{
		{"after the head", "", "done\n"}, {"after a line", "compiling\n", "done\n"}, {"after the last line", "compiling\n", ""},
	} {
		for _, h2 := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, HTTP/2 %v", tc.name, h2), func(t *testing.T) {
				t.Parallel()
				prov := httptest.NewServer(toolboxOnly(func(w http.ResponseWriter, r *http.Request) {
					io.Copy(io.Discard, r.Body) //nolint:errcheck
					io.WriteString(w, tc.first) //nolint:errcheck
					w.(http.Flusher).Flush()
					time.Sleep(900 * time.Millisecond)
					io.WriteString(w, tc.last) //nolint:errcheck
				}))
				t.Cleanup(prov.Close)
				f, srv := brokerFor(t, prov.URL, func(s *httptest.Server) { s.EnableHTTP2 = h2 })
				resp, err := srv.Client().Do(liveSignedRequest(t, f, http.MethodPost, srv.URL, toolboxPath, []byte(`{}`), f.key))
				if err != nil {
					t.Fatal(err)
				}
				answer, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || string(answer) != tc.first+tc.last {
					t.Fatalf("%s %d %q %v", resp.Proto, resp.StatusCode, answer, err)
				}
			})
		}
	}
}

// deadlines notes the time limits that the server is given for the user's side.
type deadlines struct {
	*httptest.ResponseRecorder
	write []time.Duration
}

func (d *deadlines) SetReadDeadline(time.Time) error { return nil }

func (d *deadlines) SetWriteDeadline(at time.Time) error {
	d.write = append(d.write, time.Until(at))
	return nil
}

// The server itself writes the end of an answer, after the last piece.
func TestTheEndOfAnAnswerHasTheUsersLimit(t *testing.T) {
	prov := httptest.NewServer(toolboxOnly(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })) //nolint:errcheck
	t.Cleanup(prov.Close)
	f, srv := brokerFor(t, prov.URL, nil)
	rec := &deadlines{ResponseRecorder: httptest.NewRecorder()}
	req := liveSignedRequest(t, f, http.MethodPost, srv.URL, toolboxPath, []byte(`{}`), f.key)
	req.RequestURI = req.URL.RequestURI()
	f.br.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "ok" || len(rec.write) < 3 {
		t.Fatalf("%d %q, limits %v", rec.Code, rec.Body, rec.write)
	}
	if last := rec.write[len(rec.write)-1]; last > enterStallLimit {
		t.Errorf("the end of the answer may take %s", last)
	}
	if between := rec.write[len(rec.write)-2]; between <= enterStallLimit {
		t.Errorf("the user is cut off after %s although nothing lies there", between)
	}
}

// An upload that stands still is given up after enterStallLimit, one that only
// trickles after enterStreamSpan.
func TestAnUploadThatDoesNotArriveIsGivenUp(t *testing.T) {
	setLimit(t, &enterStallLimit, 300*time.Millisecond)
	setLimit(t, &enterStreamSpan, 800*time.Millisecond)
	for name, pause := range map[string]time.Duration{"stands still": 4 * time.Second, "trickles": 50 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newRawProvider(t, says("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}"))
			f, srv := brokerFor(t, p.url(), nil)
			t.Cleanup(p.stop)
			body := []byte(strings.Repeat("u", 100))
			req := liveSignedRequest(t, f, http.MethodPost, srv.URL, toolboxPath, body, f.key)
			req.Body = io.NopCloser(&slowReader{left: len(body), pause: pause})
			resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			answer, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusRequestTimeout || enterCode(t, answer) != "too_slow" {
				t.Errorf("%d %s", resp.StatusCode, answer)
			}
			f.placesAreFreeWithin(t, time.Second)
			if p.asked.Load() != 0 {
				t.Error("half a body reached the provider")
			}
		})
	}
}

// slowReader gives one byte at a time, a pause between them.
type slowReader struct {
	left  int
	pause time.Duration
}

func (s *slowReader) Read(b []byte) (int, error) {
	if s.left == 0 {
		return 0, io.EOF
	}
	time.Sleep(s.pause)
	s.left--
	b[0] = 'u'
	return 1, nil
}

func TestAnAnswersHeadHasALimit(t *testing.T) {
	var head strings.Builder
	head.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n")
	for i := 0; head.Len() < 1<<20; i++ {
		fmt.Fprintf(&head, "x-%d: y\r\n", i)
	}
	p := newRawProvider(t, says(head.String()+"\r\n{}"))
	f, srv := brokerFor(t, p.url(), nil)
	t.Cleanup(p.stop)
	resp, err := srv.Client().Do(liveSignedRequest(t, f, http.MethodPost, srv.URL, toolboxPath, []byte(`{}`), f.key))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("the gateway takes a head of 1 MiB: %d %s", resp.StatusCode, body)
	}
	tr, err := pinnedTransport([]string{strings.Repeat("ab", 32)})
	if err != nil {
		t.Fatal(err)
	}
	infos, err := (&HTTPInfoClient{}).clientFor(p.url(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]int64{"pinned": tr.MaxResponseHeaderBytes, "infos": infos.Transport.(*http.Transport).MaxResponseHeaderBytes} {
		if got <= 0 || got > 64<<10 {
			t.Errorf("%s: a head of %d bytes is taken", name, got)
		}
	}
}

func TestAStatusThatIsNoneIsNoAnswer(t *testing.T) {
	for _, status := range []string{"099", "000", "101", "600", "999"} {
		p := newRawProvider(t, says("HTTP/1.1 "+status+" x\r\nContent-Length: 0\r\n\r\n"))
		var seen bytes.Buffer
		f, srv := brokerFor(t, p.url(), func(s *httptest.Server) { s.Config.ErrorLog = log.New(&seen, "", 0) })
		resp, err := srv.Client().Do(liveSignedRequest(t, f, http.MethodPost, srv.URL, toolboxPath, []byte(`{}`), f.key))
		if err != nil {
			t.Errorf("%s: %v", status, err)
		} else {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadGateway || enterCode(t, body) != "provider_unreachable" {
				t.Errorf("%s: %d %s", status, resp.StatusCode, body)
			}
		}
		if seen.Len() > 0 {
			t.Errorf("%s: the server's log has %.200q", status, seen.String())
		}
		p.stop()
	}
}

func TestAProviderWritesNothingIntoTheLog(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	p := newRawProvider(t, func(c net.Conn, _ *http.Request) {
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}") //nolint:errcheck
		time.Sleep(50 * time.Millisecond)
		io.WriteString(c, "a file of the user, or any text at all") //nolint:errcheck
	})
	f, srv := brokerFor(t, p.url(), nil)
	t.Cleanup(p.stop)
	resp, err := srv.Client().Do(liveSignedRequest(t, f, http.MethodPost, srv.URL, toolboxPath, []byte(`{}`), f.key))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	time.Sleep(200 * time.Millisecond)
	if strings.Contains(out.String(), "a file of the user") {
		t.Errorf("%q", out.String())
	}
}

// Without chunks an answer that breaks off ends like a whole one.
func TestTheToolboxNeedsHTTP11(t *testing.T) {
	p := newRawProvider(t, says("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}"))
	f, srv := brokerFor(t, p.url(), nil)
	t.Cleanup(p.stop)
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "POST %s HTTP/1.0\r\nHost: b\r\nContent-Length: 2\r\n", toolboxPath)
	liveSignedRequest(t, f, http.MethodPost, srv.URL, toolboxPath, []byte(`{}`), f.key).Header.Write(c) //nolint:errcheck
	io.WriteString(c, "\r\n{}")                                                                         //nolint:errcheck
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusHTTPVersionNotSupported || p.asked.Load() != 0 {
		t.Errorf("%s, the provider was asked %d times", resp.Status, p.asked.Load())
	}
}

// The provider refuses these paths (its PathTraversalGuard); so does the broker,
// whatever stands behind it.
func TestPathsThatHideWhereTheyGoEndAtTheBroker(t *testing.T) {
	f := enterTestFixture(t)
	base := "/api/toolbox/" + enterSandboxAt(t, f, "prov-1")
	srv, _ := enterLive(t, f)
	for target, passes := range map[string]bool{
		base + "/x%2f..%2fy":                             false,
		base + "/..%2f..%2fsandbox%2fother%2fssh-access": false,
		base + "/%25252e%25252e/y":                       false,
		base + "/..%5c..%5csandbox":                      false,
		base + "/a\\b":                                   false,
		base + "/a//b":                                   false,
		base + "/../y":                                   false,
		base + "/%2E%2e/y":                               false,
		base + "/a.b/..c/d..e":                           true,
		base + "/my%20file?path=../../etc%2fpasswd":      true,
		"CONNECT " + base + "/x/../y":                    false, // the router cleans no path of a CONNECT
		"CONNECT " + base + "//y":                        false,
	} {
		method, path := http.MethodPost, target
		if after, ok := strings.CutPrefix(target, "CONNECT "); ok {
			method, path = http.MethodConnect, after
		}
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		before := f.prov1.enterSeen.Load()
		fmt.Fprintf(c, "%s %s HTTP/1.1\r\nHost: b\r\nContent-Length: 2\r\nConnection: close\r\n", method, path)
		hdr := http.Header{}
		asSeen, err := url.ParseRequestURI(path)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range f.signUserReq(t, method, asSeen.RequestURI(), []byte("{}"), f.key) {
			hdr.Set(k, v)
		}
		hdr.Write(c)                //nolint:errcheck
		io.WriteString(c, "\r\n{}") //nolint:errcheck
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		c.Close()
		if reached := f.prov1.enterSeen.Load() > before; reached != passes || (!passes && resp.StatusCode != http.StatusBadRequest && resp.StatusCode/100 != 3) {
			t.Errorf("%s: %s, reached the provider: %v", target, resp.Status, reached)
		}
	}
}

// Somebody follows a log that is still empty: his client learns at once that it works.
func TestTheHeadOfAnAnswerDoesNotWaitForItsBody(t *testing.T) {
	f, srv, path := toolboxAt(t, func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		time.Sleep(time.Second)
		io.WriteString(w, "first line\n") //nolint:errcheck
	})
	began := time.Now()
	resp, err := srv.Client().Do(liveSignedRequest(t, f, http.MethodPost, srv.URL, path, []byte(`{}`), f.key))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if took := time.Since(began); took > 700*time.Millisecond {
		t.Errorf("the head came after %s", took)
	}
}

type fixedGateway struct {
	status int
	answer string
}

func (g fixedGateway) Forward(context.Context, *Listing, string, string, []byte, []byte) (int, []byte, error) {
	return g.status, []byte(g.answer), nil
}

func TestLocalhostOfAProviderWithAnIPv6Address(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	seedOpenOrder(t, f, "prov-1", "acc-1", "pr-1", f.addr, "sbx-own")
	f.br.ProviderGateway = fixedGateway{200, `{"token":"tok","expiresAt":"2030-01-01T00:00:00Z","sshCommand":"ssh -p 2222 tok@localhost"}`}
	l, err := f.store.GetListing(t.Context(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	l.URL = "https://[2606:4700::1111]:8443"
	if err := f.store.UpsertListing(t.Context(), l); err != nil {
		t.Fatal(err)
	}
	path := "/api/sandbox/sbx-own/ssh-access"
	_, body := f.call(t, http.MethodPost, path, nil, f.signUserReq(t, http.MethodPost, path, nil, f.key))
	var a sshAccessAnswer
	if json.Unmarshal(body, &a) != nil || a.SSHCommand != "ssh -p 2222 tok@2606:4700::1111" {
		t.Errorf("%s", body)
	}
}

func TestAProvidersErrorTextHasNoControlCharacters(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	seedOpenOrder(t, f, "prov-1", "acc-1", "pr-1", f.addr, "sbx-own")
	text, _ := json.Marshal("no \x1b[31mred\x07 \u009b31m \u202eleft\u2028 é 你好 ok")
	f.br.ProviderGateway = fixedGateway{409, `{"error":` + string(text) + `}`}
	path := "/api/sandbox/sbx-own/ssh-access"
	_, body := f.call(t, http.MethodPost, path, nil, f.signUserReq(t, http.MethodPost, path, nil, f.key))
	if got := enterCode(t, body); got != "no [31mred 31m left é 你好 ok" {
		t.Errorf("%q", got)
	}
}

// An answer that says how long it is would look whole if the last piece went over the limit.
func TestNoAnswerOverTheLimitArrivesWhole(t *testing.T) {
	old := enterAnswerLimit
	enterAnswerLimit = 100_000
	t.Cleanup(func() { enterAnswerLimit = old })
	size := 0
	provider := httptest.NewServer(toolboxOnly(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(size))
		w.Write(bytes.Repeat([]byte("x"), size)) //nolint:errcheck
	}))
	t.Cleanup(provider.Close)
	f, srv := brokerFor(t, provider.URL, nil)
	for _, tc := range []struct {
		size  int
		whole bool
	}{{100_000, true}, {100_001, false}, {120_000, false}} {
		size = tc.size
		resp, err := srv.Client().Do(liveSignedRequest(t, f, http.MethodPost, srv.URL, "/api/toolbox/sbx-own/x", []byte("{}"), f.key))
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if (err == nil) != tc.whole || n > enterAnswerLimit {
			t.Errorf("%d bytes: %d arrive, %v", tc.size, n, err)
		}
	}
}
