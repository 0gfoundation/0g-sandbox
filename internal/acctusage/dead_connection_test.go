package acctusage

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// silentCut forwards TCP. After cut, the connections of that moment stay open
// and pass nothing any more; new ones work.
type silentCut struct {
	ln    net.Listener
	mu    sync.Mutex
	dead  []*atomic.Bool
	dials atomic.Int64
}

func newSilentCut(t *testing.T, target string) *silentCut {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &silentCut{ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			p.dials.Add(1)
			server, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				continue
			}
			dead := &atomic.Bool{}
			p.mu.Lock()
			p.dead = append(p.dead, dead)
			p.mu.Unlock()
			forward := func(to, from net.Conn) {
				buf := make([]byte, 32<<10)
				for {
					n, err := from.Read(buf)
					if !dead.Load() && n > 0 {
						to.Write(buf[:n]) //nolint:errcheck
					}
					if err != nil {
						if !dead.Load() {
							to.Close()
						}
						return
					}
				}
			}
			go forward(server, client)
			go forward(client, server)
		}
	}()
	return p
}

func (p *silentCut) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, d := range p.dead {
		d.Store(true)
	}
}

func reporterBehindACut(t *testing.T, during func(n int64)) (*reporterFixture, *silentCut, *atomic.Int64) {
	t.Helper()
	leaf, pin := selfSignedCert(t, "the-broker")
	var answered atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) //nolint:errcheck
		during(answered.Add(1))
		w.Write([]byte(`{"sandboxes":{}}`)) //nolint:errcheck
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{leaf}}
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	line := newSilentCut(t, srv.Listener.Addr().String())
	f := reporterOverPins(t, "https://"+line.ln.Addr().String(), func(context.Context) ([]string, error) { return []string{pin}, nil })
	f.clock.t = anchor + 120
	return f, line, &answered
}

func TestAConnectionThatDiedBetweenReportsIsNotUsedAgain(t *testing.T) {
	f, line, answered := reporterBehindACut(t, func(int64) {})
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	liveClient, err := f.reporter.httpClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	liveClient.Timeout = 2 * time.Second
	for i := int64(2); i <= 4; i++ {
		line.cut()
		f.clock.t += 60
		if err := f.reporter.ReportOnce(context.Background()); err != nil {
			t.Fatalf("report %d after the line died: %v", i, err)
		}
		if answered.Load() != i || line.dials.Load() != i {
			t.Fatalf("report %d: %d answered over %d connections", i, answered.Load(), line.dials.Load())
		}
	}
}

func TestAConnectionThatDiesDuringAReportCostsThatReportOnly(t *testing.T) {
	old := reportSilence
	reportSilence = 200 * time.Millisecond
	t.Cleanup(func() { reportSilence = old })
	var line *silentCut
	f, line, answered := reporterBehindACut(t, func(n int64) {
		if n == 2 {
			line.cut()
		}
	})
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.clock.t += 60
	began := time.Now()
	if err := f.reporter.ReportOnce(context.Background()); err == nil {
		t.Fatal("the answer of the second report was lost, and it did not fail")
	}
	if waited := time.Since(began); waited > 10*time.Second {
		t.Fatalf("the report on the dead connection waited %v", waited)
	}
	f.clock.t += 60
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatalf("the report after it: %v", err)
	}
	if answered.Load() < 3 {
		t.Fatalf("%d reports arrived", answered.Load())
	}
}
