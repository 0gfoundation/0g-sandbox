package main_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

func brokerTLSCert(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "broker"},
		NotBefore:   time.Now().Add(-time.Hour),
		NotAfter:    time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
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

func runUser(t *testing.T, args ...string) (string, error) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "user")
	if out, err := exec.Command("go", "build", "-o", bin, "../user").CombinedOutput(); err != nil {
		t.Fatalf("build the command line: %v\n%s", err, out)
	}
	cmd := exec.Command(bin, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestTheUserCommandLineReachesABrokerThroughItsPinnedTLSKey(t *testing.T) {
	cert, pin := brokerTLSCert(t)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/info":
			w.Write([]byte(`{"provider_address":"0x47a8C0Ca5cCEC440b17fd859Dee6a72438aCc31e"}`))
		case "/api/sandbox":
			w.Write([]byte(`[{"id":"sbx-e2e","state":"started"}]`))
		}
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()
	userKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := hex.EncodeToString(crypto.FromECDSA(userKey))

	out, err := runUser(t, "list", "--api", srv.URL, "--key", key, "--tls-pin", "0x"+pin)
	if err != nil || !strings.Contains(out, "sbx-e2e") {
		t.Fatalf("list with the right pin: %v\n%s", err, out)
	}

	_, other := brokerTLSCert(t)
	out, err = runUser(t, "list", "--api", srv.URL, "--key", key, "--tls-pin", other)
	if err == nil || !strings.Contains(out, "the server's TLS key is not the pinned one") {
		t.Fatalf("list with a wrong pin said: %v\n%s", err, out)
	}

	out, err = runUser(t, "list", "--api", srv.URL, "--key", key)
	if err == nil || !strings.Contains(out, "--tls-pin") {
		t.Fatalf("list without a pin did not explain the flag: %v\n%s", err, out)
	}
}


func TestTheUserCommandLineWorksWithTheBroker(t *testing.T) {
	w := newWorld(t)
	bin := filepath.Join(t.TempDir(), "user")
	if out, err := exec.Command("go", "build", "-o", bin, "../user").CombinedOutput(); err != nil {
		t.Fatalf("build the command line: %v\n%s", err, out)
	}
	for _, step := range []struct {
		args []string
		says string
	}{
		{args: []string{"create", "--snapshot", "agentdna-base", "--name", "agent-1"}, says: "sbx-e2e"},
		{args: []string{"list"}, says: "sbx-e2e"},
		{args: []string{"stop", "--id", "sbx-e2e"}, says: "Stopped"},
		{args: []string{"start", "--id", "sbx-e2e"}, says: "sbx-e2e"},
		{args: []string{"delete", "--id", "sbx-e2e"}, says: "Deleted"},
		{args: []string{"list"}, says: "No sandboxes."},
	} {
		args := append(step.args, "--api", w.url, "--key", hex.EncodeToString(crypto.FromECDSA(w.userKey)))
		out, err := exec.Command(bin, args...).CombinedOutput()
		if err != nil || !strings.Contains(string(out), step.says) {
			t.Fatalf("user %s: %v\n%s", step.args[0], err, out)
		}
	}
}
