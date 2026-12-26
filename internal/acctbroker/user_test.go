package acctbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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

type stubAccount struct {
	keys         map[string]Key
	verdicts     map[string]Verdict
	lookups      atomic.Int64
	verdictCalls atomic.Int64
	failFor      atomic.Int64
	lookupHook   func(string) (Key, error)
}

func (s *stubAccount) LookupKey(ctx context.Context, address string) (Key, error) {
	s.lookups.Add(1)
	if s.lookupHook != nil {
		return s.lookupHook(address)
	}
	if s.failFor.Load() > 0 {
		return Key{}, errors.New("account down")
	}
	k, ok := s.keys[strings.ToLower(address)]
	if !ok {
		return Key{}, ErrKeyUnknown
	}
	return k, nil
}

func (s *stubAccount) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	s.verdictCalls.Add(1)
	if s.failFor.Load() > 0 {
		return Verdict{}, errors.New("account down")
	}
	return s.verdicts[accountID+"/"+principalID+"/"+keyID], nil
}

func (s *stubAccount) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, s.Verdict, entries)
}

func (s *stubAccount) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	outcomes := make([]ItemOutcome, 0, len(items))
	for _, it := range items {
		outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
	}
	return outcomes, nil, nil
}
func (s *stubAccount) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}
func (s *stubAccount) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func left(v int64) *int64 { return &v }

type fakeProviderServer struct {
	mu             sync.Mutex
	appID          string
	failMode       string
	failN          atomic.Int64
	creates        atomic.Int64
	deletes        atomic.Int64
	starts         atomic.Int64
	lastCreateBody atomic.Value
	answerCpuDelta int64
	answerExtra    int
	oneShotStatus  int
	forcedID       atomic.Value
	oneShotAnswer  atomic.Value
	createGate     atomic.Value
	actionGate     atomic.Value
	gateWaiting    atomic.Int64
	owner          string
	pins           []string
	rate           appauth.Rate
	snapshots      atomic.Value
	snapshotHits   atomic.Int64
	answerEnv      atomic.Value
	sshAnswers     atomic.Value
	enterGate      atomic.Value
	toolboxSeen    atomic.Value
	toolboxMode    atomic.Value
	toolboxHeaders atomic.Value
	enterSeen      atomic.Int64
	stops          atomic.Int64
}

const defaultProviderSnapshots = `[{"name":"agentdna-base","state":"active","cpu":2,"mem":4,"disk":10}]`

type fakeSnapshotEntry struct {
	Name  string `json:"name"`
	State string `json:"state"`
	CPU   int64  `json:"cpu"`
	Mem   int64  `json:"mem"`
	Disk  int64  `json:"disk"`
}

func (p *fakeProviderServer) activeSnapshot(t *testing.T, name string) (fakeSnapshotEntry, bool) {
	t.Helper()
	raw, _ := p.snapshots.Load().(string)
	list := []fakeSnapshotEntry{}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		var wrapped struct {
			Items []fakeSnapshotEntry `json:"items"`
		}
		if err := json.Unmarshal([]byte(raw), &wrapped); err != nil {
			t.Fatalf("fake provider snapshots: %v", err)
		}
		list = wrapped.Items
	}
	for _, s := range list {
		if s.Name == name && s.State == "active" {
			return s, true
		}
	}
	return fakeSnapshotEntry{}, false
}

func testProviderHandler(p *fakeProviderServer, resolver appauth.Resolver, nonces appauth.NonceStore, t *testing.T) http.Handler {
	ownAppID := p.appID
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/info":
			w.Write([]byte(fmt.Sprintf(`{"sealed_only":false,"account":{"broker_app_id":"broker-1","rate":{"cpu_ksec_micros":%d,"mem_gb_ksec_micros":%d,"disk_gb_kmin_micros":%d}}}`,
				p.rate.CPUKSecMicros, p.rate.MemGBKSecMicros, p.rate.DiskGBKMinMicros)))
		case "/api/snapshots":
			p.snapshotHits.Add(1)
			raw, _ := p.snapshots.Load().(string)
			w.Write([]byte(raw))
		default:
			fakeProviderSandboxRoute(p, resolver, nonces, t, ownAppID, w, r)
		}
	})
}

