package acctbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type knownClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *knownClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *knownClock) Set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = at
}

func (c *knownClock) Step(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

type scriptIdentity struct {
	signer  common.Address
	pins    []string
	expires time.Time
	err     error
	delay   time.Duration
}

type scriptResolver struct {
	mu    sync.Mutex
	ids   map[string]scriptIdentity
	calls atomic.Int64
}

func (s *scriptResolver) set(appID string, id scriptIdentity) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ids == nil {
		s.ids = map[string]scriptIdentity{}
	}
	s.ids[appID] = id
}

func (s *scriptResolver) failWith(appID string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ids == nil {
		s.ids = map[string]scriptIdentity{}
	}
	id := s.ids[appID]
	id.err = err
	s.ids[appID] = id
}

func (s *scriptResolver) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	s.calls.Add(1)
	s.mu.Lock()
	id, ok := s.ids[appID]
	s.mu.Unlock()
	if !ok {
		return common.Address{}, nil, time.Time{}, fmt.Errorf("acctbroker/test: no identity scripted for %s", appID)
	}
	if id.delay > 0 {
		select {
		case <-time.After(id.delay):
		case <-ctx.Done():
		}
	}
	if id.err != nil {
		return common.Address{}, nil, time.Time{}, id.err
	}
	return id.signer, append([]string(nil), id.pins...), id.expires, nil
}

type knownOutage struct {
	t        *testing.T
	dbPath   string
	store    *SQLiteStore
	br       *Broker
	res      *scriptResolver
	info     *fakeInfo
	registry *fakeRegistry
	code     *e2Code
	prov     *fakeProviderServer
	srv      *httptest.Server
	pin      string
	url      string
	prov2    *fakeProviderServer
	prov2Srv *httptest.Server
	prov2Key *ecdsa.PrivateKey
	pin2     string
	url2     string
	provKey  *ecdsa.PrivateKey
	userKey  *ecdsa.PrivateKey
	userAddr string
	accounts *stubAccount
	clk      *knownClock
	nonceSeq atomic.Int64
	lease    time.Duration
	userN    atomic.Int64
	hitsMu   sync.Mutex
	hits     map[string]int64
}

func (f *knownOutage) hit(key string) int64 {
	f.hitsMu.Lock()
	defer f.hitsMu.Unlock()
	return f.hits[key]
}

func (f *knownOutage) countHit(key string) {
	f.hitsMu.Lock()
	defer f.hitsMu.Unlock()
	if f.hits == nil {
		f.hits = map[string]int64{}
	}
	f.hits[key]++
}

func newKnownOutage(t *testing.T) *knownOutage {
	f := &knownOutage{t: t, clk: &knownClock{at: time.Unix(1800000000, 0)}}
	f.dbPath = filepath.Join(t.TempDir(), "known.db")
	store, err := OpenSQLite(f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	brokerKey, _ := crypto.GenerateKey()
	provKey, _ := crypto.GenerateKey()
	userKey, _ := crypto.GenerateKey()
	f.provKey, f.userKey = provKey, userKey
	f.userAddr = strings.ToLower(crypto.PubkeyToAddress(userKey.PublicKey).Hex())
	f.prov = &fakeProviderServer{appID: "prov-1", rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}
	f.prov.snapshots.Store(defaultProviderSnapshots)
	providerSideResolver, err := appauth.NewStaticResolver("broker-1=" + crypto.PubkeyToAddress(brokerKey.PublicKey).Hex())
	if err != nil {
		t.Fatal(err)
	}
	handler := testProviderHandler(f.prov, providerSideResolver, newTestNonceStore(), t)
	unstarted := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.countHit(r.Method + " " + r.URL.Path)
		handler.ServeHTTP(w, r)
	}))
	unstarted.StartTLS()
	f.srv = unstarted
	t.Cleanup(unstarted.Close)
	f.pin = pinOf(t, unstarted.Certificate())
	f.url = localhostURL(unstarted)
	f.res = &scriptResolver{}
	f.res.set("prov-1", scriptIdentity{signer: crypto.PubkeyToAddress(provKey.PublicKey), pins: []string{f.pin}, expires: f.clk.Now().Add(time.Hour)})
	f.registry = &fakeRegistry{owners: map[string]common.Address{"prov-1": otherOwnerAddr()}}
	f.info = &fakeInfo{infos: map[string]*ProviderInfo{f.url: goodInfo()}}
	f.code = &e2Code{running: e2RunningGood()}
	f.accounts = &stubAccount{
		keys: map[string]Key{
			f.userAddr: {AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.userAddr, Products: []string{"sandbox"}},
		},
		verdicts: map[string]Verdict{
			"acc-1/pr-1/" + f.userAddr: {Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}},
		},
	}
	f.lease = 2 * time.Minute
	br := &Broker{Store: store,
		AppID:              "broker-1",
		Key:                brokerKey,
		SignerAddress:      crypto.PubkeyToAddress(brokerKey.PublicKey),
		Resolver:           f.res,
		OwnerReader:        f.registry,
		InfoClient:         f.info,
		Accounts:           f.accounts,
		Approved:           e2ApprovedList(t),
		CodeReader:         f.code,
		Now:                f.clk.Now,
		userNonces:         newTestNonceStore(),
		orderIDs:           func() string { return fmt.Sprintf("ord-kn-%d", orderSeq.Add(1)) },
		resolverLease:      f.lease,
		IdentityMaxAgeSecs: 86400}
	br.SetNonces(NewAppNonceStore(store), NewUserNonceStore(store))
	gw := NewGateway(brokerKey, "broker-1", true)
	gw.SetPinSource(br.PinsForRoute)
	gw.dialOverride = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	br.ProviderGateway = gw
	f.store = store
	f.br = br
	f.addListingAndOrder()
	return f
}

