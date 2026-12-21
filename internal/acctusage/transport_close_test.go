package acctusage

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testCA struct {
	cert   *x509.Certificate
	der    []byte
	priv   *ecdsa.PrivateKey
	setUp  sync.Once
	caFile string
	setErr error
}

var sharedTestCA = &testCA{}

func (c *testCA) load(t *testing.T) {
	t.Helper()
	c.setUp.Do(func() {
		priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			c.setErr = err
			return
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "acctusage test ca"},
			IsCA: true, BasicConstraintsValid: true,
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
		if err != nil {
			c.setErr = err
			return
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			c.setErr = err
			return
		}
		caFile := filepath.Join(os.TempDir(), fmt.Sprintf("acctusage-test-ca-%d.pem", os.Getpid()))
		if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
			c.setErr = err
			return
		}
		c.cert, c.der, c.priv, c.caFile = cert, der, priv, caFile
	})
	if c.setErr != nil {
		t.Fatal(c.setErr)
	}
	t.Setenv("SSL_CERT_FILE", c.caFile)
}

func TestReporterClosesOldTransportWhenPinsChange(t *testing.T) {
	sharedTestCA.load(t)

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "localhost"},
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, sharedTestCA.cert, &priv.PublicKey, sharedTestCA.priv)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatal(err)
	}
	pin := fmt.Sprintf("%x", sha256.Sum256(leaf.RawSubjectPublicKeyInfo))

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
		Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: priv}}, MinVersion: tls.VersionTLS12,
	}))
	url := "https://" + ln.Addr().String() + "/"

	f := newReporterFixture(t, url)
	f.reporter.deps.Mock = false
	f.reporter.deps.TLSPins = func(context.Context) []string { return []string{pin} }
	client, err := f.reporter.httpClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	f.reporter.deps.TLSPins = func(context.Context) []string { return []string{"ff"} }
	if _, err := f.reporter.httpClient(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for atomic.LoadInt32(&open) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the idle connection of the replaced transport must be closed, %d still open", atomic.LoadInt32(&open))
		}
		time.Sleep(10 * time.Millisecond)
	}
}
