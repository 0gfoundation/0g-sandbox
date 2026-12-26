package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

func selfSignedCert(t *testing.T, cn string) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: leaf}, leaf
}

func chainedCertServer(t *testing.T, first, second tls.Certificate) *httptest.Server {
	t.Helper()
	unstarted := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"id":"sbx-1","state":"started"}`))
	}))
	unstarted.TLS = &tls.Config{Certificates: []tls.Certificate{{
		Certificate: [][]byte{first.Certificate[0], second.Certificate[0]},
		PrivateKey:  first.PrivateKey,
		Leaf:        first.Leaf,
	}}}
	unstarted.StartTLS()
	t.Cleanup(unstarted.Close)
	return unstarted
}

func localhostURL(srv *httptest.Server) string {
	return strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
}

func plainDialGateway(t *testing.T, key *ecdsa.PrivateKey, pins []string) *GatewayClient {
	t.Helper()
	gw := NewGateway(key, "broker-1", true)
	gw.SetPinSource(func(ctx context.Context, appID, method, pathAndQuery string) ([]string, error) { return pins, nil })
	gw.dialOverride = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	return gw
}

func TestPinnedRefusesChainWithForeignLeafFirst(t *testing.T) {
	attackerCert, _ := selfSignedCert(t, "attacker")
	providerCert, providerLeaf := selfSignedCert(t, "provider")
	pin := pinOf(t, providerLeaf)
	srv := chainedCertServer(t, attackerCert, providerCert)
	gw := plainDialGateway(t, mustECDSA(t), []string{pin})
	l := &Listing{AppID: "prov-1",
		URL: localhostURL(srv)}
	if _, _, err := gw.Forward(context.Background(), l, http.MethodGet, "/api/sandbox", nil, nil); err == nil {
		t.Fatal("gateway accepted foreign leaf with pinned cert second in the chain")
	}

	honest := chainedCertServer(t, providerCert, providerCert)
	gw2 := plainDialGateway(t, mustECDSA(t), []string{pin})
	l2 := &Listing{AppID: "prov-1",
		URL: localhostURL(honest)}
	if _, _, err := gw2.Forward(context.Background(), l2, http.MethodGet, "/api/sandbox", nil, nil); err != nil {
		t.Fatalf("honest pinned leaf refused: %v", err)
	}
}

func TestPinnedInfoClientRefusesChainWithForeignLeafFirst(t *testing.T) {
	attackerCert, _ := selfSignedCert(t, "attacker-2")
	providerCert, providerLeaf := selfSignedCert(t, "provider-2")
	pin := pinOf(t, providerLeaf)
	srv := chainedCertServer(t, attackerCert, providerCert)
	info := &HTTPInfoClient{Pinned: true, Timeout: 5 * time.Second, dialOverride: (&net.Dialer{Timeout: 5 * time.Second}).DialContext}
	if _, err := info.FetchInfo(context.Background(), localhostURL(srv), []string{pin}); err == nil {
		t.Fatal("info client accepted foreign leaf with pinned cert second in the chain")
	}
}

func TestPinnedConfigRejectsNoCertificate(t *testing.T) {
	cfg, err := appauth.PinnedTLSConfig([]string{pinOf(t, mustCertLeaf(t))})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.VerifyConnection(tls.ConnectionState{}); err == nil {
		t.Fatal("empty certificate chain accepted")
	}
}

func mustCertLeaf(t *testing.T) *x509.Certificate {
	t.Helper()
	_, leaf := selfSignedCert(t, "empty-chain")
	return leaf
}

func mustECDSA(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}
