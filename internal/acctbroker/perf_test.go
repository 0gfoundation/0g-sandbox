package acctbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type countingGateway struct {
	inner ProviderGateway
	calls atomic.Int64
}

func (c *countingGateway) Forward(ctx context.Context, l *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	c.calls.Add(1)
	return c.inner.Forward(ctx, l, method, pathAndQuery, body, payload)
}

func newPerfFixture(t *testing.T, failFirst bool) (*SQLiteStore, *Broker, *stubAccount, *countingGateway, *fakeResolver, *ecdsa.PrivateKey) {
	t.Helper()
	dir := t.TempDir()
	store, err := OpenSQLite(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	provKey, _ := crypto.GenerateKey()
	signer := crypto.PubkeyToAddress(provKey.PublicKey)
	res := &fakeResolver{lease: 10 * time.Minute}
	res.signers = map[string]common.Address{}
	for i := 0; i < 20; i++ {
		appID := fmt.Sprintf("prov-%c", 'a'+i)
		res.signers[appID] = signer
		address := common.HexToAddress(fmt.Sprintf("0x%040x", i+1)).Hex()
		now := time.Now()
		l := &Listing{AppID: appID, URL: "https://" + appID + ".example", Registry: "0x1234567890123456789012345678901234567890",
			ChainID: 16602, Owner: address, Nonce: appID, ExpiresAt: now.Add(time.Hour).Unix(), State: ListingListed, Admission: AdmissionAdmitted, AdmissionOwner: address,
			Rate:       appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
			SealedOnly: false, BrokerAppID: "broker-1", FirstListedAt: now.Unix() - 3600, CreatedAt: now.Unix(), UpdatedAt: now.Unix()}
		if err := store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
	}
	for p := 0; p < 20; p++ {
		appID := fmt.Sprintf("prov-%c", 'a'+p)
		for i := 0; i < 100; i++ {
			suffix := fmt.Sprintf("%c%c", 'a'+i/26, 'a'+i%26)
			o := &Order{ID: "ord-" + appID + "-" + suffix,
				ProviderAppID: appID, SandboxID: "sbx-" + appID + "-" + suffix,
				AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
				CPU: 2, MemGB: 4, DiskGB: 10,
				Rate:  appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
				State: OrderPlacing, CreatedAt: time.Now().Unix(), UpdatedAt: time.Now().Unix()}
			o.State = OrderOpen
			o.OpenedAt = time.Now().Unix() - 180
			o.CreatedAt = time.Now().Unix() - 180
			o.UpdatedAt = o.CreatedAt
			if err := store.CreateOrder(context.Background(), o); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}

	userKey, _ := crypto.GenerateKey()
	userAddr := stringsToLower(crypto.PubkeyToAddress(userKey.PublicKey).Hex())
	accounts := &stubAccount{
		keys: map[string]Key{userAddr: {AccountID: "acc-1", PrincipalID: "pr-1", KeyID: userAddr, Products: []string{"sandbox"}}},
		verdicts: map[string]Verdict{
			"acc-1/pr-1/" + userAddr: {Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}},
		},
	}
	_ = provKey
	brokerKey, _ := crypto.GenerateKey()
	br := NewBroker(store, "broker-1", 16602, "0x1234567890123456789012345678901234567890",
		res, perfOwners{}, perfInfo{}, accounts, time.Now)
	br.SetKeys(brokerKey, crypto.PubkeyToAddress(brokerKey.PublicKey))
	br.SetNonces(NewAppNonceStore(store), NewUserNonceStore(store))
	gw := &countingGateway{inner: NewGateway(brokerKey, "broker-1", false)}
	br.SetGateway(gw)
	var ordSeq atomic.Int64
	br.SetOrderIDs(func() string { return fmt.Sprintf("perf-ord-%d", ordSeq.Add(1)) })
	return store, br, accounts, gw, res, userKey
}

func perfOwnerOf(appID string) (common.Address, error) {
	return common.HexToAddress("0xabc"), nil
}

func perfInfoOf(ctx context.Context, url string, pins []string) (*ProviderInfo, error) {
	return &ProviderInfo{BrokerAppID: "broker-1", Rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}, nil
}

type perfOwners struct{}

func (perfOwners) AppOwner(ctx context.Context, appID string) (common.Address, error) {
	return perfOwnerOf(appID)
}

type perfInfo struct{}

func (perfInfo) FetchInfo(ctx context.Context, url string, pins []string) (*ProviderInfo, error) {
	return perfInfoOf(ctx, url, pins)
}

func (perfInfo) FetchSnapshots(ctx context.Context, url string, pins []string) ([]SnapshotSize, error) {
	return []SnapshotSize{{Name: "agentdna-base", State: "active", CPU: 2, MemGB: 4, DiskGB: 10}}, nil
}

func TestReportQueryBudgetAndTime(t *testing.T) {
	store, br, _, _, _, _ := newPerfFixture(t, false)
	windowStart := time.Now().Unix()/60*60 - 60
	items := []map[string]any{}
	for i := 0; i < 100; i++ {
		sbx := fmt.Sprintf("sbx-prov-a-%c%c", 'a'+i/26, 'a'+i%26)
		items = append(items, map[string]any{
			"sandbox_id": sbx, "order_id": fmt.Sprintf("ord-prov-a-%c%c", 'a'+i/26, 'a'+i%26),
			"account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
			"run_secs": 45, "present": true, "closed": false,
		})
	}
	report := map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": items}
	raw, _ := json.Marshal(report)
	store.QueryCountReset()
	start := time.Now()
	code, _, answers, billed, err := br.HandleUsage(context.Background(), "prov-a", raw)
	elapsed := time.Since(start)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	if len(answers) != 100 || len(billed) != 300 {
		t.Fatalf("answers = %d billed = %d", len(answers), len(billed))
	}
	queries := store.QueryCount()
	if queries > 4 {
		t.Fatalf("report used %d queries, budget 4", queries)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("report took %s, budget 2s", elapsed)
	}
	t.Logf("report: %d queries, %s, items billed: %d", queries, elapsed, len(billed))
}

func TestCreateAccountCallBudget(t *testing.T) {
	_, br, accounts, gw, _, userKey := newPerfFixture(t, true)
	body, _ := json.Marshal(map[string]any{"cpu": 2, "mem_gb": 4, "disk_gb": 10})
	req, _ := http.NewRequest(http.MethodPost, "/api/sandbox", bytes.NewReader(body))
	for k, v := range signPerfUser(t, userKey, br, http.MethodPost, "/api/sandbox", body) {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	br.Handler().ServeHTTP(rec, req)
	lookups := accounts.lookups.Load()
	verdicts := accounts.verdictCalls.Load()
	calls := gw.calls.Load()
	if lookups > 1 {
		t.Fatalf("create made %d LookupKey calls, budget 1", lookups)
	}
	if verdicts > 1 {
		t.Fatalf("create made %d Verdict calls, budget 1", verdicts)
	}
	if calls > 3 {
		t.Fatalf("create made %d provider calls, budget 1 per candidate tried (max 3)", calls)
	}
	t.Logf("create: %d LookupKey, %d Verdict, %d provider calls; status %d", lookups, verdicts, calls, rec.Code)
}

func TestRefreshListingResolverCallPerLease(t *testing.T) {
	_, br, _, _, res, _ := newPerfFixture(t, false)
	res.lease = 10 * time.Minute
	if err := br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	callsFirst := res.calls.Load()
	if callsFirst != 20 {
		t.Fatalf("refresh made %d resolver calls, want 20 (one per listing)", callsFirst)
	}
	mutateResolverCache(br, time.Now().Add(9*time.Minute))
	if err := br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := res.calls.Load(); got != callsFirst {
		t.Fatalf("resolver called again within lease: %d -> %d", callsFirst, got)
	}
	mutateResolverCache(br, time.Now().Add(-11*time.Minute))
	if err := br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := res.calls.Load(); got != callsFirst+20 {
		t.Fatalf("resolver not re-called after lease: %d -> %d", callsFirst, got)
	}
}

func mutateResolverCache(b *Broker, at time.Time) {
	b.resolverMu.Lock()
	defer b.resolverMu.Unlock()
	for k := range b.resolverCache {
		v := b.resolverCache[k]
		v.expiresAt = at
		b.resolverCache[k] = v
	}
}

func signPerfUser(t *testing.T, key *ecdsa.PrivateKey, br *Broker, method, path string, body []byte) map[string]string {
	t.Helper()
	msg := map[string]any{
		"action":      method + ":" + path,
		"body_sha256": appauth.BodySum(body),
		"expires_at":  time.Now().Add(5 * time.Minute).Unix(),
		"nonce":       fmt.Sprintf("%064d", perfNonce.Add(1)),
		"payload":     map[string]any{},
		"provider":    stringsToLower(br.SignerAddress.Hex()),
	}
	rawMsg, _ := json.Marshal(msg)
	sig, err := crypto.Sign(appauth.HashMessage(rawMsg), key)
	if err != nil {
		t.Fatal(err)
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	return map[string]string{
		"X-Wallet-Address":   stringsToLower(crypto.PubkeyToAddress(key.PublicKey).Hex()),
		"X-Signed-Message":   base64.StdEncoding.EncodeToString(rawMsg),
		"X-Wallet-Signature": hex.EncodeToString(sig),
	}
}

var perfNonce atomic.Int64

func stringsToLower(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 32
		}
	}
	return string(b)
}
