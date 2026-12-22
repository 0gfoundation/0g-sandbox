package auth

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

func signedMessageHeaders(key *ecKey, raw []byte) (*http.Request, string) {
	sig, _ := crypto.Sign(HashMessage(raw), key)
	if sig[64] < 27 {
		sig[64] += 27
	}
	wallet := crypto.PubkeyToAddress(key.PublicKey).Hex()
	req := httptest.NewRequest(http.MethodDelete, "/api/sandbox/sb-1/force", nil)
	req.Header.Set("X-Wallet-Address", wallet)
	req.Header.Set("X-Signed-Message", base64.StdEncoding.EncodeToString(raw))
	req.Header.Set("X-Wallet-Signature", "0x"+hex.EncodeToString(sig))
	return req, wallet
}

func listingMessage(nonce string) []byte {
	return []byte(fmt.Sprintf(`{"type":"0g-sandbox-listing-v1","expires_at":%d,"nonce":"%s"}`, time.Now().Add(2*time.Minute).Unix(), nonce))
}

func listingMessageUpperType(nonce string) []byte {
	return []byte(fmt.Sprintf(`{"Type":"0g-sandbox-listing-v1","expires_at":%d,"nonce":"%s"}`, time.Now().Add(2*time.Minute).Unix(), nonce))
}

func clientMessage(t *testing.T, key *ecKey, nonce string) *http.Request {
	t.Helper()
	sr := SignedRequest{
		Action:     "DELETE:/api/sandbox/sb-1/force",
		ExpiresAt:  time.Now().Add(2 * time.Minute).Unix(),
		Nonce:      nonce,
		Payload:    json.RawMessage(`{}`),
		Provider:   testProvider,
		ResourceID: "sb-1",
	}
	raw, err := json.Marshal(sr)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := signedMessageHeaders(key, raw)
	return req
}

func forceDeleteEngine(t *testing.T, opts Options) (*gin.Engine, *redis.Client, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	r := gin.New()
	r.DELETE("/api/sandbox/:id/force", MiddlewareWithOptions(rdb, opts), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	return r, rdb, mr
}

func assertNotARequest(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("a signed message made for something else must answer 401, got %d %s", w.Code, w.Body.String())
	}
	var out map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["error"] != "signed message is not a request" {
		t.Errorf("body error: got %q want %q", out["error"], "signed message is not a request")
	}
}

func assertNonceUnused(t *testing.T, r *gin.Engine, rdb *redis.Client, key *ecKey, nonce, wallet string) {
	t.Helper()
	pattern := "nonce:" + strings.ToLower(wallet) + ":" + nonce
	if keys, _ := rdb.Keys(context.Background(), pattern).Result(); len(keys) != 0 {
		t.Fatalf("the refusal must not consume the nonce, found %v", keys)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, clientMessage(t, key, nonce))
	if w.Code != http.StatusOK {
		t.Fatalf("the nonce must still be usable by a real request, got %d %s", w.Code, w.Body.String())
	}
}

func TestMiddlewareSignedListingIsNotARequestStrictOff(t *testing.T) {
	key := newAppKey(t)
	r, rdb, _ := forceDeleteEngine(t, Options{ProviderAddress: testProvider})
	req, wallet := signedMessageHeaders(key, listingMessage("listingnonce00000000000000001"))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertNotARequest(t, w)
	assertNonceUnused(t, r, rdb, key, "listingnonce00000000000000001", wallet)
}

func TestMiddlewareSignedListingIsNotARequestStrictOn(t *testing.T) {
	key := newAppKey(t)
	r, rdb, _ := forceDeleteEngine(t, Options{ProviderAddress: testProvider, Strict: true})
	req, wallet := signedMessageHeaders(key, listingMessage("listingnonce00000000000000002"))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertNotARequest(t, w)
	assertNonceUnused(t, r, rdb, key, "listingnonce00000000000000002", wallet)
}

func TestMiddlewareOtherCaseTypeIsNotARequest(t *testing.T) {
	key := newAppKey(t)
	r, _, _ := forceDeleteEngine(t, Options{ProviderAddress: testProvider})
	req, _ := signedMessageHeaders(key, listingMessageUpperType("listingnonce00000000000000003"))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertNotARequest(t, w)
}

func TestMiddlewareClientMessagesStayAccepted(t *testing.T) {
	key := newAppKey(t)
	r, _, _ := forceDeleteEngine(t, Options{ProviderAddress: testProvider})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, clientMessage(t, key, "clientnonce00000000000000001"))
	if w.Code != http.StatusOK {
		t.Fatalf("a client's request message must stay accepted, got %d %s", w.Code, w.Body.String())
	}

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	r2 := gin.New()
	r2.DELETE("/api/sandbox/:id/force", MiddlewareWithOptions(rdb, Options{ProviderAddress: testProvider, Strict: true, RequireRequestBinding: true}), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	sr := SignedRequest{
		Action:     "DELETE:/api/sandbox/sb-1/force",
		BodySHA256: bodyHash(nil),
		ExpiresAt:  time.Now().Add(2 * time.Minute).Unix(),
		Nonce:      "clientnonce00000000000000002",
		Payload:    json.RawMessage(`{}`),
		Provider:   testProvider,
		ResourceID: "sb-1",
	}
	raw, _ := json.Marshal(sr)
	req, _ := signedMessageHeaders(key, raw)
	w2 := httptest.NewRecorder()
	r2.ServeHTTP(w2, req)
	if w2.Code != http.StatusOK {
		t.Fatalf("a fully bound client message must stay accepted, got %d %s", w2.Code, w2.Body.String())
	}
}
