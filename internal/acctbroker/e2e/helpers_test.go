package e2e_test

import (
	"bytes"
	"crypto/ecdsa"
	"database/sql"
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

func (e *env) brokerDo(t *testing.T, key *ecdsa.PrivateKey, method, path string, body []byte) (int, []byte) {
	t.Helper()
	hdr, err := e.signUserAs(key, method, path, body)
	if err != nil {
		t.Fatal(err)
	}
	return e.sendToBroker(t, method, path, hdr, body)
}

func (e *env) sendToBroker(t *testing.T, method, path string, hdr map[string]string, body []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, e.brokerURL()+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func (e *env) checkIn(t *testing.T, appID, url string, key *ecdsa.PrivateKey) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"url": url})
	if err != nil {
		t.Fatal(err)
	}
	hdr, err := appauth.Sign(key, appID, brokerApp, http.MethodPost, "/v1/checkin", body, json.RawMessage("{}"), e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	return e.sendToBroker(t, http.MethodPost, "/v1/checkin", hdr, body)
}

func (e *env) admit(t *testing.T, appID string) {
	t.Helper()
	code, raw := e.brokerDo(t, e.private.ownerKey, http.MethodPost, "/v1/admin/providers/"+appID+"/admit", []byte(`{"owner":"`+e.private.ownerAddr+`"}`))
	var got struct {
		State string `json:"state"`
	}
	if json.Unmarshal(raw, &got); code != http.StatusOK || got.State != "listed" {
		t.Fatalf("admit %s: %d %s", appID, code, raw)
	}
}

// join lets a provider in as a real one comes in, and as if that had been an hour ago:
// the scenarios report minutes from before their own start.
func (e *env) join(t *testing.T, appID, url string, key *ecdsa.PrivateKey) {
	t.Helper()
	code, raw := e.checkIn(t, appID, url, key)
	var got struct {
		State string `json:"state"`
	}
	if json.Unmarshal(raw, &got); code != http.StatusOK || got.State != "pending" {
		t.Fatalf("check-in of %s: %d %s, want pending", appID, code, raw)
	}
	e.admit(t, appID)
	db, err := sql.Open("sqlite", e.private.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, err := db.Exec(`UPDATE listings SET first_listed_at = first_listed_at - 3600 WHERE app_id = ? AND first_listed_at > 0`, appID)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("%s was let in without a time of its first listing", appID)
	}
}

func (e *env) submitListing(t *testing.T) {
	t.Helper()
	e.join(t, provApp, e.providerURL(), e.private.provKey)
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
	if err := e.brok.store.SetOrderOpen(ctx, orderID, id, 2, 4, 10, e.rate, time.Now().Unix()); err != nil {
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
