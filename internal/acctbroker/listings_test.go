package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type fakeResolver struct {
	signers map[string]common.Address
	errs    map[string]error
	calls   atomic.Int64
	fail    bool
	lease   time.Duration
}

func (f *fakeResolver) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	f.calls.Add(1)
	if f.fail {
		return common.Address{}, nil, time.Time{}, errors.New("resolve failed")
	}
	if err, ok := f.errs[appID]; ok {
		return common.Address{}, nil, time.Time{}, err
	}
	addr, ok := f.signers[appID]
	if !ok {
		return common.Address{}, nil, time.Time{}, errors.New("unknown app")
	}
	return addr, nil, time.Now().Add(f.lease), nil
}

type fakeRegistry struct {
	owners map[string]common.Address
	errs   map[string]error
	calls  atomic.Int64
}

func (f *fakeRegistry) AppOwner(ctx context.Context, appID string) (common.Address, error) {
	f.calls.Add(1)
	if err, ok := f.errs[appID]; ok {
		return common.Address{}, err
	}
	addr, ok := f.owners[appID]
	if !ok {
		return common.Address{}, errors.New("unknown app")
	}
	return addr, nil
}

type fakeInfo struct {
	infos map[string]*ProviderInfo
	calls atomic.Int64
	fail  bool
}

func (f *fakeInfo) FetchInfo(ctx context.Context, url string, pins []string) (*ProviderInfo, error) {
	f.calls.Add(1)
	if f.fail {
		return nil, errors.New("info failed")
	}
	info, ok := f.infos[url]
	if !ok {
		return nil, errors.New("unknown provider url")
	}
	return info, nil
}

func (f *fakeInfo) FetchSnapshots(ctx context.Context, url string, pins []string) ([]SnapshotSize, error) {
	f.calls.Add(1)
	return nil, nil
}

type listingFixture struct {
	t        *testing.T
	store    *SQLiteStore
	br       *Broker
	ownerKey *ecdsa.PrivateKey
	owner    common.Address
	provKey  *ecdsa.PrivateKey
	provApp  common.Address
	url      string
}

func newListingFixture(t *testing.T, opts ...func(*Broker)) *listingFixture {
	t.Helper()
	dir := t.TempDir()
	store, err := OpenSQLite(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	ownerKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	provKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	provApp := crypto.PubkeyToAddress(provKey.PublicKey)
	owner := crypto.PubkeyToAddress(ownerKey.PublicKey)
	br := &Broker{
		Store:       store,
		AppID:       "broker-1",
		ChainID:     16602,
		Registry:    "0x1234567890123456789012345678901234567890",
		Resolver:    &fakeResolver{signers: map[string]common.Address{"prov-1": provApp}, lease: 10 * time.Minute},
		OwnerReader: &fakeRegistry{owners: map[string]common.Address{"prov-1": owner}},
		InfoClient: &fakeInfo{infos: map[string]*ProviderInfo{
			"https://prov-1.example": {
				BrokerAppID: "broker-1",
				Rate:        appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 200, DiskGBKMinMicros: 300},
				SealedOnly:  false,
			}}},
		Now:           func() time.Time { return time.Unix(1800000000, 0) },
		ownerCacheTTL: 10 * time.Minute,
	}
	br.Approved = e2ApprovedList(t)
	br.CodeReader = &e2Code{running: e2RunningGood()}
	for _, opt := range opts {
		opt(br)
	}
	return &listingFixture{t: t, store: store, br: br, ownerKey: ownerKey, owner: owner, provKey: provKey, provApp: provApp, url: "https://prov-1.example"}
}

func signBytesByKey(t *testing.T, key *ecdsa.PrivateKey, body []byte) string {
	t.Helper()
	sig, err := crypto.Sign(appauth.HashMessage(body), key)
	if err != nil {
		t.Fatal(err)
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	return hex.EncodeToString(sig)
}

func (f *listingFixture) join() {
	f.t.Helper()
	l := &Listing{AppID: "prov-1", URL: f.url, Registry: f.br.Registry, ChainID: f.br.ChainID,
		Owner: strings.ToLower(f.owner.Hex()), Nonce: "prov-1", ExpiresAt: f.br.Now().Add(time.Hour).Unix(),
		Rate:        appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 200, DiskGBKMinMicros: 300},
		BrokerAppID: "broker-1", FirstListedAt: 1, CreatedAt: 1, UpdatedAt: 1,
		RunningCode: e2RunningGood(), Code: "provider 0.6.0", CodeApproved: true, CodeReadAt: 1}
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		f.t.Fatal(err)
	}
	if applied, err := f.store.AdmitListing(context.Background(), "prov-1", "0xadmin", strings.ToLower(f.owner.Hex()), 1); err != nil || !applied {
		f.t.Fatal(applied, err)
	}
}
func statusOf(body []byte) int {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return -1
	}
	got, _ := m["status"].(float64)
	return int(got)
}

func assertCode(t *testing.T, resp []byte, code int) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(resp, &m); err != nil {
		t.Fatalf("bad response: %v", err)
	}
	got, _ := m["status"].(float64)
	if int(got) != code {
		t.Fatalf("status = %d (%s), want %d", int(got), resp, code)
	}
}

