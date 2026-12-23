package acctbroker

import (
	"bytes"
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
		Now: func() time.Time { return time.Unix(1800000000, 0) },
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

func (f *listingFixture) submit(appID string, mutate func(map[string]any), signWith *ecdsa.PrivateKey) []byte {
	f.t.Helper()
	body := map[string]any{
		"app_id":     appID,
		"chain_id":   16602,
		"expires_at": f.br.Now().Add(5 * time.Minute).Unix(),
		"nonce":      strings.Repeat("a", 32),
		"payout":     "",
		"registry":   f.br.Registry,
		"type":       "0g-sandbox-listing-v1",
		"url":        f.url,
	}
	if mutate != nil {
		mutate(body)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	key := f.ownerKey
	if signWith != nil {
		key = signWith
	}
	return f.br.HandleListingSubmit(context.Background(), raw, signBytesByKey(f.t, key, raw))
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

func TestSubmitListingListsProvider(t *testing.T) {
	f := newListingFixture(t)
	body := f.submit("prov-1", nil, nil)
	assertCode(t, body, http.StatusOK)
	l, err := f.store.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if l.State != ListingListed {
		t.Fatalf("state = %s", l.State)
	}
	if l.FirstListedAt == 0 {
		t.Fatal("first_listed_at not set")
	}
	if l.Rate.CPUKSecMicros != 100 {
		t.Fatalf("rate = %+v", l.Rate)
	}
}

func TestSubmitListingRefusesUnknownField(t *testing.T) {
	f := newListingFixture(t)
	raw := bytes.Replace([]byte(`{"app_id":"prov-1","chain_id":16602,"expires_at":1800000050,"nonce":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","payout":"","registry":"0x1234567890123456789012345678901234567890","type":"0g-sandbox-listing-v1","url":"https://prov-1.example","extra":1}`), []byte("extra"), []byte("extrae"), -1)
	body := f.br.HandleListingSubmit(context.Background(), raw, signBytesByKey(t, f.ownerKey, raw))
	if statusOf(body) == http.StatusOK {
		t.Fatal("unknown field accepted")
	}
}

func TestSubmitListingRefusesWrongType(t *testing.T) {
	f := newListingFixture(t)
	body := f.submit("prov-1", func(b map[string]any) { b["type"] = "0g-sandbox-delisting-v1" }, nil)
	assertCode(t, body, http.StatusBadRequest)
}

func TestSubmitListingRefusesPastOwner(t *testing.T) {
	f := newListingFixture(t)
	assertCode(t, f.submit("prov-1", nil, nil), http.StatusOK)
	newOwner, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	f.br.OwnerReader.(*fakeRegistry).owners["prov-1"] = crypto.PubkeyToAddress(newOwner.PublicKey)
	past := f.submit("prov-1", func(b map[string]any) { b["nonce"] = strings.Repeat("h", 32) }, nil)
	assertCode(t, past, http.StatusUnauthorized)
	fresh := f.submit("prov-1", func(b map[string]any) { b["nonce"] = strings.Repeat("i", 32) }, newOwner)
	assertCode(t, fresh, http.StatusOK)
}

func TestSubmitListingRefusesOtherBroker(t *testing.T) {
	f := newListingFixture(t)
	f.br.InfoClient.(*fakeInfo).infos[f.url].BrokerAppID = "broker-2"
	body := f.submit("prov-1", nil, nil)
	assertCode(t, body, http.StatusForbidden)
	l, err := f.store.GetListing(context.Background(), "prov-1")
	if err == nil && l.State == ListingListed {
		t.Fatalf("provider listed under another broker")
	}
}

func TestSubmitListingRefusesReplay(t *testing.T) {
	f := newListingFixture(t)
	body := f.submit("prov-1", nil, nil)
	assertCode(t, body, http.StatusOK)
	body = f.submit("prov-1", nil, nil)
	assertCode(t, body, http.StatusBadRequest)
}

func TestSubmitListingRefusesExpired(t *testing.T) {
	f := newListingFixture(t)
	body := f.submit("prov-1", func(b map[string]any) { b["expires_at"] = f.br.Now().Add(-time.Minute).Unix() }, nil)
	assertCode(t, body, http.StatusBadRequest)
}

func TestSubmitListingRefusesChainIDMismatch(t *testing.T) {
	f := newListingFixture(t)
	body := f.submit("prov-1", func(b map[string]any) { b["chain_id"] = 16601 }, nil)
	assertCode(t, body, http.StatusBadRequest)
}

func TestRefreshKeepsAResolverFailureListedThenSuspendsAndRelists(t *testing.T) {
	f := newListingFixture(t)
	body := f.submit("prov-1", nil, nil)
	assertCode(t, body, http.StatusOK)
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
	body := f.submit("prov-1", nil, nil)
	assertCode(t, body, http.StatusOK)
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
	body := f.submit("prov-1", nil, nil)
	assertCode(t, body, http.StatusOK)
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
	if l.RefreshNote != noteOwnerChanged {
		t.Fatalf("note after owner change = %q", l.RefreshNote)
	}
}

func TestOwnerReadCachedTenMinutes(t *testing.T) {
	f := newListingFixture(t)
	body := f.submit("prov-1", nil, nil)
	assertCode(t, body, http.StatusOK)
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
	body := f.submit("prov-1", nil, nil)
	assertCode(t, body, http.StatusOK)
	res := f.br.Resolver.(*fakeResolver)
	res.lease = 10 * time.Minute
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

func TestDelistRemovesListing(t *testing.T) {
	f := newListingFixture(t)
	body := f.submit("prov-1", nil, nil)
	assertCode(t, body, http.StatusOK)
	body2 := map[string]any{
		"app_id":     "prov-1",
		"chain_id":   16602,
		"expires_at": f.br.Now().Add(5 * time.Minute).Unix(),
		"nonce":      strings.Repeat("b", 32),
		"registry":   f.br.Registry,
		"type":       "0g-sandbox-delisting-v1",
	}
	raw, err := json.Marshal(body2)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := f.br.HandleDelisting(context.Background(), "prov-1", raw, signBytesByKey(t, f.ownerKey, raw))
	if err != nil {
		t.Fatal(err)
	}
	assertCode(t, resp, http.StatusOK)
	l, _ := f.store.GetListing(context.Background(), "prov-1")
	if l.State != ListingRemoved {
		t.Fatalf("state after delist = %s", l.State)
	}
	pastKey, _ := crypto.GenerateKey()
	relist := f.submit("prov-1", func(b map[string]any) { b["nonce"] = strings.Repeat("c", 32) }, nil)
	assertCode(t, relist, http.StatusOK)
	raw2, _ := json.Marshal(map[string]any{
		"app_id": "prov-1", "chain_id": 16602, "expires_at": f.br.Now().Add(5 * time.Minute).Unix(),
		"nonce": strings.Repeat("d", 32), "registry": f.br.Registry, "type": "0g-sandbox-delisting-v1",
	})
	resp2, _ := f.br.HandleDelisting(context.Background(), "prov-1", raw2, signBytesByKey(t, pastKey, raw2))
	assertCode(t, resp2, http.StatusUnauthorized)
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
