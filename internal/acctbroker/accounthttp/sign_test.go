package accounthttp

import (
	"bytes"
	"net/http"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

const signedTextVector = "0g-account|POST|/v1/x?y=1|1800000000|" +
	"015abd7f5cc57a2dd94b7590f04ad8084273905ee33ec5cebeae62276a97f862"

func TestSigningStringMatchesTheService(t *testing.T) {
	got := signingString(http.MethodPost, "/v1/x?y=1", 1800000000, []byte(`{"a":1}`))
	if got != signedTextVector {
		t.Fatalf("signing string %q, want %q", got, signedTextVector)
	}
	empty := signingString(http.MethodGet, "/v1/x?y=1", 1800000000, nil)
	want := "0g-account|GET|/v1/x?y=1|1800000000|e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if empty != want {
		t.Fatalf("signing string of an empty body %q, want %q", empty, want)
	}
}

func TestSignRequestHeadersAndRecovery(t *testing.T) {
	key := testKey(t)
	req, err := http.NewRequest(http.MethodPost, "https://account.example/v1/x?y=1",
		bytes.NewReader([]byte(`{"a":1}`)))
	if err != nil {
		t.Fatal(err)
	}
	if err := signRequest(req, key, []byte(`{"a":1}`), time.Unix(1800000000, 0).UTC()); err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get(timestampHeader); got != "1800000000" {
		t.Fatalf("timestamp header %q", got)
	}
	sig := req.Header.Get(signatureHeader)
	if len(sig) != 132 || sig[:2] != "0x" {
		t.Fatalf("signature is not 0x and 65 bytes in hex: %q", sig)
	}
	v := sig[128:]
	if v != "1b" && v != "1c" {
		t.Fatalf("signature's v is %q, want 27 or 28", v)
	}
	raw, err := hexSig(sig)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := appauth.Recover([]byte(signedTextVector), raw)
	if err != nil {
		t.Fatal(err)
	}
	if addr != crypto.PubkeyToAddress(key.PublicKey) {
		t.Fatalf("recovered %s, want the signing key's address %s", addr, crypto.PubkeyToAddress(key.PublicKey))
	}
}
