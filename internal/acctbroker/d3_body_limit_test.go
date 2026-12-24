package acctbroker

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

type d3CountingReader struct {
	n    *atomic.Int64
	body io.ReadCloser
}

func (r *d3CountingReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	r.n.Add(int64(n))
	return n, err
}

func (r *d3CountingReader) Close() error { return r.body.Close() }

type d3CountingTransport struct {
	n    *atomic.Int64
	base http.RoundTripper
}

func (t *d3CountingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &d3CountingReader{n: t.n, body: resp.Body}
	return resp, nil
}

func newD3Client(n *atomic.Int64) *http.Client {
	return &http.Client{Transport: &d3CountingTransport{base: http.DefaultTransport, n: n}, Timeout: 5 * time.Second}
}

func d3Endless(w http.ResponseWriter) {
	buf := make([]byte, 4096)
	for i := range buf {
		buf[i] = 'a'
	}
	for {
		if _, err := w.Write(buf); err != nil {
			return
		}
	}
}

func TestD3AnOversizedInfoAnswerFailsTheCall(t *testing.T) {
	var read atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/info" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Write([]byte(`{"sealed_only":false,"account":{"broker_app_id":"broker-1","rate":{"cpu_ksec_micros":100,"mem_gb_ksec_micros":1,"disk_gb_kmin_micros":1}},"padding":"`))
		buf := make([]byte, 128*1024)
		for i := range buf {
			buf[i] = 'x'
		}
		w.Write(buf)
		w.Write([]byte(`"}`))
	}))
	defer srv.Close()
	info := &HTTPInfoClient{Client: newD3Client(&read)}
	_, err := info.FetchInfo(context.Background(), srv.URL, nil)
	if err == nil {
		t.Fatal("an answer past the /api/info limit was accepted")
	}
	if err != nil && read.Load() == 0 {
		t.Fatal("FetchInfo read nothing before failing")
	}
	if n := read.Load(); n > 64*1024+1 {
		t.Fatalf("the oversized info answer read %d bytes, want no more than the limit", n)
	}
}

func TestD3AnEndlessSnapshotAnswerFailsTheCall(t *testing.T) {
	var read atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/snapshots" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		d3Endless(w)
	}))
	defer srv.Close()
	info := &HTTPInfoClient{Client: newD3Client(&read)}
	_, err := info.FetchSnapshots(context.Background(), srv.URL, nil)
	if err == nil {
		t.Fatal("an endless snapshot answer was accepted")
	}
	if n := read.Load(); n > 8*1024*1024+1 {
		t.Fatalf("the endless snapshot answer read %d bytes, want no more than the limit", n)
	}
}

func TestD3AnEndlessProviderAnswerFailsTheCall(t *testing.T) {
	var read atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		d3Endless(w)
	}))
	defer srv.Close()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	gw := NewGateway(key, "broker-1", false)
	gw.client = newD3Client(&read)
	code, body, err := gw.Forward(context.Background(), &Listing{URL: srv.URL,
		AppID: "prov-1"}, http.MethodGet, "/api/sandbox/x", nil, nil)
	if err == nil {
		t.Fatalf("an endless provider answer returned code %d without an error, want a failed call", code)
	} else if code == 0 && len(body) > 0 {
		t.Fatalf("the endless provider answer returned %d bytes of body", len(body))
	}
	if n := read.Load(); n > providerAnswerLimit+1 {
		t.Fatalf("the endless provider answer read %d bytes, want no more than the limit", n)
	}
}
