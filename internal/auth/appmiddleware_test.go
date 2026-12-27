package auth

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"crypto/ecdsa"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

var fixedAppNow = time.Unix(1800000120, 0)

type fixedResolver struct{ signer common.Address }

func (r fixedResolver) Resolve(context.Context, string) (common.Address, []string, time.Time, error) {
	return r.signer, nil, fixedAppNow.Add(5 * time.Minute), nil
}

func fixedResolverFor(t *testing.T, key *ecKey) appauth.Resolver {
	return fixedResolver{signer: crypto.PubkeyToAddress(key.PublicKey)}
}

func appTestEngine(t *testing.T, resolver appauth.Resolver, trust func(string) bool) (*gin.Engine, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	r := gin.New()
	r.POST("/api/x", AppMiddleware(rdb, "provider-app", resolver, resolver, trust, func() time.Time { return fixedAppNow }), func(c *gin.Context) {
		payload, _ := c.Get("app_payload")
		raw, _ := payload.(json.RawMessage)
		c.JSON(http.StatusOK, gin.H{"app_id": c.GetString("app_id"), "payload": string(raw)})
	})
	return r, rdb
}

type appReq struct {
	method  string
	path    string
	body    []byte
	headers map[string]string
}

func doApp(t *testing.T, r *gin.Engine, req appReq) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	httpReq := httptest.NewRequest(req.method, req.path, strings.NewReader(string(req.body)))
	for k, v := range req.headers {
		httpReq.Header.Set(k, v)
	}
	r.ServeHTTP(w, httpReq)
	return w
}

func mustSign(t *testing.T, key *ecKey, appID, audience, method, path string, body, payload []byte, now time.Time) map[string]string {
	t.Helper()
	hdr, err := appauth.Sign(key, appID, audience, method, path, body, payload, now)
	if err != nil {
		t.Fatal(err)
	}
	return hdr
}

func mustSignNonce(t *testing.T, key *ecKey, audience string, now time.Time, nonce string) map[string]string {
	t.Helper()
	hdr, err := appauth.SignWithNonce(key, "broker", audience, http.MethodPost, "/api/x", nil, nil, now, nonce)
	if err != nil {
		t.Fatal(err)
	}
	return hdr
}

func tamper(t *testing.T, hdr map[string]string, kind string) map[string]string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(hdr[appauth.MessageHeader])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m[kind] = "tampered"
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for k, v := range hdr {
		out[k] = v
	}
	out[appauth.MessageHeader] = base64.StdEncoding.EncodeToString(b)
	return out
}

func withWalletHeader(hdr map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range hdr {
		out[k] = v
	}
	out["X-Wallet-Address"] = "0xW"
	return out
}

func trustBroker(id string) bool { return id == "broker" }

type ecKey = ecdsa.PrivateKey

func TestAppMiddlewareAcceptsValidRequest(t *testing.T) {
	key, _ := crypto.GenerateKey()
	resolver := fixedResolverFor(t, key)
	r, _ := appTestEngine(t, resolver, trustBroker)
	hdr := mustSign(t, key, "broker", "provider-app", http.MethodPost, "/api/x", []byte(`{"a":1}`), json.RawMessage(`{"account_id":"acc"}`), fixedAppNow)
	w := doApp(t, r, appReq{http.MethodPost, "/api/x", []byte(`{"a":1}`), hdr})
	if w.Code != http.StatusOK {
		t.Fatalf("valid app request refused: %d %s", w.Code, w.Body.String())
	}
	var out map[string]any
	json.Unmarshal(w.Body.Bytes(), &out) //nolint:errcheck
	if out["app_id"] != "broker" {
		t.Errorf("app_id context: %v", out["app_id"])
	}
	if !strings.Contains(out["payload"].(string), "account_id") {
		t.Errorf("payload context: %v", out["payload"])
	}
}