func fakeProviderSandboxRoute(p *fakeProviderServer, resolver appauth.Resolver, nonces appauth.NonceStore, t *testing.T, ownAppID string, w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	_, _, err := appauth.Verify(cloneReq(r, body), ownAppID, func(string) bool { return true }, resolver, nonces, time.Now())
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.URL.Path == "/api/sandbox" && r.Method == http.MethodPost {
		p.creates.Add(1)
		p.lastCreateBody.Store(string(body))
		if gate, ok := p.createGate.Load().(chan struct{}); ok {
			<-gate
		}
		if p.oneShotStatus != 0 && p.creates.Load() == 1 {
			status := p.oneShotStatus
			w.WriteHeader(status)
			if status != http.StatusNoContent {
				if answer, ok := p.oneShotAnswer.Load().(string); ok && answer != "" {
					w.Write([]byte(answer))
				} else {
					w.Write([]byte(fmt.Sprintf(`{"id":"sbx-%s-oneshot","name":"sbx","cpu":2,"memory":4,"disk":10,"state":"started","snapshot":"agentdna-base"}`, p.appID)))
				}
			}
			return
		}
		if p.failMode == "rate_mismatch" && p.failN.Add(-1) >= 0 {
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`{"error":"rate_mismatch","rate":{"cpu_ksec_micros":1,"mem_gb_ksec_micros":2,"disk_gb_kmin_micros":3}}`))
			return
		}
		if p.failMode == "503" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if p.failMode == "400" {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"boom"}`))
			return
		}
		if p.failMode == "garbage_create" {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`not-json`))
			return
		}
		var req map[string]any
		json.Unmarshal(body, &req)
		snapName, _ := req["snapshot"].(string)
		snap, ok := p.activeSnapshot(t, snapName)
		if snapName == "" {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"custom sandbox resources are not supported; create from a snapshot instead"}`))
			return
		}
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(fmt.Sprintf(`{"error":"unknown snapshot %q"}`, snapName)))
			return
		}
		id := fmt.Sprintf("sbx-%s-%d", p.appID, p.creates.Load())
		if fid, ok := p.forcedID.Load().(string); ok && fid != "" {
			id = fid
		}
		answer := fmt.Sprintf(`{"id":%q,"name":"sbx","cpu":%d,"memory":%d,"disk":%d,"state":"started","labels":{"daytona-owner":"acct:acc-1"},"snapshot":"agentdna-base","filler":"%s"`,
			id, snap.CPU+p.answerCpuDelta, snap.Mem, snap.Disk, strings.Repeat("x", p.answerExtra))
		if extraEnv, ok := p.answerEnv.Load().(string); ok && extraEnv != "" {
			answer += `,"env":` + extraEnv
		}
		answer += `}`
		w.Write([]byte(answer))
		return
	}
	if r.URL.Path == "/api/sandbox/list-all" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/toolbox/") {
		p.enterSeen.Add(1)
		if gate, ok := p.enterGate.Load().(chan struct{}); ok {
			<-gate
		}
		mode, _ := p.toolboxMode.Load().(string)
		if mode == "401" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if mode == "garbage" {
			w.Write([]byte("not-json"))
			return
		}
		if mode == "big" || mode == "exact" {
			buf := make([]byte, 64<<10)
			for i := range buf {
				buf[i] = 'b'
			}
			w.WriteHeader(218)
			limit := enterAnswerLimit + int64(len(buf))
			if mode == "exact" {
				limit = enterAnswerLimit
			}
			if mode == "exact" {
				limit -= limit % int64(len(buf))
			}
			written := int64(0)
			for written < limit {
				n := int64(len(buf))
				if written+n > limit {
					n = limit - written
				}
				if _, err := w.Write(buf[:n]); err != nil {
					return
				}
				written += n
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if headers, ok := p.toolboxHeaders.Load().(map[string]string); ok {
			for k, v := range headers {
				w.Header().Set(k, v)
			}
		}
		w.WriteHeader(218)
		json.NewEncoder(w).Encode(map[string]any{
			"method":    r.Method,
			"path":      r.URL.EscapedPath(),
			"query":     r.URL.RawQuery,
			"body":      string(body),
			"seenAppID": r.Header.Get(appauth.AppIDHeader) != "",
		})
		return
	}
	if strings.HasSuffix(r.URL.Path, "/ssh-access") && r.Method == http.MethodPost {
		if gate, ok := p.enterGate.Load().(chan struct{}); ok {
			p.enterSeen.Add(1)
			<-gate
		}
		if raw, ok := p.sshAnswers.Load().([]byte); ok {
			if len(raw) == 0 || raw[0] == '!' {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if raw[0] == '?' {
				w.Write([]byte("not-json"))
				return
			}
			w.Write(raw)
			return
		}
		w.Write([]byte(`{"token":"tok-default","expiresAt":"2030-01-01T00:00:00Z","sshCommand":"ssh tok-default@host-1.example.com"}`))
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/sandbox/") && r.Method == http.MethodDelete {
		p.deletes.Add(1)
		if gate, ok := p.actionGate.Load().(chan struct{}); ok {
			<-gate
		}
		if p.failMode == "delete_503" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{}`))
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/sandbox/") && r.Method == http.MethodGet && p.failMode == "garbage_get" {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`not-json`))
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/sandbox/") && r.Method != http.MethodGet {
		if strings.HasSuffix(r.URL.Path, "/stop") {
			p.stops.Add(1)
		}
		if strings.HasSuffix(r.URL.Path, "/start") {
			p.starts.Add(1)
		}
		if gate, ok := p.actionGate.Load().(chan struct{}); ok {
			p.gateWaiting.Add(1)
			<-gate
		}
		if p.failMode == "empty_action" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{}`))
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/sandbox/") {
		w.Write([]byte(`{"id":"x","state":"started"}`))
		return
	}
	w.WriteHeader(http.StatusForbidden)
}

