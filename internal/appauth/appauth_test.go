package appauth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type memNonces struct {
	used  map[string]bool
	calls int
}

func (m *memNonces) Use(ctx context.Context, nonce string, until time.Time) (bool, error) {
	m.calls++
	if m.used[nonce] {
		return false, nil
	}
	m.used[nonce] = true
	return true, nil
}

type testEnv struct {
	key      *ecdsa.PrivateKey
	appID    string
	resolver Resolver
	nonces   *memNonces
	now      time.Time
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := crypto.PubkeyToAddress(key.PublicKey)
	res, err := NewStaticResolver("app-1=" + addr.Hex())
	if err != nil {
		t.Fatal(err)
	}
	return &testEnv{key: key, appID: "app-1", resolver: res, nonces: &memNonces{used: map[string]bool{}}, now: time.Now()}
}

func (e *testEnv) sign(t *testing.T, audience, method, pathAndQuery string, body, payload []byte, at time.Time) map[string]string {
	t.Helper()
	h, err := Sign(e.key, e.appID, audience, method, pathAndQuery, body, payload, at)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (e *testEnv) request(t *testing.T, headers map[string]string, method, pathAndQuery string, body []byte) *http.Request {
	t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://callee"+pathAndQuery, rd)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req
}

func TestSignThenVerify(t *testing.T) {
	e := newEnv(t)
	body := []byte(`{"a":1}`)
	payload := []byte(`{"account_id":"acc"}`)
	h := e.sign(t, "app-2", "POST", "/api/sandbox?x=1", body, payload, e.now)
	req := e.request(t, h, "POST", "/api/sandbox?x=1", body)
	appID, gotPayload, err := Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if appID != "app-1" {
		t.Fatalf("appID = %q", appID)
	}
	if string(gotPayload) != string(payload) {
		t.Fatalf("payload = %s", gotPayload)
	}
}

func TestVerifyMixedAuthKinds(t *testing.T) {
	e := newEnv(t)
	h := e.sign(t, "app-2", "GET", "/api/sandbox", nil, nil, e.now)
	h["X-Wallet-Address"] = "0xabc"
	req := e.request(t, h, "GET", "/api/sandbox", nil)
	_, _, err := Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrMixedAuth) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyMissingHeaders(t *testing.T) {
	e := newEnv(t)
	req := e.request(t, map[string]string{}, "GET", "/api/sandbox", nil)
	_, _, err := Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrMissingHeaders) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyBadEncoding(t *testing.T) {
	e := newEnv(t)
	req := e.request(t, map[string]string{"X-App-Id": "app-1", "X-App-Signed-Message": "!!!", "X-App-Signature": "00"}, "GET", "/api/sandbox", nil)
	_, _, err := Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrBadEncoding) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyBadJSON(t *testing.T) {
	e := newEnv(t)
	req := e.request(t, map[string]string{"X-App-Id": "app-1", "X-App-Signed-Message": base64.StdEncoding.EncodeToString([]byte("{")), "X-App-Signature": "00"}, "GET", "/api/sandbox", nil)
	_, _, err := Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrBadJSON) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyUnknownField(t *testing.T) {
	e := newEnv(t)
	raw := `{"action":"GET:/api/sandbox","audience":"app-2","body_sha256":"` + hex.EncodeToString(make([]byte, 32)) + `","expires_at":` + itoa(e.now.Unix()+60) + `,"nonce":"` + nonce32 + `","payload":{},"type":"` + TypeV1 + `","extra":1}`
	h := map[string]string{"X-App-Id": "app-1", "X-App-Signed-Message": base64.StdEncoding.EncodeToString([]byte(raw)), "X-App-Signature": "00"}
	req := e.request(t, h, "GET", "/api/sandbox", nil)
	_, _, err := Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrBadJSON) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyWrongType(t *testing.T) {
	e := newEnv(t)
	h := e.sign(t, "app-2", "GET", "/api/sandbox", nil, nil, e.now)
	raw := bytes.Replace(signBytes(t, h), []byte(`"`+TypeV1+`"`), []byte(`"other"`), 1)
	h2 := map[string]string{"X-App-Id": "app-1", "X-App-Signed-Message": base64.StdEncoding.EncodeToString(raw), "X-App-Signature": h["X-App-Signature"]}
	req := e.request(t, h2, "GET", "/api/sandbox", nil)
	_, _, err := Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrWrongType) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyWrongAudience(t *testing.T) {
	e := newEnv(t)
	h := e.sign(t, "app-3", "GET", "/api/sandbox", nil, nil, e.now)
	req := e.request(t, h, "GET", "/api/sandbox", nil)
	_, _, err := Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrWrongAudience) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyWrongAction(t *testing.T) {
	e := newEnv(t)
	h := e.sign(t, "app-2", "POST", "/api/sandbox", nil, nil, e.now)
	req := e.request(t, h, "GET", "/api/sandbox", nil)
	_, _, err := Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrWrongAction) {
		t.Fatalf("err = %v", err)
	}
}

