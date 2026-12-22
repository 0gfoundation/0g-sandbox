package acctusage

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
)

func TestReporterClosesOldTransportWhenPinsChange(t *testing.T) {
	leaf, pin := selfSignedCert(t, "localhost")

	var open int32
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ConnState: func(c net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			atomic.AddInt32(&open, 1)
		case http.StateClosed:
			atomic.AddInt32(&open, -1)
		}
	}}
	t.Cleanup(func() { srv.Close() })
	t.Cleanup(func() { ln.Close() })
	go srv.Serve(tls.NewListener(ln, &tls.Config{
		Certificates: []tls.Certificate{leaf}, MinVersion: tls.VersionTLS12,
	}))
	url := "https://" + ln.Addr().String() + "/"

	f := newReporterFixture(t, url)
	f.reporter.deps.Mock = false
	f.reporter.deps.TLSPins = func(context.Context) ([]string, error) { return []string{pin}, nil }
	client, err := f.reporter.httpClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherTmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "other"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	otherDER, err := x509.CreateCertificate(rand.Reader, otherTmpl, otherTmpl, &otherKey.PublicKey, otherKey)
	if err != nil {
		t.Fatal(err)
	}
	otherCert, err := x509.ParseCertificate(otherDER)
	if err != nil {
		t.Fatal(err)
	}
	otherPin := fmt.Sprintf("%x", sha256.Sum256(otherCert.RawSubjectPublicKeyInfo))

	f.reporter.deps.TLSPins = func(context.Context) ([]string, error) { return []string{otherPin}, nil }
	if _, err := f.reporter.httpClient(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for atomic.LoadInt32(&open) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the idle connection of the replaced transport must be closed, %d still open", atomic.LoadInt32(&open))
		}
		time.Sleep(10 * time.Millisecond)
	}
}