func TestRefreshKeepsAResolverFailureListedThenSuspendsAndRelists(t *testing.T) {
	f := newListingFixture(t)
	f.join()
	res := f.br.Resolver.(*fakeResolver)
	res.fail = true
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	l, _ := f.store.GetListing(context.Background(), "prov-1")
	if l.State != ListingListed {
		t.Fatalf("state after one resolver failure = %s", l.State)
	}
	for i := 0; i < 2; i++ {
		if err := f.br.RefreshListings(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	l, _ = f.store.GetListing(context.Background(), "prov-1")
	if l.State != ListingSuspended {
		t.Fatalf("state after the third resolver failure = %s", l.State)
	}
	if l.RefreshNote != noteIdentityFailed {
		t.Fatalf("suspend note = %q", l.RefreshNote)
	}
	res.fail = false
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	l, _ = f.store.GetListing(context.Background(), "prov-1")
	if l.State != ListingListed {
		t.Fatalf("state after recovery = %s", l.State)
	}
}

func TestRefreshKeepsAnInfoFailureListedThenSuspends(t *testing.T) {
	f := newListingFixture(t)
	f.join()
	f.br.InfoClient.(*fakeInfo).fail = true
	for i := 0; i < 3; i++ {
		if err := f.br.RefreshListings(context.Background()); err != nil {
			t.Fatal(err)
		}
		l, _ := f.store.GetListing(context.Background(), "prov-1")
		want := ListingListed
		if i == 2 {
			want = ListingSuspended
		}
		if l.State != want {
			t.Fatalf("state after info failure %d = %s, want %s", i+1, l.State, want)
		}
	}
}

func TestRefreshSuspendsOnOwnerChange(t *testing.T) {
	f := newListingFixture(t)
	f.join()
	newOwner, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	f.br.OwnerReader.(*fakeRegistry).owners["prov-1"] = crypto.PubkeyToAddress(newOwner.PublicKey)
	mutateOwnerCache(f.br, f.br.Now().Add(-11*time.Minute))
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	l, _ := f.store.GetListing(context.Background(), "prov-1")
	if l.State != ListingPending || l.Admission != AdmissionPending {
		t.Fatalf("state after owner change = %s/%s, want pending", l.State, l.Admission)
	}
	if l.ShownNote() != noteOwnerChanged {
		t.Fatalf("note after owner change = %q", l.ShownNote())
	}
}

func TestOwnerReadCachedTenMinutes(t *testing.T) {
	f := newListingFixture(t)
	f.join()
	reg := f.br.OwnerReader.(*fakeRegistry)
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := reg.calls.Load()
	mutateOwnerCache(f.br, f.br.Now().Add(-9*time.Minute))
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reg.calls.Load() != before {
		t.Fatalf("owner re-read within 10 minutes: %d -> %d", before, reg.calls.Load())
	}
	mutateOwnerCache(f.br, f.br.Now().Add(-11*time.Minute))
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reg.calls.Load() == before {
		t.Fatal("owner not re-read after 10 minutes")
	}
}

func TestResolverCalledOncePerListingPerLease(t *testing.T) {
	f := newListingFixture(t)
	f.join()
	res := f.br.Resolver.(*fakeResolver)
	res.lease = 10 * time.Minute
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := res.calls.Load()
	f.mutateResolverCache(f.br.Now().Add(9 * time.Minute))
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	if res.calls.Load() != before {
		t.Fatalf("resolver called twice within lease: %d -> %d", before, res.calls.Load())
	}
	f.mutateResolverCache(f.br.Now().Add(-11 * time.Minute))
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	if res.calls.Load() == before {
		t.Fatal("resolver not called after lease")
	}
}

func mutateOwnerCache(b *Broker, at time.Time) {
	b.ownerMu.Lock()
	defer b.ownerMu.Unlock()
	for k := range b.ownerCache {
		v := b.ownerCache[k]
		v.at = at
		b.ownerCache[k] = v
	}
}

func (f *listingFixture) mutateResolverCache(at time.Time) {
	f.br.resolverMu.Lock()
	defer f.br.resolverMu.Unlock()
	for k := range f.br.resolverCache {
		v := f.br.resolverCache[k]
		v.expiresAt = at
		f.br.resolverCache[k] = v
	}
}

func TestInfoFetchPinsTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"sealed_only":true,"account":{"broker_app_id":"broker-1","rate":{"cpu_ksec_micros":1,"mem_gb_ksec_micros":2,"disk_gb_kmin_micros":3}}}`))
	}))
	defer server.Close()
	goodPin := pinOf(t, server.Certificate())
	client := &HTTPInfoClient{Pinned: true}
	if _, err := client.FetchInfo(context.Background(), server.URL, []string{goodPin}); err == nil {
		t.Fatal("loopback target accepted by pinned info client")
	}
	if _, err := client.FetchInfo(context.Background(), "http://"+strings.TrimPrefix(server.URL, "https://"), []string{goodPin}); err == nil {
		t.Fatal("http target accepted by pinned info client")
	}
	unpinned := &HTTPInfoClient{Pinned: false, Client: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}}
	if _, err := unpinned.FetchInfo(context.Background(), server.URL, []string{strings.Repeat("ab", 32)}); err != nil {
		t.Fatalf("unpinned fetch: %v", err)
	}
}

func pinOf(t *testing.T, cert *x509.Certificate) string {
	t.Helper()
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}