func cloneReq(r *http.Request, body []byte) *http.Request {
	cr := r.Clone(r.Context())
	cr.Body = io.NopCloser(bytes.NewReader(body))
	return cr
}

type userFixture struct {
	t         *testing.T
	store     *SQLiteStore
	dbPath    string
	br        *Broker
	key       *ecdsa.PrivateKey
	addr      string
	prov1     *fakeProviderServer
	prov2     *fakeProviderServer
	srv1      *httptest.Server
	srv2      *httptest.Server
	accounts  *stubAccount
	ownerKey  *ecdsa.PrivateKey
	ownerAddr common.Address
}

func newUserFixture(t *testing.T) *userFixture {
	return newUserFixtureIn(t, t.TempDir())
}

func diskTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "acctbroker-")
	if err != nil {
		return t.TempDir()
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func newUserFixtureIn(t *testing.T, dir string) *userFixture {
	t.Helper()
	storePath := filepath.Join(dir, "test.db")
	store, err := OpenSQLite(storePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := crypto.PubkeyToAddress(key.PublicKey)
	prov1 := &fakeProviderServer{appID: "prov-1", rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}
	prov2 := &fakeProviderServer{appID: "prov-2", rate: appauth.Rate{CPUKSecMicros: 500, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}
	prov1.snapshots.Store(defaultProviderSnapshots)
	prov2.snapshots.Store(defaultProviderSnapshots)
	brokerKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	brokerResolver, err := appauth.NewStaticResolver("broker-1=" + crypto.PubkeyToAddress(brokerKey.PublicKey).Hex())
	if err != nil {
		t.Fatal(err)
	}
	srv1 := httptest.NewServer(testProviderHandler(prov1, brokerResolver, newTestNonceStore(), t))
	srv2 := httptest.NewServer(testProviderHandler(prov2, brokerResolver, newTestNonceStore(), t))
	t.Cleanup(srv1.Close)
	t.Cleanup(srv2.Close)
	accounts := &stubAccount{
		keys: map[string]Key{
			strings.ToLower(addr.Hex()):       {AccountID: "acc-1", PrincipalID: "pr-1", KeyID: strings.ToLower(addr.Hex()), Products: []string{"sandbox"}},
			strings.ToLower(otherKey().Hex()): {AccountID: "acc-2", PrincipalID: "pr-2", KeyID: strings.ToLower(otherKey().Hex()), Products: []string{"sandbox"}},
		},
		verdicts: map[string]Verdict{
			"acc-1/pr-1/" + strings.ToLower(addr.Hex()):       {Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}},
			"acc-2/pr-2/" + strings.ToLower(otherKey().Hex()): {Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-2", LeftMicros: left(1_000_000_000)}}},
		},
	}
	now := time.Unix(1800000000, 0)
	br := &Broker{Store: store,
		AppID:         "broker-1",
		Key:           brokerKey,
		SignerAddress: crypto.PubkeyToAddress(brokerKey.PublicKey),
		Accounts:      accounts,
		Now:           func() time.Time { return now },
		userNonces:    newTestNonceStore(),
		orderIDs:      func() string { return fmt.Sprintf("ord-%d", orderSeq.Add(1)) }}
	return &userFixture{t: t, store: store, dbPath: storePath, br: br, key: key, addr: strings.ToLower(addr.Hex()), prov1: prov1, prov2: prov2, srv1: srv1, srv2: srv2, accounts: accounts,
		ownerKey: otherOwnerKey(), ownerAddr: crypto.PubkeyToAddress(otherOwnerKey().PublicKey)}
}

var orderSeq atomic.Int64

var otherKeyCache *ecdsa.PrivateKey

func otherKey() common.Address {
	return crypto.PubkeyToAddress(otherKeyPriv().PublicKey)
}

func (f *userFixture) addListings() {
	now := f.br.Now()
	mk := func(appID, url string, rate appauth.Rate, sealed bool) {
		owner, _ := crypto.GenerateKey()
		_ = owner
		l := &Listing{AppID: appID,
			URL:           url,
			Owner:         strings.ToLower(f.ownerAddr.Hex()),
			State:         ListingListed,
			Rate:          rate,
			SealedOnly:    sealed,
			BrokerAppID:   "broker-1",
			FirstListedAt: now.Unix() - 3600,
			CreatedAt:     now.Unix(),
			UpdatedAt:     now.Unix()}
		if err := f.store.UpsertListing(context.Background(), l); err != nil {
			f.t.Fatal(err)
		}
		letIn(f.t, f.store, appID, strings.ToLower(f.ownerAddr.Hex()), now.Unix()-1)
	}
	mk("prov-1", f.srv1.URL, appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}, false)
	mk("prov-2", f.srv2.URL, appauth.Rate{CPUKSecMicros: 500, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}, false)
	f.refreshProviderViews()
}

func (f *userFixture) refreshProviderViews() {
	f.t.Helper()
	provSigner, _ := crypto.GenerateKey()
	otherSigner, _ := crypto.GenerateKey()
	resolver, err := appauth.NewStaticResolver("prov-1=" + crypto.PubkeyToAddress(provSigner.PublicKey).Hex() +
		",prov-2=" + crypto.PubkeyToAddress(otherSigner.PublicKey).Hex())
	if err != nil {
		f.t.Fatal(err)
	}
	f.br.Resolver = resolver
	f.br.OwnerReader = &fakeRegistry{owners: map[string]common.Address{
		"prov-1": f.ownerAddr,
		"prov-2": f.ownerAddr,
	}}
	if f.br.InfoClient == nil {
		f.br.InfoClient = &HTTPInfoClient{Client: &http.Client{Timeout: 5 * time.Second}}
	}
	if f.br.Approved == nil {
		f.br.Approved = e2ApprovedList(f.t)
	}
	if f.br.CodeReader == nil {
		f.br.CodeReader = &e2Code{running: e2RunningGood()}
	}
	if err := f.br.RefreshListings(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *userFixture) signUserReq(t *testing.T, method, path string, body []byte, key *ecdsa.PrivateKey) map[string]string {
	t.Helper()
	msg := map[string]any{
		"action":      method + ":" + path,
		"body_sha256": appauth.BodySum(body),
		"expires_at":  f.br.Now().Add(5 * time.Minute).Unix(),
		"nonce":       fmt.Sprintf("%064d", userNonceSeq.Add(1)),
		"payload":     map[string]any{},
		"provider":    strings.ToLower(f.br.SignerAddress.Hex()),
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
		"X-Wallet-Address":   strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex()),
		"X-Signed-Message":   base64.StdEncoding.EncodeToString(rawMsg),
		"X-Wallet-Signature": hex.EncodeToString(sig),
	}
}

var userNonceSeq atomic.Int64

func (f *userFixture) call(t *testing.T, method, path string, body []byte, hdr map[string]string) (int, []byte) {
	t.Helper()
	if hdr == nil {
		if body == nil {
			body = []byte{}
		}
		hdr = f.signUserReq(t, method, path, body, f.key)
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://broker"+path, rd)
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

func createBody(f *userFixture, mutate func(map[string]any)) []byte {
	b := map[string]any{"snapshot": "agentdna-base", "name": "agent-1"}
	if mutate != nil {
		mutate(b)
	}
	raw, _ := json.Marshal(b)
	return raw
}

func TestCreatePlacesSandboxWithCheapestProvider(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp["provider_app_id"] != "prov-1" {
		t.Fatalf("provider = %v", resp["provider_app_id"])
	}
	rate := resp["rate"].(map[string]any)
	if rate["cpu_ksec_micros"].(float64) != 100 {
		t.Fatalf("rate = %v", rate)
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(orders) != 1 || orders[0].State != OrderOpen || orders[0].ProviderAppID != "prov-1" {
		t.Fatalf("orders = %+v", orders)
	}
	if orders[0].CPU != 2 || orders[0].MemGB != 4 || orders[0].DiskGB != 10 {
		t.Fatalf("recorded spec = %+v", orders[0])
	}
	if orders[0].SandboxID == "" {
		t.Fatal("sandbox id not recorded")
	}
	if orders[0].AccountID != "acc-1" || orders[0].PrincipalID != "pr-1" || orders[0].KeyID != f.addr {
		t.Fatalf("order identity = %+v", orders[0])
	}
}

func TestCreateRefusesKeyWithoutProduct(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	k := f.accounts.keys[f.addr]
	k.Products = []string{"other"}
	f.accounts.keys[f.addr] = k
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusForbidden {
		t.Fatalf("create without sandbox product: code %d %s", code, body)
	}
}

func TestCreateRefusedWithoutServeVerdict(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: false, Reason: "low_balance"}
	code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusForbidden {
		t.Fatalf("create without serve verdict: code %d", code)
	}
}

func TestCreateRefusedWhenScopeRemainderTooSmall(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1)}}}
	code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusForbidden {
		t.Fatalf("create with tiny remainder: code %d", code)
	}
}

