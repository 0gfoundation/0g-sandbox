package auth

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

func TestMiddleware_SetsSignedRequestInContext(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	r := gin.New()
	r.POST("/test", Middleware(rdb), func(c *gin.Context) {
		sr, ok := c.Get("signed_request")
		if !ok {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "signed_request not set"})
			return
		}
		req, ok := sr.(SignedRequest)
		if !ok {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "wrong type"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"action": req.Action, "resource_id": req.ResourceID})
	})

	privKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	walletAddr := crypto.PubkeyToAddress(privKey.PublicKey).Hex()

	sr := SignedRequest{
		Action:     "grant",
		ExpiresAt:  time.Now().Add(2 * time.Minute).Unix(),
		Nonce:      "nonce-signed-request-1",
		Payload:    json.RawMessage(`{"actions":["start","stop"],"valid_until":0}`),
		ResourceID: "0xgrantee",
	}
	msgBytes, _ := json.Marshal(sr)
	msgB64 := base64.StdEncoding.EncodeToString(msgBytes)

	hash := HashMessage(msgBytes)
	sig, _ := crypto.Sign(hash, privKey)
	sig[64] += 27
	sigHex := "0x" + hex.EncodeToString(sig)

	req := httptest.NewRequest(http.MethodPost, "/test", nil)
	req.Header.Set("X-Wallet-Address", walletAddr)
	req.Header.Set("X-Signed-Message", msgB64)
	req.Header.Set("X-Wallet-Signature", sigHex)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp map[string]string
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["action"] != "grant" || resp["resource_id"] != "0xgrantee" {
		t.Errorf("signed_request not exposed with its fields: %v", resp)
	}
}