type bodyThatMustNotBeRead struct{ t *testing.T }

func (b bodyThatMustNotBeRead) Read([]byte) (int, error) {
	b.t.Error("the body was read")
	return 0, io.EOF
}

func TestABodyIsReadOnlyForACallerThatCanSign(t *testing.T) {
	e := newEnv(t)
	stranger, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	own, body := e.key, []byte(`{"a":1}`)
	all := func(string) bool { return true }
	for _, c := range []struct {
		name    string
		key     *ecdsa.PrivateKey
		trust   func(string) bool
		at      time.Time
		want    error
		headers func(map[string]string)
	}{
		{name: "another key", key: stranger, trust: all, at: e.now, want: ErrSignerMismatch},
		{name: "an app that is not trusted", key: own, trust: func(string) bool { return false }, at: e.now, want: ErrUntrustedApp},
		{name: "an old message", key: own, trust: all, at: e.now.Add(-time.Hour), want: ErrExpired},
		{name: "a signature that is none", key: own, trust: all, at: e.now, want: ErrBadSignature,
			headers: func(h map[string]string) { h[SignatureHeader] = "0xzz" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e.key = c.key
			h := e.sign(t, "app-2", "POST", "/api/toolbox/s/x", body, nil, c.at)
			if c.headers != nil {
				c.headers(h)
			}
			req := e.request(t, h, "POST", "/api/toolbox/s/x", nil)
			req.Body = io.NopCloser(bodyThatMustNotBeRead{t})
			if _, _, err := Verify(req, "app-2", c.trust, e.resolver, e.nonces, e.now); !isErr(t, err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
		})
	}
}

func TestVerifyBodyMismatch(t *testing.T) {
	e := newEnv(t)
	h := e.sign(t, "app-2", "POST", "/api/sandbox", []byte(`{"a":1}`), nil, e.now)
	req := e.request(t, h, "POST", "/api/sandbox", []byte(`{"a":2}`))
	_, _, err := Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrBodyMismatch) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyExpired(t *testing.T) {
	e := newEnv(t)
	h := e.sign(t, "app-2", "GET", "/api/sandbox", nil, nil, e.now.Add(-420*time.Second))
	req := e.request(t, h, "GET", "/api/sandbox", nil)
	_, _, err := Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrExpired) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyTooFarFuture(t *testing.T) {
	e := newEnv(t)
	h := e.sign(t, "app-2", "GET", "/api/sandbox", nil, nil, e.now.Add(301*time.Second))
	req := e.request(t, h, "GET", "/api/sandbox", nil)
	_, _, err := Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrTooFarFuture) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyUntrustedApp(t *testing.T) {
	e := newEnv(t)
	h := e.sign(t, "app-2", "GET", "/api/sandbox", nil, nil, e.now)
	req := e.request(t, h, "GET", "/api/sandbox", nil)
	_, _, err := Verify(req, "app-2", func(string) bool { return false }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrUntrustedApp) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyBadSignature(t *testing.T) {
	e := newEnv(t)
	h := e.sign(t, "app-2", "GET", "/api/sandbox", nil, nil, e.now)
	h["X-App-Signature"] = "00"
	req := e.request(t, h, "GET", "/api/sandbox", nil)
	_, _, err := Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrBadSignature) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifySignerMismatch(t *testing.T) {
	e := newEnv(t)
	other, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	h := e.sign(t, "app-2", "GET", "/api/sandbox", nil, nil, e.now)
	h2, err := Sign(other, "app-1", "app-2", "GET", "/api/sandbox", nil, nil, e.now)
	if err != nil {
		t.Fatal(err)
	}
	h["X-App-Signature"] = h2["X-App-Signature"]
	req := e.request(t, h, "GET", "/api/sandbox", nil)
	_, _, err = Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrSignerMismatch) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyResolverError(t *testing.T) {
	e := newEnv(t)
	h := e.sign(t, "app-2", "GET", "/api/sandbox", nil, nil, e.now)
	req := e.request(t, h, "GET", "/api/sandbox", nil)
	_, _, err := Verify(req, "app-2", func(string) bool { return true }, failingResolver{}, e.nonces, e.now)
	if !isErr(t, err, ErrResolve) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyNonceSeen(t *testing.T) {
	e := newEnv(t)
	h := e.sign(t, "app-2", "GET", "/api/sandbox", nil, nil, e.now)
	req := e.request(t, h, "GET", "/api/sandbox", nil)
	if _, _, err := Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now); err != nil {
		t.Fatal(err)
	}
	req2 := e.request(t, h, "GET", "/api/sandbox", nil)
	_, _, err := Verify(req2, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrNonceSeen) {
		t.Fatalf("err = %v", err)
	}
}

func TestRefusalLeavesNonceFresh(t *testing.T) {
	e := newEnv(t)
	h := e.sign(t, "app-3", "GET", "/api/sandbox", nil, nil, e.now)
	req := e.request(t, h, "GET", "/api/sandbox", nil)
	_, _, err := Verify(req, "app-2", func(string) bool { return true }, e.resolver, e.nonces, e.now)
	if !isErr(t, err, ErrWrongAudience) {
		t.Fatalf("err = %v", err)
	}
	if e.nonces.calls != 0 {
		t.Fatalf("nonce used on refusal: %d calls", e.nonces.calls)
	}
}

const nonce32 = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

func TestGoldenMessage(t *testing.T) {
	key, err := crypto.HexToECDSA("8a2b5c1d4e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f809")
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"cpu":2}`)
	payload := []byte(`{"account_id":"acc-1"}`)
	now := time.Unix(1700000000, 0)
	h, err := Sign(key, "app-1", "app-2", "POST", "/api/sandbox?x=1", body, payload, now)
	if err != nil {
		t.Fatal(err)
	}
	var m Message
	if err := json.Unmarshal(signBytes(t, h), &m); err != nil {
		t.Fatal(err)
	}
	m.Nonce = nonce32
	b := Marshal(&m)
	want := `{"action":"POST:/api/sandbox?x=1","audience":"app-2","body_sha256":"` + bodySHA(t, body) + `","expires_at":1700000120,"nonce":"` + nonce32 + `","payload":{"account_id":"acc-1"},"type":"0g-app-request-v1"}`
	if string(b) != want {
		t.Fatalf("message bytes:\n got %s\nwant %s", b, want)
	}
	wantB64 := base64.StdEncoding.EncodeToString([]byte(want))
	h2, err := SignWithNonce(key, "app-1", "app-2", "POST", "/api/sandbox?x=1", body, payload, now, nonce32)
	if err != nil {
		t.Fatal(err)
	}
	if h2["X-App-Signed-Message"] != wantB64 {
		t.Fatalf("base64:\n got %s\nwant %s", h2["X-App-Signed-Message"], wantB64)
	}
	sig := signEIP191(t, key, []byte(want))
	if h2["X-App-Signature"] != hex.EncodeToString(sig) {
		t.Fatalf("signature mismatch")
	}
}

func TestAmountHalfAwayFromZero(t *testing.T) {
	cases := []struct{ q, r, want int64 }{
		{1, 500000, 1},
		{3, 500000, 2},
		{-1, 500000, -1},
		{1, 499999, 0},
		{2, 750000, 2},
		{1000000, 123, 123},
	}
	for _, c := range cases {
		if got := Amount(c.q, c.r); got != c.want {
			t.Fatalf("Amount(%d,%d) = %d, want %d", c.q, c.r, got, c.want)
		}
	}
}

func TestWindowQuantities(t *testing.T) {
	c, m, d := WindowQuantities(2, 4, 10, 45, true)
	if c != 2*45*1000 || m != 4*45*1000 || d != 10*1000 {
		t.Fatalf("got %d %d %d", c, m, d)
	}
	c, m, d = WindowQuantities(2, 4, 10, 0, false)
	if c != 0 || m != 0 || d != 0 {
		t.Fatalf("absent: got %d %d %d", c, m, d)
	}
	c, m, d = WindowQuantities(2, 4, 10, 60, false)
	if c != 120000 || m != 240000 || d != 0 {
		t.Fatalf("absent disk-only: got %d %d %d", c, m, d)
	}
}

func TestPrecheckCost(t *testing.T) {
	rate := Rate{CPUKSecMicros: 1000000, MemGBKSecMicros: 2000000, DiskGBKMinMicros: 3000000}
	cost := PrecheckCost(2, 4, 10, &rate)
	if cost <= 0 {
		t.Fatalf("cost = %d", cost)
	}
}

func isErr(t *testing.T, err error, target error) bool {
	t.Helper()
	return err != nil && errors.Is(err, target)
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func signBytes(t *testing.T, h map[string]string) []byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(h["X-App-Signed-Message"])
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func bodySHA(t *testing.T, body []byte) string {
	t.Helper()
	return BodySum(body)
}

func signEIP191(t *testing.T, key *ecdsa.PrivateKey, msg []byte) []byte {
	t.Helper()
	sig, err := crypto.Sign(HashMessage(msg), key)
	if err != nil {
		t.Fatal(err)
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	return sig
}

type failingResolver struct{}

func (failingResolver) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	return common.Address{}, nil, time.Time{}, errResolve
}

var errResolve = &simpleErr{"resolve failed"}

type simpleErr struct{ s string }

func (e *simpleErr) Error() string { return e.s }

func TestSignedRequestSurvivesClockSkew(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	callee := time.Unix(1700000000, 0)
	for _, tc := range []struct {
		name string
		skew time.Duration
		want error
	}{
		{"caller 179 s ahead", 179 * time.Second, nil},
		{"caller 119 s behind", -119 * time.Second, nil},
		{"caller 181 s ahead", 181 * time.Second, ErrTooFarFuture},
		{"caller 120 s behind", -120 * time.Second, ErrExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hdrs, err := Sign(key, "caller", "callee", http.MethodPost, "/v1/usage", []byte("{}"), nil, callee.Add(tc.skew))
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader("{}"))
			for k, v := range hdrs {
				req.Header.Set(k, v)
			}
			resolver := &skewResolver{signer: crypto.PubkeyToAddress(key.PublicKey)}
			_, _, err = Verify(req, "callee", func(string) bool { return true }, resolver, &skewNonces{}, callee)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

type skewResolver struct{ signer common.Address }

func (r *skewResolver) Resolve(context.Context, string) (common.Address, []string, time.Time, error) {
	return r.signer, nil, time.Unix(1<<40, 0), nil
}

type skewNonces struct{}

func (skewNonces) Use(context.Context, string, time.Time) (bool, error) { return true, nil }