func TestAppMiddlewareRefusals(t *testing.T) {
	key, _ := crypto.GenerateKey()
	resolver := fixedResolverFor(t, key)
	otherKey, _ := crypto.GenerateKey()
	nonce, _ := appauth.NewNonce()

	cases := []struct {
		name string
		req  appReq
		want int
	}{
		{
			name: "both header sets",
			req:  appReq{http.MethodPost, "/api/x", nil, withWalletHeader(mustSign(t, key, "broker", "provider-app", http.MethodPost, "/api/x", nil, nil, fixedAppNow))},
			want: http.StatusBadRequest,
		},
		{
			name: "wrong type",
			req:  appReq{http.MethodPost, "/api/x", nil, tamper(t, mustSign(t, key, "broker", "provider-app", http.MethodPost, "/api/x", nil, nil, fixedAppNow), "type")},
			want: http.StatusUnauthorized,
		},
		{
			name: "wrong audience",
			req:  appReq{http.MethodPost, "/api/x", nil, tamper(t, mustSign(t, key, "broker", "provider-app", http.MethodPost, "/api/x", nil, nil, fixedAppNow), "audience")},
			want: http.StatusUnauthorized,
		},
		{
			name: "wrong action",
			req:  appReq{http.MethodPost, "/api/x", nil, mustSign(t, key, "broker", "provider-app", http.MethodPost, "/api/other", nil, nil, fixedAppNow)},
			want: http.StatusUnauthorized,
		},
		{
			name: "body hash mismatch",
			req:  appReq{http.MethodPost, "/api/x", []byte(`{"a":1}`), mustSign(t, key, "broker", "provider-app", http.MethodPost, "/api/x", []byte(`{"a":2}`), nil, fixedAppNow)},
			want: http.StatusUnauthorized,
		},
		{
			name: "expired",
			req:  appReq{http.MethodPost, "/api/x", nil, mustSign(t, key, "broker", "provider-app", http.MethodPost, "/api/x", nil, nil, fixedAppNow.Add(-400*time.Second))},
			want: http.StatusUnauthorized,
		},
		{
			name: "too far ahead",
			req:  appReq{http.MethodPost, "/api/x", nil, mustSignNonce(t, key, "provider-app", fixedAppNow.Add(600*time.Second), nonce)},
			want: http.StatusUnauthorized,
		},
		{
			name: "untrusted app id",
			req:  appReq{http.MethodPost, "/api/x", nil, mustSign(t, key, "unknown-app", "provider-app", http.MethodPost, "/api/x", nil, nil, fixedAppNow)},
			want: http.StatusUnauthorized,
		},
		{
			name: "signer not the app signer",
			req:  appReq{http.MethodPost, "/api/x", nil, mustSign(t, otherKey, "broker", "provider-app", http.MethodPost, "/api/x", nil, nil, fixedAppNow)},
			want: http.StatusUnauthorized,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := appTestEngine(t, resolver, trustBroker)
			w := doApp(t, r, tc.req)
			if w.Code != tc.want {
				t.Errorf("got %d want %d (%s)", w.Code, tc.want, w.Body.String())
			}
		})
	}
}

type failingResolver struct{}

func (failingResolver) Resolve(context.Context, string) (common.Address, []string, time.Time, error) {
	return common.Address{}, nil, time.Time{}, errFailingResolver
}

var errFailingResolver = &staticErr{"resolver unreachable"}

type staticErr struct{ msg string }

func (e *staticErr) Error() string { return e.msg }

func TestAppMiddlewareResolverError(t *testing.T) {
	key, _ := crypto.GenerateKey()
	r, _ := appTestEngine(t, failingResolver{}, trustBroker)
	w := doApp(t, r, appReq{http.MethodPost, "/api/x", nil, mustSign(t, key, "broker", "provider-app", http.MethodPost, "/api/x", nil, nil, fixedAppNow)})
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("resolver error must be 503, got %d", w.Code)
	}
}

