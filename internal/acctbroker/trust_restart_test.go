package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestTeeResolverExpiryIsIdentityExpiry(t *testing.T) {
	signer := common.HexToAddress("0x1234567890abcdef1234567890abcdef12345678")
	expires := time.Unix(1800000000, 0).UTC()
	tr := NewTeeResolver(16602, "0x1234567890123456789012345678901234567890")
	tr.resolve = func(ctx context.Context, chainID uint64, registry, appID string) (*tee.AppIdentity, error) {
		return &tee.AppIdentity{AppID: appID, Signer: signer, RegisteredAt: 1700000000, ExpiresAt: expires}, nil
	}
	gotSigner, _, gotExpires, err := tr.Resolve(context.Background(), "app-1")
	if err != nil {
		t.Fatal(err)
	}
	if gotSigner != signer {
		t.Fatalf("signer = %s", gotSigner.Hex())
	}
	if !gotExpires.Equal(expires) {
		t.Fatalf("expiry = %s, want the identity's own %s", gotExpires, expires)
	}
}

type trustFixture struct {
	t        *testing.T
	store    *SQLiteStore
	br       *Broker
	provKey  *ecdsa.PrivateKey
	ownerKey *ecdsa.PrivateKey
	nonceSeq int
}

func newTrustFixture(t *testing.T) *trustFixture {
	dir := t.TempDir()
	store, err := OpenSQLite(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	provKey, _ := crypto.GenerateKey()
	provSigner := crypto.PubkeyToAddress(provKey.PublicKey)
	resolver, err := appauth.NewStaticResolver("prov-1=" + provSigner.Hex())
	if err != nil {
		t.Fatal(err)
	}
	ownerKey, _ := crypto.GenerateKey()
	dummyKey, _ := crypto.GenerateKey()
	br := &Broker{
		Store: store, AppID: "broker-1", ChainID: 16602,
		Registry:    "0x1234567890123456789012345678901234567890",
		Resolver:    resolver,
		Key:         dummyKey,
		OwnerReader: &fakeRegistry{owners: map[string]common.Address{}},
		Now:         time.Now,
	}
	br.SetNonces(NewAppNonceStore(store), NewUserNonceStore(store))
	now := br.Now().Unix()
	f2 := &trustFixture{t: t, store: store, br: br, provKey: provKey, ownerKey: ownerKey}
	br.OwnerReader.(*fakeRegistry).owners["prov-1"] = crypto.PubkeyToAddress(ownerKey.PublicKey)
	if err := store.UpsertListing(context.Background(), &Listing{AppID: "prov-1", URL: "https://prov-1.example",
		Registry: br.Registry, ChainID: br.ChainID, Owner: strings.ToLower(crypto.PubkeyToAddress(ownerKey.PublicKey).Hex()),
		Nonce: "n", ExpiresAt: now + 3600, State: ListingListed, BrokerAppID: "broker-1", FirstListedAt: now - 3600,
		CreatedAt: now, UpdatedAt: now, Rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}); err != nil {
		t.Fatal(err)
	}
	o := openOrder("ord-1", "prov-1", "sbx-1", "acc-1", "pr-1", "key-1")
	o.OpenedAt = time.Now().Add(-2 * time.Hour).Unix()
	o.CreatedAt = o.OpenedAt
	o.UpdatedAt = o.OpenedAt
	if err := store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	return f2
}

func (f *trustFixture) postReport(windowStart int64, closed bool) int {
	f.t.Helper()
	f.nonceSeq++
	item := map[string]any{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
		"run_secs": 60, "present": true, "closed": closed}
	body, _ := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": []any{item}})
	headers, err := appauth.SignWithNonce(f.provKey, "prov-1", "broker-1", http.MethodPost, "/v1/usage", body, nil, f.br.Now(), fmt.Sprintf("%032x", f.nonceSeq))
	if err != nil {
		f.t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader(string(body)))
	if err != nil {
		f.t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func (f *trustFixture) delist() {
	f.t.Helper()
	delisting := map[string]any{"app_id": "prov-1", "chain_id": 16602, "expires_at": f.br.Now().Add(5 * time.Minute).Unix(),
		"nonce": strings.Repeat("e", 32), "registry": f.br.Registry, "type": "0g-sandbox-delisting-v1"}
	raw, _ := json.Marshal(delisting)
	sig, err := crypto.Sign(appauth.HashMessage(raw), f.ownerKey)
	if err != nil {
		f.t.Fatal(err)
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	resp, err := f.br.HandleDelisting(context.Background(), "prov-1", raw, hex.EncodeToString(sig))
	if err != nil {
		f.t.Fatal(err)
	}
	if statusOf(resp) != http.StatusOK {
		f.t.Fatalf("delist body = %s", resp)
	}
}

func TestRestartTrustsListedListingAndKeepsOpenOrdersBillable(t *testing.T) {
	f := newTrustFixture(t)
	if f.br.trustsApp("prov-1") {
		t.Fatal("no listing should be trusted before rebuild")
	}
	if err := f.br.RebuildTrust(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !f.br.trustsApp("prov-1") {
		t.Fatal("listed listing not trusted after rebuild")
	}
	if f.br.trustsApp("prov-9") {
		t.Fatal("unknown app trusted")
	}
	ws := time.Now().Unix()/60*60 - 60
	if code := f.postReport(ws, false); code != http.StatusOK {
		t.Fatalf("first report after restart: code %d", code)
	}
}

func TestSuspendedListingNotTrustedAfterRestart(t *testing.T) {
	f := newTrustFixture(t)
	if err := f.store.SetListingState(context.Background(), "prov-1", ListingSuspended); err != nil {
		t.Fatal(err)
	}
	if err := f.br.RebuildTrust(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.br.trustsApp("prov-1") {
		t.Fatal("suspended listing trusted after rebuild")
	}
}

func TestDelistedProviderGetsNoNewOrder(t *testing.T) {
	f := newTrustFixture(t)
	if err := f.br.RebuildTrust(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.delist()
	cands, counts := f.br.candidates(context.Background(), createRequest{Snapshot: "agentdna-base"}, nil)
	if len(cands) != 0 {
		t.Fatalf("delisted provider still a candidate: %+v", cands)
	}
	if counts.NotListed != 1 {
		t.Fatalf("excluded counts = %+v", counts)
	}
}

func TestDelistedProviderReportsWhileOpenThen401AfterClose(t *testing.T) {
	f := newTrustFixture(t)
	if err := f.br.RebuildTrust(context.Background()); err != nil {
		t.Fatal(err)
	}
	wsBase := time.Now().Unix()/60*60 - 60
	if code := f.postReport(wsBase, false); code != http.StatusOK {
		t.Fatalf("open-order report before delist: code %d", code)
	}
	f.delist()
	if f.br.trustsApp("prov-1") {
		t.Fatal("delisted provider still in the trust set")
	}
	if code := f.postReport(wsBase-60, true); code != http.StatusOK {
		t.Fatalf("open-order report after delist: code %d", code)
	}
	if code := f.postReport(wsBase-120, false); code != http.StatusUnauthorized {
		t.Fatalf("report after order closed: code %d", code)
	}
}
