package chain

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A line to the RPC that passes nothing any more once it is cut, but stays open.
func cutLine(t *testing.T, target string) (addr string, cut func(), dials *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var epoch atomic.Int64
	dials = &atomic.Int64{}
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			server, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				continue
			}
			born := epoch.Load()
			forward := func(to, from net.Conn) {
				buf := make([]byte, 32<<10)
				for {
					n, err := from.Read(buf)
					if epoch.Load() == born && n > 0 {
						to.Write(buf[:n]) //nolint:errcheck
					}
					if err != nil {
						if epoch.Load() == born {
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
	return ln.Addr().String(), func() { epoch.Add(1) }, dials
}

func TestADeadRPCConnectionIsReplaced(t *testing.T) {
	for _, tc := range []struct {
		name           string
		http2          bool
		silence, limit time.Duration
	}{
		{"http/2, noticed by a ping", true, 200 * time.Millisecond, time.Minute},
		{"http/1.1, ended by the call limit", false, time.Minute, 600 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldSilence, oldLimit := rpcSilence, rpcCallLimit
			rpcSilence, rpcCallLimit = tc.silence, tc.limit
			t.Cleanup(func() { rpcSilence, rpcCallLimit = oldSilence, oldLimit })
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body) //nolint:errcheck
				if (r.ProtoMajor == 2) != tc.http2 {
					t.Errorf("the call came over %s", r.Proto)
				}
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`)) //nolint:errcheck
			}))
			srv.EnableHTTP2 = tc.http2
			srv.StartTLS()
			t.Cleanup(srv.Close)
			addr, cut, dials := cutLine(t, srv.Listener.Addr().String())
			base := srv.Client().Transport.(*http.Transport).Clone()
			base.ForceAttemptHTTP2 = tc.http2
			client, err := dialRPC("https://"+addr, base)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.ChainID(context.Background()); err != nil {
				t.Fatal(err)
			}
			cut()
			began := time.Now()
			client.ChainID(context.Background()) //nolint:errcheck
			if waited := time.Since(began); waited > 5*time.Second {
				t.Fatalf("the call on the dead connection waited %v", waited)
			}
			answered := make(chan error, 1)
			go func() {
				_, err := client.ChainID(context.Background())
				answered <- err
			}()
			select {
			case err := <-answered:
				if err != nil {
					t.Fatalf("the call after it: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the call after it still waits")
			}
			if dials.Load() != 2 {
				t.Fatalf("%d connections", dials.Load())
			}
		})
	}
}