func TestAppMiddlewareReplayedNonce(t *testing.T) {
	key, _ := crypto.GenerateKey()
	resolver := fixedResolverFor(t, key)
	r, _ := appTestEngine(t, resolver, trustBroker)
	nonce, _ := appauth.NewNonce()
	hdr := mustSignNonce(t, key, "provider-app", fixedAppNow, nonce)
	if w := doApp(t, r, appReq{http.MethodPost, "/api/x", nil, hdr}); w.Code != http.StatusOK {
		t.Fatalf("first use refused: %d", w.Code)
	}
	if w := doApp(t, r, appReq{http.MethodPost, "/api/x", nil, hdr}); w.Code != http.StatusUnauthorized {
		t.Errorf("replay must be 401, got %d", w.Code)
	}
}

func TestAppMiddlewareRefusalLeavesNonceFresh(t *testing.T) {
	key, _ := crypto.GenerateKey()
	resolver := fixedResolverFor(t, key)
	r, rdb := appTestEngine(t, resolver, trustBroker)
	nonce, _ := appauth.NewNonce()
	refused := mustSignNonce(t, key, "wrong-audience", fixedAppNow, nonce)
	w := doApp(t, r, appReq{http.MethodPost, "/api/x", nil, refused})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("wanted refusal, got %d", w.Code)
	}
	if rdb.Exists(context.Background(), "auth:appnonce:"+nonce).Val() != 0 {
		t.Error("refused request consumed its nonce")
	}
	if w := doApp(t, r, appReq{http.MethodPost, "/api/x", nil, mustSignNonce(t, key, "provider-app", fixedAppNow, nonce)}); w.Code != http.StatusOK {
		t.Errorf("nonce was consumed by the refused request: %d", w.Code)
	}
}

func TestAppMiddlewareSeparateNonceStoreFromWallet(t *testing.T) {
	key, _ := crypto.GenerateKey()
	resolver := fixedResolverFor(t, key)
	r, rdb := appTestEngine(t, resolver, trustBroker)
	nonce, _ := appauth.NewNonce()
	if err := rdb.Set(context.Background(), "auth:nonce:"+nonce, "1", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if w := doApp(t, r, appReq{http.MethodPost, "/api/x", nil, mustSignNonce(t, key, "provider-app", fixedAppNow, nonce)}); w.Code != http.StatusOK {
		t.Errorf("wallet nonce collision must not refuse an app request: %d %s", w.Code, w.Body.String())
	}
}

func TestAppMiddlewarePassthroughWithoutAppHeaders(t *testing.T) {
	resolver := fixedResolver{}
	r, _ := appTestEngine(t, resolver, nil)
	if w := doApp(t, r, appReq{http.MethodPost, "/api/x", nil, nil}); w.Code != http.StatusOK {
		t.Fatalf("request without app headers must pass through, got %d", w.Code)
	}
}
func TestAppOrWalletMiddleware(t *testing.T) {
	key, _ := crypto.GenerateKey()
	resolver := fixedResolverFor(t, key)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	wallet := MiddlewareWithOptions(rdb, Options{})
	engine := gin.New()
	engine.POST("/api/x", AppOrWalletMiddleware(wallet, rdb, "provider-app", resolver, resolver, trustBroker, func() time.Time { return fixedAppNow }), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"wallet": c.GetString("wallet_address"), "app": c.GetString("app_id")})
	})

	appHdr := mustSign(t, key, "broker", "provider-app", http.MethodPost, "/api/x", nil, nil, fixedAppNow)
	if w := doApp(t, engine, appReq{http.MethodPost, "/api/x", nil, appHdr}); w.Code != http.StatusOK {
		t.Errorf("app request must not fall through to the wallet middleware: %d %s", w.Code, w.Body.String())
	}
	if w := doApp(t, engine, appReq{http.MethodPost, "/api/x", nil, withWalletHeader(appHdr)}); w.Code != http.StatusBadRequest {
		t.Errorf("mixed headers must be 400, got %d", w.Code)
	}
	if w := doApp(t, engine, appReq{http.MethodPost, "/api/x", nil, nil}); w.Code != http.StatusUnauthorized {
		t.Errorf("a request with neither auth kind must reach the wallet middleware and be refused there, got %d", w.Code)
	}
}

