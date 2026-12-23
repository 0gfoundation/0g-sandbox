package main

import (
	"crypto/sha256"
	"encoding/hex"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func ar6ChainCN(conn *tls.Conn) string {
	conn.ConnectionState()
	certs := conn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return ""
	}
	return certs[0].Subject.CommonName
}

func ar6SelfSigned(cn string, key *ecdsa.PrivateKey) tls.Certificate {
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-24 * time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		panic(err)
	}
	pair, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		panic(err)
	}
	return pair
}

func ar6ChainPEM(t *testing.T, key *ecdsa.PrivateKey, cn string, notBefore, notAfter time.Time) []byte {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func ar6PinnedClient(t *testing.T, key *ecdsa.PrivateKey, addr string) *tls.Conn {
	t.Helper()
	spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(spki)
	cfg, err := appauth.PinnedTLSConfig([]string{hex.EncodeToString(sum[:])})
	if err != nil {
		t.Fatal(err)
	}
	d := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := tls.DialWithDialer(d, "tcp", addr, cfg)
	if err != nil {
		t.Fatalf("the pinned client could not connect: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

type timeFuncBox struct{ fn func() time.Time }

func ar6WarnLines(obs *observer.ObservedLogs) []string {
	lines := []string{}
	for _, e := range obs.All() {
		if e.Level == zap.WarnLevel || e.Level == zap.ErrorLevel {
			lines = append(lines, e.Message)
		}
	}
	return lines
}

func TestAR6TheChainOfTheKeyIsServed(t *testing.T) {
	key, _ := crypto.GenerateKey()
	app := ar6SelfSigned("appcert", key)
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	dir := t.TempDir()
	chainPath := filepath.Join(dir, "chain.pem")
	if err := os.WriteFile(chainPath, ar6ChainPEM(t, key, "chainleaf", time.Now().Add(-time.Hour), time.Now().Add(8*time.Hour)), 0o600); err != nil {
		t.Fatal(err)
	}
	choice := newTLSChoice(func(name string) string {
		if name == "TLS_CERT_FILE" {
			return chainPath
		}
		return ""
	}, key, app, logger, time.Now)
	addr := ar6Serve(t, choice)
	conn := ar6PinnedClient(t, key, addr)
	if got := ar6ChainCN(conn); got != "chainleaf" {
		t.Fatalf("served %q, want the chain leaf", got)
	}
	if warns := ar6WarnLines(logs); len(warns) != 0 {
		t.Fatalf("a served chain still warned: %v", warns)
	}
}

func TestAR6WrongKeyExpiredNotYetValidNotPEMAndNoFileAllServeTheAppCert(t *testing.T) {
	key, _ := crypto.GenerateKey()
	otherKey, _ := crypto.GenerateKey()
	now := time.Now()
	cases := []struct {
		name    string
		chain   []byte
		wantLog string
	}{
		{"another key", ar6ChainPEM(t, otherKey, "foreign", now.Add(-time.Hour), now.Add(time.Hour)), "key"},
		{"expired", ar6ChainPEM(t, key, "gone", now.Add(-2*time.Hour), now.Add(-time.Hour)), "expired"},
		{"not yet valid", ar6ChainPEM(t, key, "soon", now.Add(time.Hour), now.Add(2*time.Hour)), "yet"},
		{"not pem", []byte("certainly not a pem chain"), "pem"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app := ar6SelfSigned("appcert", key)
			core, logs := observer.New(zap.InfoLevel)
			logger := zap.New(core)
			dir := t.TempDir()
			chainPath := filepath.Join(dir, "chain.pem")
			if err := os.WriteFile(chainPath, tc.chain, 0o600); err != nil {
				t.Fatal(err)
			}
			choice := newTLSChoice(func(name string) string {
				if name == "TLS_CERT_FILE" {
					return chainPath
				}
				return ""
			}, key, app, logger, time.Now)
			addr := ar6Serve(t, choice)
			conn := ar6PinnedClient(t, key, addr)
			if got := ar6ChainCN(conn); got != "appcert" {
				t.Fatalf("served %q, want the app certificate", got)
			}
			warns := ar6WarnLines(logs)
			if len(warns) != 1 || !strings.Contains(warns[0], tc.wantLog) {
				t.Fatalf("log lines = %v, want one naming %q", warns, tc.wantLog)
			}
		})
	}
	t.Run("no file", func(t *testing.T) {
		app := ar6SelfSigned("appcert", key)
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)
		choice := newTLSChoice(func(string) string { return "" }, key, app, logger, time.Now)
		addr := ar6Serve(t, choice)
		conn := ar6PinnedClient(t, key, addr)
		if got := ar6ChainCN(conn); got != "appcert" {
			t.Fatalf("served %q, want the app certificate", got)
		}
		if warns := ar6WarnLines(logs); len(warns) != 0 {
			t.Fatalf("no file must not warn: %v", warns)
		}
	})
	t.Run("missing file", func(t *testing.T) {
		app := ar6SelfSigned("appcert", key)
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)
		dir := t.TempDir()
		choice := newTLSChoice(func(name string) string {
			if name == "TLS_CERT_FILE" {
				return filepath.Join(dir, "no-such.pem")
			}
			return ""
		}, key, app, logger, time.Now)
		addr := ar6Serve(t, choice)
		conn := ar6PinnedClient(t, key, addr)
		if got := ar6ChainCN(conn); got != "appcert" {
			t.Fatalf("served %q, want the app certificate", got)
		}
		if warns := ar6WarnLines(logs); len(warns) != 1 {
			t.Fatalf("log lines = %v", warns)
		}
	})
}

func TestAR6AnExpiredChainGoesBackWhileRunning(t *testing.T) {
	key, _ := crypto.GenerateKey()
	app := ar6SelfSigned("appcert", key)
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	mutable := time.Now()
	chain := ar6ChainPEM(t, key, "chainleaf", mutable.Add(-time.Minute), mutable.Add(2*time.Minute))
	dir := t.TempDir()
	chainPath := filepath.Join(dir, "chain.pem")
	if err := os.WriteFile(chainPath, chain, 0o600); err != nil {
		t.Fatal(err)
	}
	choice := newTLSChoice(func(name string) string {
		if name == "TLS_CERT_FILE" {
			return chainPath
		}
		return ""
	}, key, app, logger, func() time.Time { return mutable })
	addr := ar6Serve(t, choice)
	conn := ar6PinnedClient(t, key, addr)
	if got := ar6ChainCN(conn); got != "chainleaf" {
		t.Fatalf("served %q before expiry, want the chain leaf", got)
	}
	conn.Close()
	mutable = mutable.Add(5 * time.Minute)
	conn2 := ar6PinnedClient(t, key, addr)
	if got := ar6ChainCN(conn2); got != "appcert" {
		t.Fatalf("served %q after expiry, want the app certificate", got)
	}
}

