package acctbroker

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

func l3SignedHeaders(t *testing.T, f *userFixture, method, path string, body []byte, mutate func(map[string]any)) map[string]string {
	t.Helper()
	msg := map[string]any{
		"action":      method + ":" + path,
		"body_sha256": appauth.BodySum(body),
		"expires_at":  time.Unix(1800000000, 0).Add(5 * time.Minute).Unix(),
		"nonce":       fmt.Sprintf("%064d", userNonceSeq.Add(1)),
		"payload":     map[string]any{},
		"provider":    strings.ToLower(f.br.SignerAddress.Hex()),
	}
	if mutate != nil {
		mutate(msg)
	}
	rawMsg, _ := json.Marshal(msg)
	sig, err := crypto.Sign(appauth.HashMessage(rawMsg), f.key)
	if err != nil {
		t.Fatal(err)
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	return map[string]string{
		"X-Wallet-Address":   f.addr,
		"X-Signed-Message":   base64.StdEncoding.EncodeToString(rawMsg),
		"X-Wallet-Signature": hex.EncodeToString(sig),
	}
}

func TestL3UserAuthTableThroughTheHandler(t *testing.T) {
	cases := []struct {
		name        string
		wantPass    bool
		mutate      func(map[string]any)
		rewriteBody func([]byte) []byte
	}{
		{name: "a signed create passes", wantPass: true},
		{name: "a message without its body's hash",
			mutate: func(m map[string]any) { delete(m, "body_sha256") }},
		{name: "a signature for one path works on another",
			mutate: func(m map[string]any) { m["action"] = "GET:/api/sandbox" }},
		{name: "a message signed for a provider works at the broker",
			mutate: func(m map[string]any) { m["provider"] = "prov-1" }},
		{name: "an expired message",
			mutate: func(m map[string]any) { m["expires_at"] = time.Unix(1800000000, 0).Unix() - 1 }},
		{name: "a message that is valid for days",
			mutate: func(m map[string]any) { m["expires_at"] = time.Unix(1800000000, 0).Add(24 * time.Hour).Unix() }},
		{name: "the body can be changed after signing",
			rewriteBody: func(in []byte) []byte {
				rewritten := map[string]any{"snapshot": "agentdna-base", "name": "agent-2"}
				raw, _ := json.Marshal(rewritten)
				return raw
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
			signed := createBody(f, nil)
			sent := signed
			if tc.rewriteBody != nil {
				sent = tc.rewriteBody(signed)
			}
			hdr := l3SignedHeaders(t, f, http.MethodPost, "/api/sandbox", signed, tc.mutate)
			code, body := f.call(t, http.MethodPost, "/api/sandbox", sent, hdr)
			if tc.wantPass {
				if code != http.StatusOK {
					t.Fatalf("the signed create was refused: %d %s", code, body)
				}
				if got := f.prov1.creates.Load(); got != 1 {
					t.Fatalf("the good create reached the provider %d times, want 1", got)
				}
				return
			}
			if code != http.StatusUnauthorized {
				t.Fatalf("a tampered create passed: %d %s", code, body)
			}
			if got := f.prov1.creates.Load() + f.prov2.creates.Load(); got != 0 {
				t.Fatalf("a tampered create reached a provider %d times", got)
			}
			var m map[string]any
			if err := json.Unmarshal(body, &m); err != nil || m["error"] != "unauthorized" {
				t.Fatalf("body = %s, want unauthorized", body)
			}
			orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
			if err != nil {
				t.Fatal(err)
			}
			if len(orders) != 0 {
				t.Fatalf("a refused create placed %d orders", len(orders))
			}
		})
	}
}