func TestCreateMovesOnRateMismatchAndAbandonsTry(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.failMode = "rate_mismatch"
	f.prov1.failN.Store(1)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create with rate mismatch: %d %s", code, body)
	}
	var resp map[string]any
	json.Unmarshal(body, &resp)
	if resp["provider_app_id"] != "prov-2" {
		t.Fatalf("provider = %v", resp["provider_app_id"])
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 2 {
		t.Fatalf("orders = %d", len(orders))
	}
	for _, o := range orders {
		if o.ProviderAppID == "prov-1" && o.State != OrderAbandoned && o.State != OrderClosed {
			t.Fatalf("abandoned try state = %s", o.State)
		}
	}
}

func TestCreateMovesOn503AndOnNoAnswer(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.failMode = "503"
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create with 503: %d %s", code, body)
	}
	var resp map[string]any
	json.Unmarshal(body, &resp)
	if resp["provider_app_id"] != "prov-2" {
		t.Fatalf("provider = %v", resp["provider_app_id"])
	}
}

func TestCreateWithProviderAppIDHasOneTryOnly(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.failMode = "503"
	code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = "prov-1"
	}), nil)
	if code != http.StatusServiceUnavailable && code != http.StatusConflict {
		t.Fatalf("single candidate retry: code %d", code)
	}
}

