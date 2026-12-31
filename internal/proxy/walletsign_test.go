package proxy

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/auth"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
)

var walletNonceCounter atomic.Int64

func walletHeaders(t *testing.T, key *ecKey, method, path string) map[string]string {
	t.Helper()
	msg, err := json.Marshal(auth.SignedRequest{
		Action:    method + ":" + path,
		ExpiresAt: time.Now().Add(300 * time.Second).Unix(),
		Nonce:     fmt.Sprintf("sep-%d-%d", time.Now().UnixNano(), walletNonceCounter.Add(1)),
		Payload:   json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	sig, err := crypto.Sign(auth.HashMessage(msg), key)
	if err != nil {
		t.Fatal(err)
	}
	sig[64] += 27
	return map[string]string{
		"X-Wallet-Address":   crypto.PubkeyToAddress(key.PublicKey).Hex(),
		"X-Signed-Message":   base64.StdEncoding.EncodeToString(msg),
		"X-Wallet-Signature": "0x" + hex.EncodeToString(sig),
	}
}

func doWalletRequest(t *testing.T, r *gin.Engine, key *ecKey, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, nil)
	for k, v := range walletHeaders(t, key, method, path) {
		req.Header.Set(k, v)
	}
	r.ServeHTTP(w, req)
	return w
}

func doSignedWalletBody(t *testing.T, r *gin.Engine, key *ecKey, method, path string, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range walletHeaders(t, key, method, path) {
		req.Header.Set(k, v)
	}
	r.ServeHTTP(w, req)
	return w
}
