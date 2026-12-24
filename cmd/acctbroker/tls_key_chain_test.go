package main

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
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func ar6PeerCN(conn *tls.Conn) string {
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

func ar6Serve(t *testing.T, choice *tlsChoice) string {
	t.Helper()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }),
		TLSConfig: &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: choice.certificate,
		},
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.ServeTLS(ln, "", "")
	t.Cleanup(func() { srv.Close() })
	return ln.Addr().String()
}

func ar6WarnLines(obs *observer.ObservedLogs) []string {
	lines := []string{}
	for _, e := range obs.All() {
		if e.Level == zap.WarnLevel || e.Level == zap.ErrorLevel {
			text := e.Message
			for _, f := range e.Context {
				if f.Key == "reason" {
					text += " " + f.String
				}
			}
			lines = append(lines, text)
		}
	}
	return lines
}

func ar6ChainChoice(t *testing.T, key *ecdsa.PrivateKey, chain []byte, logger *zap.Logger, now func() time.Time) *tlsChoice {
	t.Helper()
	dir := t.TempDir()
	chainPath := filepath.Join(dir, "chain.pem")
	if err := os.WriteFile(chainPath, chain, 0o600); err != nil {
		t.Fatal(err)
	}
	return newTLSChoice(chainPath, ar6SelfSigned("appcert", key), logger, now)
}

func TestAR6TheChainOfTheKeyIsServed(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	core, logs := observer.New(zap.InfoLevel)
	choice := ar6ChainChoice(t, key, ar6ChainPEM(t, key, "chainleaf", time.Now().Add(-time.Hour), time.Now().Add(8*time.Hour)),
		zap.New(core), time.Now)
	addr := ar6Serve(t, choice)
	conn := ar6PinnedClient(t, key, addr)
	if got := ar6PeerCN(conn); got != "chainleaf" {
		t.Fatalf("served %q, want the chain leaf", got)
	}
	if warns := ar6WarnLines(logs); len(warns) != 0 {
		t.Fatalf("a served chain still warned: %v", warns)
	}
}

func TestAR6WrongKeyExpiredNotYetValidAndNotPEMAllServeTheAppCert(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	otherKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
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
			core, logs := observer.New(zap.InfoLevel)
			choice := ar6ChainChoice(t, key, tc.chain, zap.New(core), time.Now)
			addr := ar6Serve(t, choice)
			conn := ar6PinnedClient(t, key, addr)
			if got := ar6PeerCN(conn); got != "appcert" {
				t.Fatalf("served %q, want the app certificate", got)
			}
			warns := ar6WarnLines(logs)
			if len(warns) != 1 || !strings.Contains(strings.ToLower(warns[0]), tc.wantLog) {
				t.Fatalf("log lines = %v, want one naming %q", warns, tc.wantLog)
			}
		})
	}
}

func TestAR6NoFileServesTheAppCertWithoutAWord(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	core, logs := observer.New(zap.InfoLevel)
	choice := newTLSChoice("", ar6SelfSigned("appcert", key), zap.New(core), time.Now)
	addr := ar6Serve(t, choice)
	conn := ar6PinnedClient(t, key, addr)
	if got := ar6PeerCN(conn); got != "appcert" {
		t.Fatalf("served %q, want the app certificate", got)
	}
	if warns := ar6WarnLines(logs); len(warns) != 0 {
		t.Fatalf("no file must not warn: %v", warns)
	}
}

func TestAR6MissingFileServesTheAppCertWithOneLine(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	core, logs := observer.New(zap.InfoLevel)
	choice := newTLSChoice(filepath.Join(t.TempDir(), "no-such.pem"), ar6SelfSigned("appcert", key), zap.New(core), time.Now)
	addr := ar6Serve(t, choice)
	conn := ar6PinnedClient(t, key, addr)
	if got := ar6PeerCN(conn); got != "appcert" {
		t.Fatalf("served %q, want the app certificate", got)
	}
	if warns := ar6WarnLines(logs); len(warns) != 1 {
		t.Fatalf("log lines = %v", warns)
	}
}

func TestAR6TheChainIsServedOnlyWhileItIsValid(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	core, logs := observer.New(zap.InfoLevel)
	var clock atomic.Pointer[time.Time]
	at := func(now time.Time) { clock.Store(&now) }
	start := time.Now()
	at(start)
	chain := ar6ChainPEM(t, key, "chainleaf", start.Add(time.Minute), start.Add(3*time.Minute))
	addr := ar6Serve(t, ar6ChainChoice(t, key, chain, zap.New(core), func() time.Time { return *clock.Load() }))
	for _, step := range []struct {
		after time.Duration
		want  string
	}{{0, "appcert"}, {2 * time.Minute, "chainleaf"}, {5 * time.Minute, "appcert"}, {6 * time.Minute, "appcert"}} {
		at(start.Add(step.after))
		conn := ar6PinnedClient(t, key, addr)
		if got := ar6PeerCN(conn); got != step.want {
			t.Fatalf("after %s it served %q, want %q", step.after, got, step.want)
		}
		conn.Close()
	}
	if warns := ar6WarnLines(logs); len(warns) != 2 {
		t.Fatalf("log lines = %v, want one at the start and one at the end", warns)
	}
}

func TestAR6TheProgramServesTheChainIssuedForItsTLSKey(t *testing.T) {
	fake, sock := startFakeTapp(t)
	block, _ := pem.Decode([]byte(fake.keyPEM))
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	env := prodEnv(sock, filepath.Join(t.TempDir(), "db.sqlite"), accountFakeFile(t))
	env["APPROVED_CODE_FILE"] = approvedCodeFile(t)
	env["TLS_CERT_FILE"] = filepath.Join(t.TempDir(), "chain.pem")
	chain := ar6ChainPEM(t, key, "for browsers", time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err := os.WriteFile(env["TLS_CERT_FILE"], chain, 0o600); err != nil {
		t.Fatal(err)
	}
	app, err := startupBroker(context.Background(), zap.NewNop(), withEnv(t, env))
	if err != nil {
		t.Fatalf("startup: %v", err)
	}
	serveApp(t, app)
	if got := ar6PeerCN(ar6PinnedClient(t, key, "127.0.0.1"+portOf(t, app.addr))); got != "for browsers" {
		t.Fatalf("served %q", got)
	}
}

func TestAR6ACertificateNobodyCanReadBehindTheFirstServesTheAppCert(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	now := time.Now()
	good := ar6ChainPEM(t, key, "browser", now.Add(-time.Hour), now.Add(time.Hour))
	core, logs := observer.New(zap.InfoLevel)
	choice := ar6ChainChoice(t, key, append(good, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("cut off")})...),
		zap.New(core), time.Now)
	conn := ar6PinnedClient(t, key, ar6Serve(t, choice))
	if got := ar6PeerCN(conn); got != "appcert" {
		t.Fatalf("served %q", got)
	}
	if warns := ar6WarnLines(logs); len(warns) != 1 || !strings.Contains(warns[0], "certificate 2") {
		t.Fatalf("the log does not say which certificate cannot be read: %v", warns)
	}
}
