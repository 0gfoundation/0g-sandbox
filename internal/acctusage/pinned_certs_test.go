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
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type pinBroker struct {
	srv     *httptest.Server
	mu      sync.Mutex
	reports []reportBody
}

func selfSignedCert(t *testing.T, name string) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, hex.EncodeToString(sum[:])
}

func newPinBroker(t *testing.T, serve tls.Certificate) *pinBroker {
	t.Helper()
	fb := &pinBroker{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body reportBody
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			fb.mu.Lock()
			fb.reports = append(fb.reports, body)
			fb.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"sandboxes":{}}`))
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{serve}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	fb.srv = srv
	return fb
}

func (fb *pinBroker) seen() int {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return len(fb.reports)
}

func reporterOverPins(t *testing.T, url string, pins func(context.Context) ([]string, error)) *reporterFixture {
	t.Helper()
	f := newReporterFixture(t, url)
	f.reporter.deps.Mock = false
	f.reporter.deps.TLSPins = pins
	return f
}

func TestAReportReachesASelfSignedBrokerWhoseKeyIsPinned(t *testing.T) {
	serve, pin := selfSignedCert(t, "the-broker")
	fb := newPinBroker(t, serve)
	f := reporterOverPins(t, fb.srv.URL, func(context.Context) ([]string, error) { return []string{pin}, nil })
	w := seededWindow("sb-1", anchor, 60, false)
	if err := f.ledger.AddWindow(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 120

	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fb.seen(); got != 1 {
		t.Fatalf("the pinned self-signed broker must receive the report, got %d reports", got)
	}
}

func TestNoReportReachesAServerWhoseOwnKeyDiffersButAppendsThePinnedCertificate(t *testing.T) {
	pinned, pin := selfSignedCert(t, "the-broker")
	own, _ := selfSignedCert(t, "someone-else")
	chain := tls.Certificate{Certificate: [][]byte{own.Certificate[0], pinned.Certificate[0]}, PrivateKey: own.PrivateKey}
	fb := newPinBroker(t, chain)
	f := reporterOverPins(t, fb.srv.URL, func(context.Context) ([]string, error) { return []string{pin}, nil })
	w := seededWindow("sb-1", anchor, 60, false)
	if err := f.ledger.AddWindow(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 120

	if err := f.reporter.ReportOnce(context.Background()); err == nil {
		t.Fatal("a server whose leaf key is not pinned must not get a report")
	}
	if got := fb.seen(); got != 0 {
		t.Fatalf("a pinned certificate further down the chain must count for nothing, got %d reports", got)
	}
}
