package accounthttp

import (
	"crypto/ecdsa"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

func testKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func hexSig(s string) ([]byte, error) {
	raw, err := hex.DecodeString(s[2:])
	if err != nil || len(raw) != crypto.SignatureLength {
		return nil, errMalformedSignature
	}
	return raw, nil
}

type accountServer struct {
	*httptest.Server
	key *ecdsa.PrivateKey
}

func newAccountServer(t *testing.T, key *ecdsa.PrivateKey,
	serve func(w http.ResponseWriter, r *http.Request, body []byte)) *accountServer {
	t.Helper()
	s := &accountServer{key: key}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("the test server cannot read a request's body: %v", err)
			return
		}
		if !verifySignedRequest(t, r, body, key) {
			respondError(w, 401, "invalid_credential", "the test server did not accept the signature")
			return
		}
		serve(w, r, body)
	}))
	t.Cleanup(s.Close)
	return s
}

func verifySignedRequest(t *testing.T, r *http.Request, body []byte, key *ecdsa.PrivateKey) bool {
	t.Helper()
	stamp := r.Header.Get(timestampHeader)
	ts, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil {
		t.Errorf("a request carried %q as its timestamp", stamp)
		return false
	}
	raw, err := hexSig(r.Header.Get(signatureHeader))
	if err != nil {
		t.Errorf("a request's signature is not 65 bytes in hex")
		return false
	}
	addr, err := appauth.Recover([]byte(signingString(r.Method, r.URL.RequestURI(), ts, body)), raw)
	if err != nil {
		t.Errorf("recovering the signer of %s %s: %v", r.Method, r.URL.RequestURI(), err)
		return false
	}
	if addr != crypto.PubkeyToAddress(key.PublicKey) {
		t.Errorf("%s %s was signed by %s, want %s", r.Method, r.URL.RequestURI(), addr,
			crypto.PubkeyToAddress(key.PublicKey))
		return false
	}
	return true
}

func respondError(w http.ResponseWriter, status int, code, message string) {
	w.WriteHeader(status)
	w.Write([]byte(`{"error":{"code":"` + code + `","message":"` + message + `"}}`))
}
