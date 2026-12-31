package appauth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func selfSigned(t *testing.T, name string) (tls.Certificate, string) {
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

func get(t *testing.T, serve tls.Certificate, pins []string) error {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{serve}}
	srv.StartTLS()
	defer srv.Close()
	cfg, err := PinnedTLSConfig(pins)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}}
	defer client.CloseIdleConnections()
	resp, err := client.Get(srv.URL)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func TestPinnedTLSConfigAcceptsASelfSignedPinnedKey(t *testing.T) {
	cert, pin := selfSigned(t, "app")
	_, other := selfSigned(t, "other")
	for _, pins := range [][]string{{pin}, {other, pin}, {"0x" + pin}, {strings.ToUpper(pin)}} {
		if err := get(t, cert, pins); err != nil {
			t.Fatalf("pins %v: %v", pins, err)
		}
	}
}

func TestPinnedTLSConfigRefusesAnotherKey(t *testing.T) {
	cert, _ := selfSigned(t, "app")
	_, other := selfSigned(t, "other")
	if err := get(t, cert, []string{other}); !errors.Is(err, ErrTLSPinMismatch) {
		t.Fatalf("err = %v, want ErrTLSPinMismatch", err)
	}
}

func TestPinnedTLSConfigIgnoresAnAppendedPinnedCertificate(t *testing.T) {
	victim, pin := selfSigned(t, "app")
	attacker, _ := selfSigned(t, "attacker")
	attacker.Certificate = append(attacker.Certificate, victim.Certificate[0])
	if err := get(t, attacker, []string{pin}); !errors.Is(err, ErrTLSPinMismatch) {
		t.Fatalf("err = %v, want ErrTLSPinMismatch", err)
	}
}

func TestPinnedTLSConfigNeedsWellFormedPins(t *testing.T) {
	if _, err := PinnedTLSConfig(nil); !errors.Is(err, ErrNoTLSPins) {
		t.Fatalf("no pins: %v", err)
	}
	for _, pin := range []string{"", "0x", "zz", strings.Repeat("a", 63), strings.Repeat("a", 66)} {
		if _, err := PinnedTLSConfig([]string{pin}); !errors.Is(err, ErrBadTLSPin) {
			t.Fatalf("pin %q: %v", pin, err)
		}
	}
}
