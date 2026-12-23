package acctbroker

import (
	"context"
	"crypto/ecdsa"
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
	path     string
	store    *SQLiteStore
	br       *Broker
	provKey  *ecdsa.PrivateKey
	ownerKey *ecdsa.PrivateKey
	resolver appauth.Resolver
	nonceSeq int
}

func newTrustFixture(t *testing.T) *trustFixture {
	f2 := &trustFixture{t: t, path: filepath.Join(t.TempDir(), "test.db")}
	t.Cleanup(func() { f2.store.Close() })
	provKey, _ := crypto.GenerateKey()
	provSigner := crypto.PubkeyToAddress(provKey.PublicKey)
	resolver, err := appauth.NewStaticResolver("prov-1=" + provSigner.Hex())
	if err != nil {
		t.Fatal(err)
	}
	ownerKey, _ := crypto.GenerateKey()
	f2.provKey, f2.ownerKey, f2.resolver = provKey, ownerKey, resolver
	f2.start()
	store, br := f2.store, f2.br
	now := br.Now().Unix()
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

// start opens the file and builds a broker on it, restart does so again after closing it.
func (f *trustFixture) start() {
	f.t.Helper()
	store, err := OpenSQLite(f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := store.Migrate(); err != nil {
		f.t.Fatal(err)
	}
	key, _ := crypto.GenerateKey()
	f.store = store
	f.br = &Broker{
		Store: store, AppID: "broker-1", ChainID: 16602,
		Registry:    "0x1234567890123456789012345678901234567890",
		Resolver:    f.resolver,
		Key:         key,
		OwnerReader: &fakeRegistry{owners: map[string]common.Address{"prov-1": crypto.PubkeyToAddress(f.ownerKey.PublicKey)}},
		Now:         time.Now,
	}
	f.br.SetNonces(NewAppNonceStore(store), NewUserNonceStore(store))
}

func (f *trustFixture) restart() {
	f.t.Helper()
	if err := f.store.Close(); err != nil {
		f.t.Fatal(err)
	}
	f.start()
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

func (f *trustFixture) stopProvider() {
	f.t.Helper()
	if applied, err := f.store.StopListing(context.Background(), "prov-1", "0xadmin", "operator asked", 1); err != nil || !applied {
		f.t.Fatal(applied, err)
	}
}
func TestRestartTrustsListedListingAndKeepsOpenOrdersBillable(t *testing.T) {
	f := newTrustFixture(t)
	f.restart()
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
	current, err := f.store.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if applied, err := f.store.WriteCheck(context.Background(), "prov-1", current.Version, CheckWrite{
		URL: "https://prov-1.example", Owner: "0xowner", BrokerAppID: "broker-1",
		State: ListingSuspended, Suspended: true, Note: noteUnreachable, CheckedAt: 1, Snaps: []SnapshotSize{},
	}); err != nil || !applied {
		t.Fatal(applied, err)
	}
	f.restart()
	if f.br.trustsApp("prov-1") {
		t.Fatal("suspended listing trusted after rebuild")
	}
}

func TestStoppedProviderGetsNoNewOrder(t *testing.T) {
	f := newTrustFixture(t)
	f.restart()
	f.stopProvider()
	cands, counts, _ := f.br.candidates(context.Background(), createRequest{Snapshot: "agentdna-base"}, nil)
	if len(cands) != 0 {
		t.Fatalf("stopped provider still a candidate: %+v", cands)
	}
	if counts.NotListed != 1 {
		t.Fatalf("excluded counts = %+v", counts)
	}
}

func TestAStoppedProviderStillReportsAMinuteBeforeTheClose(t *testing.T) {
	f := newTrustFixture(t)
	f.restart()
	wsBase := time.Now().Unix()/60*60 - 60
	if code := f.postReport(wsBase, false); code != http.StatusOK {
		t.Fatalf("open-order report before delist: code %d", code)
	}
	f.stopProvider()
	f.restart()
	if f.br.trustsApp("prov-1") {
		t.Fatal("stopped provider still in the trust set")
	}
	if code := f.postReport(wsBase-60, true); code != http.StatusOK {
		t.Fatalf("open-order report after delist: code %d", code)
	}
	if code := f.postReport(wsBase-120, false); code != http.StatusOK {
		t.Fatalf("a minute before the close that comes after it: code %d", code)
	}
}