func otherOwnerAddr() common.Address {
	return crypto.PubkeyToAddress(otherOwnerKey().PublicKey)
}

func (f *knownOutage) newKey() (*ecdsa.PrivateKey, error) {
	return crypto.GenerateKey()
}

func (f *knownOutage) signerOf(key *ecdsa.PrivateKey) common.Address {
	return crypto.PubkeyToAddress(key.PublicKey)
}

func (f *knownOutage) provSigner() common.Address {
	return f.signerOf(f.provKey)
}

func (f *knownOutage) addSecondApp(t *testing.T) {
	f.t.Helper()
	providerSideResolver, err := appauth.NewStaticResolver("broker-1=" + f.br.SignerAddress.Hex())
	if err != nil {
		t.Fatal(err)
	}
	prov2 := &fakeProviderServer{appID: "prov-2", rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}
	prov2.snapshots.Store(defaultProviderSnapshots)
	unstarted := httptest.NewUnstartedServer(testProviderHandler(prov2, providerSideResolver, newTestNonceStore(), t))
	unstarted.StartTLS()
	t.Cleanup(unstarted.Close)
	prov2Key, _ := crypto.GenerateKey()
	f.prov2 = prov2
	f.prov2Key = prov2Key
	f.prov2Srv = unstarted
	f.pin2 = pinOf(t, unstarted.Certificate())
	f.url2 = localhostURL(unstarted)
	f.res.set("prov-2", scriptIdentity{signer: f.signerOf(prov2Key), pins: []string{f.pin2}, expires: f.clk.Now().Add(time.Hour)})
	now := f.br.Now().Unix()
	l := &Listing{AppID: "prov-2", URL: f.url2,
		Owner:         strings.ToLower(otherOwnerAddr().Hex()),
		State:         ListingListed,
		BrokerAppID:   "broker-1",
		FirstListedAt: now - 3600,
		CreatedAt:     now,
		UpdatedAt:     now,
		Rate:          appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	letIn(t, f.store, "prov-2", strings.ToLower(otherOwnerAddr().Hex()), now-1)
	o := openOrder("ord-2", "prov-2", "sbx-2", "acc-1", "pr-1", f.userAddr)
	o.OpenedAt = f.br.Now().Add(-2 * time.Hour).Unix()
	o.CreatedAt = o.OpenedAt
	o.UpdatedAt = o.OpenedAt
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
}

func (f *knownOutage) warmSecond(t *testing.T) {
	f.t.Helper()
	if code := f.postReportSecond(f.br.Now().Unix()/60*60-60, false); code != http.StatusOK {
		t.Fatalf("warm report of the second app: %d", code)
	}
}

func (f *knownOutage) postReportSecond(windowStart int64, closed bool) int {
	f.t.Helper()
	return f.postReportFrom("prov-2", "ord-2", f.prov2Key, windowStart, closed)
}

func (f *knownOutage) addListingAndOrder() {
	f.t.Helper()
	now := f.br.Now().Unix()
	l := &Listing{AppID: "prov-1", URL: f.url,
		Owner:         strings.ToLower(otherOwnerAddr().Hex()),
		State:         ListingListed,
		BrokerAppID:   "broker-1",
		FirstListedAt: now - 3600,
		CreatedAt:     now,
		UpdatedAt:     now,
		Rate:          appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		f.t.Fatal(err)
	}
	letIn(f.t, f.store, "prov-1", strings.ToLower(otherOwnerAddr().Hex()), now-1)
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), "prov-1", []SnapshotSize{
		{Name: "agentdna-base", State: "active", CPU: 2, MemGB: 4, DiskGB: 10}}); err != nil {
		f.t.Fatal(err)
	}
	o := openOrder("ord-1", "prov-1", "sbx-1", "acc-1", "pr-1", f.userAddr)
	o.OpenedAt = f.br.Now().Add(-2 * time.Hour).Unix()
	o.CreatedAt = o.OpenedAt
	o.UpdatedAt = o.OpenedAt
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		f.t.Fatal(err)
	}
}