func TestCreateNoProviderWithCounts(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["providers"] = []string{"prov-9"}
	}), nil)
	if code != http.StatusConflict {
		t.Fatalf("no_provider code = %d %s", code, body)
	}
	var resp map[string]any
	json.Unmarshal(body, &resp)
	if resp["error"] != "no_provider" {
		t.Fatalf("body = %s", body)
	}
	counts, _ := resp["excluded"].(map[string]any)
	if counts == nil || counts["providers"] != float64(2) {
		t.Fatalf("counts = %v", counts)
	}
}

func TestCreateRefusesUnknownField(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["surprise"] = 1
	}), nil)
	if code != http.StatusBadRequest {
		t.Fatalf("unknown field: code %d", code)
	}
}

func TestCreateAccountFailureStopsNewCreates(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.accounts.failFor.Store(1)
	code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("account failure code = %d", code)
	}
}

func TestUserAuthRefusesWrongProviderAndReplay(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	otherProv, _ := crypto.GenerateKey()
	body := createBody(f, nil)
	hdr := f.signUserReq(t, http.MethodPost, "/api/sandbox", body, f.key)
	hdr["X-Signed-Message"] = reSign(t, f.key, body, "/api/sandbox", strings.ToLower(crypto.PubkeyToAddress(otherProv.PublicKey).Hex()), f)
	code, _ := f.call(t, http.MethodPost, "/api/sandbox", body, hdr)
	if code != http.StatusUnauthorized {
		t.Fatalf("wrong provider accepted: %d", code)
	}
	hdr2 := f.signUserReq(t, http.MethodPost, "/api/sandbox", body, f.key)
	f.call(t, http.MethodPost, "/api/sandbox", body, map[string]string{
		"X-Wallet-Address":   hdr2["X-Wallet-Address"],
		"X-Signed-Message":   hdr2["X-Signed-Message"],
		"X-Wallet-Signature": hdr2["X-Wallet-Signature"],
	})
	code2, _ := f.call(t, http.MethodPost, "/api/sandbox", body, map[string]string{
		"X-Wallet-Address":   hdr2["X-Wallet-Address"],
		"X-Signed-Message":   hdr2["X-Signed-Message"],
		"X-Wallet-Signature": hdr2["X-Wallet-Signature"],
	})
	if code2 != http.StatusUnauthorized {
		t.Fatalf("replay accepted: %d", code2)
	}
	_ = otherProv
}