func TestAppOrWallet_FailingResolverDoesNotAffectWalletRequests(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	wallet := MiddlewareWithOptions(rdb, Options{})
	resolver := failingResolver{}
	engine := gin.New()
	engine.POST("/api/x", AppOrWalletMiddleware(wallet, rdb, "provider-app", resolver, resolver, trustBroker, func() time.Time { return time.Now() }), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"wallet": c.GetString("wallet_address")})
	})

	key, _ := crypto.GenerateKey()
	addr := crypto.PubkeyToAddress(key.PublicKey)
	sr := SignedRequest{Action: "POST:/api/x", ExpiresAt: time.Now().Add(2 * time.Minute).Unix(), Nonce: "abcdefabcdef", Payload: json.RawMessage(`{}`)}
	msgBytes, _ := json.Marshal(sr)
	hash := HashMessage(msgBytes)
	sig, _ := crypto.Sign(hash, key)
	if sig[64] < 27 {
		sig[64] += 27
	}
	req := httptest.NewRequest(http.MethodPost, "/api/x", nil)
	req.Header.Set("X-Wallet-Address", addr.Hex())
	req.Header.Set("X-Signed-Message", base64.StdEncoding.EncodeToString(msgBytes))
	req.Header.Set("X-Wallet-Signature", "0x"+hex.EncodeToString(sig))
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("a failing app resolver must not affect wallet requests, got %d %s", w.Code, w.Body.String())
	}
}

type countingReader struct {
	inner *strings.Reader
	reads int
}

func (cr *countingReader) Read(p []byte) (int, error) {
	cr.reads++
	return cr.inner.Read(p)
}

func TestAppMiddlewareUntrustedAppIDRefusedBeforeBodyRead(t *testing.T) {
	key, _ := crypto.GenerateKey()
	resolver := fixedResolverFor(t, key)
	r, _ := appTestEngine(t, resolver, trustBroker)
	hdr := mustSign(t, key, "untrusted-app", "provider-app", http.MethodPost, "/api/x", []byte(`{"a":1}`), nil, fixedAppNow)
	body := &countingReader{inner: strings.NewReader(`{"a":1}`)}
	httpReq := httptest.NewRequest(http.MethodPost, "/api/x", body)
	for k, v := range hdr {
		httpReq.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httpReq)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("untrusted app id must be 401, got %d", w.Code)
	}
	if body.reads != 0 {
		t.Errorf("an untrusted app id must be refused before the body is read (0 reads tolerated), saw %d reads", body.reads)
	}
}

func TestAppMiddlewareCapsTrustedBodyAtOneMiB(t *testing.T) {
	key, _ := crypto.GenerateKey()
	resolver := fixedResolverFor(t, key)
	r, _ := appTestEngine(t, resolver, trustBroker)
	big := make([]byte, 2<<20)
	for i := range big {
		big[i] = 'x'
	}
	hdr := mustSign(t, key, "broker", "provider-app", http.MethodPost, "/api/x", big, nil, fixedAppNow)
	w := doApp(t, r, appReq{http.MethodPost, "/api/x", big, hdr})
	if w.Code == http.StatusOK {
		t.Fatal("a body above the app middleware's cap must not pass verification")
	}
}

func TestAppMiddlewareTrustedBodyJustUnderCapPasses(t *testing.T) {
	key, _ := crypto.GenerateKey()
	resolver := fixedResolverFor(t, key)
	r, _ := appTestEngine(t, resolver, trustBroker)
	body := make([]byte, 1<<20)
	for i := range body {
		body[i] = 'x'
	}
	hdr := mustSign(t, key, "broker", "provider-app", http.MethodPost, "/api/x", body, nil, fixedAppNow)
	w := doApp(t, r, appReq{http.MethodPost, "/api/x", body, hdr})
	if w.Code != http.StatusOK {
		t.Fatalf("a 1 MiB body must still pass, got %d %s", w.Code, w.Body.String())
	}
}
