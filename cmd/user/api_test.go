package main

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
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func selfSignedKey(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "broker"},
		NotBefore:   time.Now().Add(-time.Hour),
		NotAfter:    time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(parsed.RawSubjectPublicKeyInfo)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, hex.EncodeToString(sum[:])
}

func tlsServer(t *testing.T, serve tls.Certificate, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{serve}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	t.Cleanup(func() { providerAddrCache = map[string]string{} })
	return srv
}

func TestUserClientAcceptsThePinnedKey(t *testing.T) {
	cert, pin := selfSignedKey(t)
	srv := tlsServer(t, cert, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"provider_address":"0x47a8C0Ca5cCEC440b17fd859Dee6a72438aCc31e"}`))
	})
	client := userHTTPClient(pin, otherWait)
	defer client.CloseIdleConnections()
	resp, err := client.Get(srv.URL + "/api/info")
	if err != nil {
		t.Fatalf("a pinned client was refused: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestUserClientRefusesAWrongPin(t *testing.T) {
	cert, _ := selfSignedKey(t)
	_, otherPin := selfSignedKey(t)
	srv := tlsServer(t, cert, func(w http.ResponseWriter, _ *http.Request) {})
	client := userHTTPClient(otherPin, otherWait)
	defer client.CloseIdleConnections()
	_, err := client.Get(srv.URL)
	if !errors.Is(err, appauth.ErrTLSPinMismatch) {
		t.Fatalf("err = %v, want the pin mismatch", err)
	}
	if got := sendFailure("create sandbox", err); got != "the server's TLS key is not the pinned one" {
		t.Fatalf("wrong pin says %q", got)
	}
}

func TestUserClientWithoutAPinExplainsTheSelfSignedCertificate(t *testing.T) {
	cert, _ := selfSignedKey(t)
	srv := tlsServer(t, cert, func(w http.ResponseWriter, _ *http.Request) {})
	client := userHTTPClient("", otherWait)
	defer client.CloseIdleConnections()
	_, err := client.Get(srv.URL)
	if err == nil {
		t.Fatal("a client without a pin accepted a self-signed certificate")
	}
	got := sendFailure("list sandboxes", err)
	for _, want := range []string{"--tls-pin", "USER_TLS_PIN", "scan", "TLS key of the broker's app id"} {
		if !strings.Contains(got, want) {
			t.Fatalf("the explanation %q does not name %q", got, want)
		}
	}
}

func TestProviderAddressForGoesThroughTheSharedClient(t *testing.T) {
	cert, pin := selfSignedKey(t)
	srv := tlsServer(t, cert, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"provider_address":"0x47a8C0Ca5cCEC440b17fd859Dee6a72438aCc31e"}`))
	})
	client := userHTTPClient(pin, otherWait)
	defer client.CloseIdleConnections()
	if addr := providerAddressFor(client, srv.URL); addr != "0x47a8C0Ca5cCEC440b17fd859Dee6a72438aCc31e" {
		t.Fatalf("provider_address = %q through the pinned client", addr)
	}
	delete(providerAddrCache, srv.URL)
	bare := userHTTPClient("", otherWait)
	defer bare.CloseIdleConnections()
	if addr := providerAddressFor(bare, srv.URL); addr != "" {
		t.Fatalf("a client that cannot verify the certificate still read %q", addr)
	}
}

func TestTheWaitsAreVariablesTheCommandsUse(t *testing.T) {
	if createWait != 180*time.Second {
		t.Fatalf("a create waits %v, want 180s", createWait)
	}
	if otherWait != 90*time.Second {
		t.Fatalf("every other call waits %v, want 90s", otherWait)
	}
	oldCreate, oldOther := createWait, otherWait
	createWait, otherWait = time.Second, 50*time.Millisecond
	t.Cleanup(func() { createWait, otherWait = oldCreate, oldOther })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(500 * time.Millisecond)
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	slow := userHTTPClient("", createWait)
	defer slow.CloseIdleConnections()
	resp, err := slow.Get(srv.URL)
	if err != nil {
		t.Fatalf("a create that answers in %v within its wait was refused: %v", createWait, err)
	}
	resp.Body.Close()
	quick := userHTTPClient("", otherWait)
	defer quick.CloseIdleConnections()
	if _, err := quick.Get(srv.URL); err == nil {
		t.Fatalf("a call that outlasts its %v wait was not cut off", otherWait)
	}
}

func TestUserHTTPClientRefusesAMalformedPin(t *testing.T) {
	if _, err := appauth.PinnedTLSConfig(tlsPinList(" a , b ")); !errors.Is(err, appauth.ErrBadTLSPin) {
		t.Fatalf("a malformed pin is not refused: %v", err)
	}
	if got := tlsPinList(" a , b ,"); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("tlsPinList = %v, want the two trimmed pins", got)
	}
}