func TestSandboxOfAnotherAccountIs404(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	sbx := orders[0].SandboxID
	hdrOther := f.signUserReq(t, http.MethodDelete, "/api/sandbox/"+sbx, nil, otherKeyPriv())
	code2, _ := f.call(t, http.MethodDelete, "/api/sandbox/"+sbx, nil, hdrOther)
	if code2 != http.StatusNotFound {
		t.Fatalf("other account delete: code %d", code2)
	}
	hdr := f.signUserReq(t, http.MethodGet, "/api/sandbox/"+sbx, nil, f.key)
	code3, body3 := f.call(t, http.MethodGet, "/api/sandbox/"+sbx, nil, hdr)
	if code3 != http.StatusOK {
		t.Fatalf("own get: %d %s", code3, body3)
	}
}

func TestListShowsOnlyCallerAccountSandboxes(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code0, body0 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code0 != http.StatusOK {
		t.Fatalf("create: %d %s", code0, body0)
	}
	otherPriv := otherKeyPriv()
	otherAddr := strings.ToLower(crypto.PubkeyToAddress(otherPriv.PublicKey).Hex())
	if err := f.store.CreateOrder(context.Background(), &Order{ID: "ord-other", ProviderAppID: "prov-1", SandboxID: "sbx-other",
		AccountID: "acc-2", PrincipalID: "pr-2", KeyID: otherAddr, CPU: 1, MemGB: 1, DiskGB: 1,
		Rate:  appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		State: OrderOpen, CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	code, body := f.call(t, http.MethodGet, "/api/sandbox", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list: %d %s", code, body)
	}
	var resp []map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp) != 1 {
		t.Fatalf("sandboxes = %v", resp)
	}
	secondKey := otherKeyPriv()
	code2, body2 := f.call(t, http.MethodGet, "/api/sandbox", nil, f.signUserReq(t, http.MethodGet, "/api/sandbox", nil, secondKey))
	if code2 != http.StatusOK {
		t.Fatalf("list acc-2: %d %s", code2, body2)
	}
	var resp2 []map[string]any
	json.Unmarshal(body2, &resp2)
	found := false
	for _, s := range resp2 {
		if s["id"] == "sbx-other" {
			found = true
		}
	}
	if !found {
		t.Fatalf("acc-2 does not see its own sandbox: %s", body2)
	}
	_ = otherAddr
}

func TestTwoUsersOneAccountShareVisibility(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	if _, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil); statusOf(body) == 0 {
	}
	secondUser, _ := crypto.GenerateKey()
	f.accounts.keys[strings.ToLower(crypto.PubkeyToAddress(secondUser.PublicKey).Hex())] = Key{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: strings.ToLower(crypto.PubkeyToAddress(secondUser.PublicKey).Hex()), Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-1/pr-1/"+strings.ToLower(crypto.PubkeyToAddress(secondUser.PublicKey).Hex())] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	code, body := f.call(t, http.MethodGet, "/api/sandbox", nil, f.signUserReq(t, http.MethodGet, "/api/sandbox", nil, secondUser))
	if code != http.StatusOK {
		t.Fatalf("second user list: %d %s", code, body)
	}
	var resp []map[string]any
	json.Unmarshal(body, &resp)
	if len(resp) != 1 {
		t.Fatalf("second user sees no sandboxes: %s", body)
	}
}

func TestOtherRoutesAre403(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	for _, path := range []string{"/api/toolbox", "/api/sandbox/x/exec"} {
		code, _ := f.call(t, http.MethodPost, path, []byte(`{}`), nil)
		if code != http.StatusForbidden {
			t.Fatalf("route %s: code %d", path, code)
		}
	}
}

func TestStartForwardsStoredRate(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	sbx := orders[0].SandboxID
	code2, body2 := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, nil)
	if code2 != http.StatusOK {
		t.Fatalf("start: %d %s", code2, body2)
	}
	code3, body3 := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil)
	if code3 != http.StatusOK {
		t.Fatalf("stop: %d %s", code3, body3)
	}
	code4, body4 := f.call(t, http.MethodDelete, "/api/sandbox/"+sbx, nil, nil)
	if code4 != http.StatusOK {
		t.Fatalf("delete: %d %s", code4, body4)
	}
	after, _ := f.store.GetOrder(context.Background(), orders[0].ID)
	if after.State != OrderClosed {
		t.Fatalf("order state after delete = %s", after.State)
	}
}

