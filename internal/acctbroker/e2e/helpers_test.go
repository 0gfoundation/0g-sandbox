package e2e_test

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

const testRegistryAddr = "0x1234567890123456789012345678901234567890"

func (e *env) signUserHeaders(method, path string, body []byte) (map[string]string, error) {
	msg := map[string]any{
		"action":      method + ":" + path,
		"body_sha256": appauth.BodySum(body),
		"expires_at":  e.clock.Now().Add(2 * time.Minute).Unix(),
		"nonce":       uuid.NewString(),
		"payload":     map[string]any{},
		"provider":    strings.ToLower(crypto.PubkeyToAddress(e.brokerKey.PublicKey).Hex()),
	}
	rawMsg, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	sig, err := crypto.Sign(appauth.HashMessage(rawMsg), e.private.userKey)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"X-Wallet-Address":   strings.ToLower(crypto.PubkeyToAddress(e.private.userKey.PublicKey).Hex()),
		"X-Signed-Message":   base64.StdEncoding.EncodeToString(rawMsg),
		"X-Wallet-Signature": hex.EncodeToString(sig),
	}, nil
}

func (e *env) userDo(t *testing.T, method, path string, body []byte) (int, []byte) {
	t.Helper()
	hdr, err := e.signUserHeaders(method, path, body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(method, e.brokerURL()+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return 0, []byte(err.Error())
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func (e *env) signUserAs(key *ecdsa.PrivateKey, method, path string, body []byte) (map[string]string, error) {
	msg := map[string]any{
		"action":      method + ":" + path,
		"body_sha256": appauth.BodySum(body),
		"expires_at":  e.clock.Now().Add(2 * time.Minute).Unix(),
		"nonce":       uuid.NewString(),
		"payload":     map[string]any{},
		"provider":    strings.ToLower(crypto.PubkeyToAddress(e.brokerKey.PublicKey).Hex()),
	}
	rawMsg, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	sig, err := crypto.Sign(appauth.HashMessage(rawMsg), key)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"X-Wallet-Address":   strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex()),
		"X-Signed-Message":   base64.StdEncoding.EncodeToString(rawMsg),
		"X-Wallet-Signature": hex.EncodeToString(sig),
	}, nil
}

func (e *env) walletDo(t *testing.T, key *ecdsa.PrivateKey, method, path string, body []byte) (int, []byte) {
	t.Helper()
	hdr, err := e.signUserAs(key, method, path, body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(method, e.providerURL()+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func (e *env) agentDo(t *testing.T, method, path string, body, payload []byte) (int, []byte) {
	t.Helper()
	hdr, err := appauth.Sign(e.brokerKey, brokerApp, provApp, method, path, body, payload, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(method, e.providerURL()+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return 0, []byte(err.Error())
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func (e *env) ownerSig(body []byte) (string, error) {
	sig, err := crypto.Sign(appauth.HashMessage(body), e.private.ownerKey)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(sig), nil
}

func (e *env) submitListing(t *testing.T) {
	t.Helper()
	e.submitListingOf(t, provApp, e.providerURL(), e.rate, "1")
}

func (e *env) submitListingOf(t *testing.T, appID, url string, rate appauth.Rate, nonce string) {
	t.Helper()
	if err := e.brok.store.UpsertListing(t.Context(), &acctbroker.Listing{
		AppID: appID, URL: url, Registry: testRegistryAddr, ChainID: 16602,
		Owner: e.private.ownerAddr, Nonce: strings.Repeat("0", 32),
		ExpiresAt: e.clock.Now().Add(time.Hour).Unix(), State: acctbroker.ListingSuspended,
		BrokerAppID: brokerApp, FirstListedAt: e.clock.Now().Unix() - 3600,
		CreatedAt: e.clock.Now().Unix() - 3600, UpdatedAt: e.clock.Now().Unix() - 3600, Rate: rate,
	}); err != nil {
		t.Fatal(err)
	}
	listing := map[string]any{
		"app_id":     appID,
		"chain_id":   int64(16602),
		"expires_at": e.clock.Now().Add(2 * time.Minute).Unix(),
		"nonce":      strings.Repeat(nonce, 32),
		"payout":     "",
		"registry":   testRegistryAddr,
		"type":       "0g-sandbox-listing-v1",
		"url":        url,
	}
	raw, err := json.Marshal(listing)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := e.ownerSig(raw)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, e.brokerURL()+"/v1/listings", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Owner-Signature", sig)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("listing submit: %d %s", resp.StatusCode, body)
	}
}

func (e *env) establishAccountSandbox(t *testing.T) (string, string) {
	t.Helper()
	ctx := t.Context()
	orderID := uuid.NewString()
	o := &acctbroker.Order{
		ID: orderID, ProviderAppID: provApp,
		AccountID: acctID, PrincipalID: principalID, KeyID: e.private.userAddr,
		CPU: 2, MemGB: 4, DiskGB: 10, Rate: e.rate, State: acctbroker.OrderPlacing,
		CreatedAt: e.clock.Now().Unix(), UpdatedAt: e.clock.Now().Unix(),
	}
	if err := e.brok.store.CreateOrder(ctx, o); err != nil {
		t.Fatal(err)
	}
	code, raw, id := e.directCreate(t, orderID)
	if code != http.StatusOK || id == "" {
		t.Fatalf("direct create: %d %s", code, raw)
	}
	if err := e.brok.store.SetOrderOpen(ctx, orderID, id, 2, 4, 10, e.rate); err != nil {
		t.Fatal(err)
	}
	if err := e.brok.store.SetTripleVerdict(ctx, acctbroker.TripleVerdict{
		AccountID: acctID, PrincipalID: principalID, KeyID: e.private.userAddr,
		Serve: true, RefreshedAt: e.clock.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.prov.sampler.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	return orderID, id
}

func (e *env) directCreate(t *testing.T, orderID string) (int, []byte, string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"account_id":   acctID,
		"principal_id": principalID,
		"key_id":       e.private.userAddr,
		"order_id":     orderID,
		"rate":         e.rate,
	})
	if err != nil {
		t.Fatal(err)
	}
	return e.directCreate2(t, orderID, payload)
}

func (e *env) directCreate2(t *testing.T, orderID string, payloadJSON []byte) (int, []byte, string) {
	t.Helper()
	body := []byte(`{"snapshot":"snap-1"}`)
	code, raw := e.agentDo(t, http.MethodPost, "/api/sandbox", body, payloadJSON)
	var resp struct {
		ID string `json:"id"`
	}
	json.Unmarshal(raw, &resp)
	return code, raw, resp.ID
}