// reopen closes the store and rebuilds the broker on the same file, so a broker
// that starts in the middle of an outage sees what the one before it stored.
func (f *knownOutage) reopen() {
	f.t.Helper()
	f.settled()
	if err := f.store.Close(); err != nil {
		f.t.Fatal(err)
	}
	store, err := OpenSQLite(f.dbPath)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := store.Migrate(); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { store.Close() })
	f.store = store
	old := f.br
	f.br = &Broker{Store: store,
		AppID:              old.AppID,
		Key:                old.Key,
		SignerAddress:      old.SignerAddress,
		Resolver:           f.res,
		OwnerReader:        f.registry,
		InfoClient:         f.info,
		Accounts:           f.accounts,
		Approved:           old.Approved,
		CodeReader:         f.code,
		Now:                f.clk.Now,
		userNonces:         newTestNonceStore(),
		orderIDs:           old.orderIDs,
		resolverLease:      f.lease,
		IdentityMaxAgeSecs: old.IdentityMaxAgeSecs}
	f.br.SetNonces(NewAppNonceStore(store), NewUserNonceStore(store))
	gw := NewGateway(f.br.Key, f.br.AppID, true)
	gw.SetPinSource(f.br.PinsForRoute)
	gw.dialOverride = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	f.br.ProviderGateway = gw
}

func (f *knownOutage) postReport(windowStart int64, closed bool) int {
	f.t.Helper()
	return f.postReportAs(windowStart, closed, f.provKey)
}

func (f *knownOutage) postReportAs(windowStart int64, closed bool, key *ecdsa.PrivateKey) int {
	f.t.Helper()
	return f.postReportFrom("prov-1", "ord-1", key, windowStart, closed)
}

func (f *knownOutage) postReportFrom(appID, orderID string, key *ecdsa.PrivateKey, windowStart int64, closed bool) int {
	f.t.Helper()
	item := map[string]any{"sandbox_id": "sbx-" + strings.TrimPrefix(orderID, "ord-"), "order_id": orderID, "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
		"run_secs": 60, "present": true, "closed": closed}
	body, _ := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": []any{item}})
	headers, err := appauth.SignWithNonce(key, appID, "broker-1", http.MethodPost, "/v1/usage", body, nil, f.clk.Now(), fmt.Sprintf("%032x", f.nonceSeqAfter()))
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

func (f *knownOutage) nonceSeqAfter() int {
	return int(f.nonceSeq.Add(1))
}

func (f *knownOutage) signUser(t *testing.T, method, path string, body []byte) map[string]string {
	t.Helper()
	msg := map[string]any{
		"action":      method + ":" + path,
		"body_sha256": appauth.BodySum(body),
		"expires_at":  f.br.Now().Add(5 * time.Minute).Unix(),
		"nonce":       fmt.Sprintf("%064d", f.userN.Add(1)),
		"payload":     map[string]any{},
		"provider":    strings.ToLower(f.br.SignerAddress.Hex()),
	}
	rawMsg, _ := json.Marshal(msg)
	sig, err := crypto.Sign(appauth.HashMessage(rawMsg), f.userKey)
	if err != nil {
		t.Fatal(err)
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	return map[string]string{
		"X-Wallet-Address":   strings.ToLower(crypto.PubkeyToAddress(f.userKey.PublicKey).Hex()),
		"X-Signed-Message":   base64.StdEncoding.EncodeToString(rawMsg),
		"X-Wallet-Signature": hex.EncodeToString(sig),
	}
}

func (f *knownOutage) userCall(t *testing.T, method, path string, body []byte) (int, []byte) {
	t.Helper()
	if body == nil {
		body = []byte{}
	}
	hdr := f.signUser(t, method, path, body)
	req, err := http.NewRequest(method, "http://broker"+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func (f *knownOutage) userCallDebug(t *testing.T, method, path string, body []byte) (int, string) {
	t.Helper()
	code, raw := f.userCall(t, method, path, body)
	return code, string(raw)
}

func (f *knownOutage) stopSandbox(t *testing.T) (int, []byte) {
	t.Helper()
	return f.userCall(t, http.MethodPost, "/api/sandbox/sbx-1/stop", nil)
}