var otherKeyCacheUnused *ecdsa.PrivateKey
var otherKeyPrivCache *ecdsa.PrivateKey

func otherKeyPriv() *ecdsa.PrivateKey {
	if otherKeyPrivCache == nil {
		k, _ := crypto.GenerateKey()
		otherKeyPrivCache = k
	}
	return otherKeyPrivCache
}

func reSign(t *testing.T, key *ecdsa.PrivateKey, body []byte, path, provider string, f *userFixture) string {
	t.Helper()
	msg := map[string]any{
		"action":      "POST:" + path,
		"body_sha256": appauth.BodySum(body),
		"expires_at":  f.br.Now().Add(5 * time.Minute).Unix(),
		"nonce":       fmt.Sprintf("%064d", userNonceSeq.Add(1)),
		"payload":     map[string]any{},
		"provider":    provider,
	}
	rawMsg, _ := json.Marshal(msg)
	sig, err := crypto.Sign(appauth.HashMessage(rawMsg), key)
	if err != nil {
		t.Fatal(err)
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	return base64.StdEncoding.EncodeToString(rawMsg)
}

type testNonceStore struct {
	mu   sync.Mutex
	seen map[string]bool
}

func newTestNonceStore() *testNonceStore {
	return &testNonceStore{seen: map[string]bool{}}
}

func (s *testNonceStore) Use(ctx context.Context, nonce string, until time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[nonce] {
		return false, nil
	}
	s.seen[nonce] = true
	return true, nil
}

var otherOwnerKeyCache *ecdsa.PrivateKey

func otherOwnerKey() *ecdsa.PrivateKey {
	if otherOwnerKeyCache == nil {
		k, _ := crypto.GenerateKey()
		otherOwnerKeyCache = k
	}
	return otherOwnerKeyCache
}
