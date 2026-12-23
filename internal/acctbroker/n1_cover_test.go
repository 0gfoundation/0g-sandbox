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
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

func n1Fixture(t *testing.T) *userFixture {
	t.Helper()
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "n1.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	return n1FixtureOnStoreKey(t, store, nil)
}

func n1FixtureOnStoreKey(t *testing.T, store *SQLiteStore, brokerKey *ecdsa.PrivateKey) *userFixture {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	other := strings.ToLower(otherKey().Hex())
	prov1 := &fakeProviderServer{appID: "prov-1", rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}
	prov2 := &fakeProviderServer{appID: "prov-2", rate: appauth.Rate{CPUKSecMicros: 500, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}
	prov1.snapshots.Store(defaultProviderSnapshots)
	prov2.snapshots.Store(defaultProviderSnapshots)
	if brokerKey == nil {
		brokerKey, err = crypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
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
			addr:  {AccountID: "acc-1", PrincipalID: "pr-1", KeyID: addr, Products: []string{"sandbox"}},
			other: {AccountID: "acc-2", PrincipalID: "pr-2", KeyID: other, Products: []string{"sandbox"}},
		},
		verdicts: map[string]Verdict{
			"acc-1/pr-1/" + addr:  {Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}},
			"acc-2/pr-2/" + other: {Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-2", LeftMicros: left(1_000_000_000)}}},
		},
	}
	now := time.Unix(1800000000, 0)
	br := &Broker{
		Store: store, AppID: "broker-1", ChainID: 16602,
		Registry:      "0x1234567890123456789012345678901234567890",
		Key:           brokerKey,
		SignerAddress: crypto.PubkeyToAddress(brokerKey.PublicKey),
		Accounts:      accounts,
		Now:           func() time.Time { return now },
		userNonces:    newTestNonceStore(),
		orderIDs:      func() string { return fmt.Sprintf("n1-%d", orderSeq.Add(1)) },
	}
	return &userFixture{t: t, store: store, br: br, key: key, addr: addr,
		prov1: prov1, prov2: prov2, srv1: srv1, srv2: srv2, accounts: accounts,
		ownerKey: otherOwnerKey(), ownerAddr: crypto.PubkeyToAddress(otherOwnerKey().PublicKey)}
}

func (f *userFixture) n1SetServeLeft(micros int64) {
	f.t.Helper()
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(micros)}}}
}

func n1Cost10(t *testing.T, rate appauth.Rate) int64 {
	t.Helper()
	cost, ok := checkedPrecheckCost(2, 4, 10, &rate)
	if !ok {
		t.Fatal("the test sandbox's ten minutes do not compute")
	}
	return cost
}

func n1Call(t *testing.T, f *userFixture, key *ecdsa.PrivateKey, method, path string, body []byte) (int, []byte) {
	t.Helper()
	if body == nil {
		body = []byte{}
	}
	hdr := f.signUserReq(t, method, path, body, key)
	return f.call(t, method, path, body, hdr)
}

func n1RestWindow(t *testing.T, f *userFixture, provider, sandbox string, windowStart int64) {
	t.Helper()
	n1Window(t, f, provider, sandbox, windowStart, 0)
}

func n1Window(t *testing.T, f *userFixture, provider, sandbox string, windowStart, runSecs int64) {
	t.Helper()
	row := windowRow{SandboxID: sandbox, WindowStart: windowStart,
		ItemJSON: []byte(`{}`), AnswerJSON: []byte(`{"verdict":"continue"}`), AccountItems: []byte(`[]`), RunSecs: runSecs}
	if _, err := f.store.InsertUsageWindowsBatch(context.Background(), provider, []windowRow{row}); err != nil {
		t.Fatal(err)
	}
}

func n1AddSecondKey(t *testing.T, f *userFixture) *ecdsa.PrivateKey {
	t.Helper()
	priv, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := strings.ToLower(crypto.PubkeyToAddress(priv.PublicKey).Hex())
	f.accounts.keys[addr] = Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: addr, Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-1/pr-1/"+addr] = Verdict{Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	return priv
}

func n1OpenOrder(t *testing.T, f *userFixture, id, sandbox, principal, key string) {
	t.Helper()
	o := &Order{ID: id, ProviderAppID: "prov-1", SandboxID: sandbox, AccountID: "acc-1",
		PrincipalID: principal, KeyID: key, CPU: 2, MemGB: 4, DiskGB: 10,
		Rate:  appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		State: OrderOpen, CreatedAt: 1799990000, UpdatedAt: 1799990000, OpenedAt: 1799990000}
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
}

func n1SandboxIDs(t *testing.T, f *userFixture) []string {
	t.Helper()
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, o := range orders {
		if o.SandboxID != "" {
			out = append(out, o.SandboxID)
		}
	}
	return out
}

func n1Insufficient(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("body is not json: %s", body)
	}
	if parsed["error"] != "insufficient_balance" {
		t.Fatalf("body = %s", body)
	}
	return parsed
}

func TestN1SecondCreateIsRefusedWhileTheFirstRuns(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := n1Cost10(t, f.prov1.rate)
	f.n1SetServeLeft(cost + 130)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("first create: %d %s", code, body)
	}
	code2, body2 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code2 != http.StatusForbidden {
		t.Fatalf("second create while the first runs: %d %s", code2, body2)
	}
	parsed := n1Insufficient(t, body2)
	if parsed["needed_micros"] != float64(2*cost) || parsed["left_micros"] != float64(cost+130) {
		t.Fatalf("refusal body = %s", body2)
	}
	if f.prov1.creates.Load()+f.prov2.creates.Load() != 1 {
		t.Fatal("the refused create reached a provider")
	}
	sbx := n1SandboxIDs(t, f)[0]
	code3, body3 := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil)
	if code3 != http.StatusOK {
		t.Fatalf("stop: %d %s", code3, body3)
	}
	n1Window(t, f, "prov-1", sbx, f.br.Now().Unix(), 30)
	n1RestWindow(t, f, "prov-1", sbx, f.br.Now().Unix()+60)
	code4, body4 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code4 != http.StatusOK {
		t.Fatalf("create after the first is at rest: %d %s", code4, body4)
	}
	second := n1SandboxIDs(t, f)
	var newest string
	for _, id := range second {
		if id != sbx {
			newest = id
		}
	}
	code5, body5 := f.call(t, http.MethodDelete, "/api/sandbox/"+newest, nil, nil)
	if code5 != http.StatusOK {
		t.Fatalf("delete: %d %s", code5, body5)
	}
	code6, body6 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code6 != http.StatusOK {
		t.Fatalf("create after the delete: %d %s", code6, body6)
	}
}

func TestN1TwentyCreatesAtOnceGetOnlyWhatTheMoneyCovers(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := n1Cost10(t, f.prov1.rate)
	f.n1SetServeLeft(3 * cost)
	type result struct {
		code int
	}
	results := make([]result, 20)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
			results[i].code = code
		}(i)
	}
	wg.Wait()
	accepted, refused := 0, 0
	for _, r := range results {
		switch r.code {
		case http.StatusOK:
			accepted++
		case http.StatusForbidden:
			refused++
		default:
			t.Fatalf("unexpected answer %d", r.code)
		}
	}
	if f.prov1.creates.Load()+f.prov2.creates.Load() != 3 {
		t.Fatalf("creates that reached a provider = %d, want 3", f.prov1.creates.Load()+f.prov2.creates.Load())
	}
	if accepted != 3 || refused != 17 {
		t.Fatalf("accepted %d refused %d, want 3 and 17", accepted, refused)
	}
}

func TestN1StartOfAStoppedSandboxIsRefusedWhileAnotherRuns(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := n1Cost10(t, f.prov1.rate)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("first create: %d %s", code, body)
	}
	code2, body2 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code2 != http.StatusOK {
		t.Fatalf("second create: %d %s", code2, body2)
	}
	var first, second map[string]any
	if err := json.Unmarshal(body, &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body2, &second); err != nil {
		t.Fatal(err)
	}
	stopped := first["id"].(string)
	code3, body3 := f.call(t, http.MethodPost, "/api/sandbox/"+stopped+"/stop", nil, nil)
	if code3 != http.StatusOK {
		t.Fatalf("stop: %d %s", code3, body3)
	}
	n1RestWindow(t, f, "prov-1", stopped, f.br.Now().Unix()+60)
	starter := n1AddSecondKey(t, f)
	f.n1SetServeLeft(cost + 130)
	f.accounts.verdicts["acc-1/pr-1/"+strings.ToLower(crypto.PubkeyToAddress(starter.PublicKey).Hex())] = Verdict{Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(cost + 130)}}}
	creates := f.prov1.creates.Load() + f.prov2.creates.Load()
	code4, body4 := n1Call(t, f, starter, http.MethodPost, "/api/sandbox/"+stopped+"/start", nil)
	if code4 != http.StatusForbidden {
		t.Fatalf("start while another runs: %d %s", code4, body4)
	}
	parsed := n1Insufficient(t, body4)
	if parsed["needed_micros"] != float64(2*cost) || parsed["left_micros"] != float64(cost+130) {
		t.Fatalf("refusal body = %s", body4)
	}
	if f.prov1.creates.Load()+f.prov2.creates.Load() != creates {
		t.Fatal("the refused start reached a provider")
	}
	if f.prov1.starts.Load()+f.prov2.starts.Load() != 0 {
		t.Fatal("the refused start reached a provider's start route")
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range orders {
		if o.SandboxID == stopped && (o.KeyID != f.addr || o.PrincipalID != "pr-1") {
			t.Fatalf("the refused start moved the order: %+v", o)
		}
	}
}

func TestN1StartOfTheOnlySandboxIsNotCountedTwice(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := n1Cost10(t, f.prov1.rate)
	f.n1SetServeLeft(cost)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create with exactly ten minutes: %d %s", code, body)
	}
	sbx := n1SandboxIDs(t, f)[0]
	codeA, bodyA := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, nil)
	if codeA != http.StatusOK {
		t.Fatalf("start of the only running sandbox with exactly ten minutes left: %d %s", codeA, bodyA)
	}
	code2, body2 := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil)
	if code2 != http.StatusOK {
		t.Fatalf("stop: %d %s", code2, body2)
	}
	n1RestWindow(t, f, "prov-1", sbx, f.br.Now().Unix()-60)
	code3, body3 := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, nil)
	if code3 != http.StatusOK {
		t.Fatalf("start of the only sandbox with exactly ten minutes left: %d %s", code3, body3)
	}
	code4, body4 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code4 != http.StatusForbidden {
		t.Fatalf("a create while the restarted sandbox runs: %d %s", code4, body4)
	}
	n1Window(t, f, "prov-1", sbx, f.br.Now().Unix()+60, 30)
	n1RestWindow(t, f, "prov-1", sbx, f.br.Now().Unix()+120)
	code5, body5 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code5 != http.StatusOK {
		t.Fatalf("a create after the restarted sandbox rests again: %d %s", code5, body5)
	}
}

func TestN1KeyScopeCountsOnlyItsOrdersAndAccountScopeAll(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := n1Cost10(t, f.prov1.rate)
	n1OpenOrder(t, f, "n1-o1", "sbx-o1", "pr-1", f.addr)
	n1OpenOrder(t, f, "n1-o2", "sbx-o2", "pr-2", "key-2")
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true, Scopes: []Scope{
		{Kind: "key", ID: f.addr, LeftMicros: left(2 * cost)},
		{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)},
	}}
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create under a key scope that covers only that key's orders: %d %s", code, body)
	}
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true, Scopes: []Scope{
		{Kind: "key", ID: f.addr, LeftMicros: left(1_000_000_000)},
		{Kind: "account", ID: "acc-1", LeftMicros: left(2 * cost)},
	}}
	code2, body2 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code2 != http.StatusForbidden {
		t.Fatalf("create under an account scope that counts every order: %d %s", code2, body2)
	}
	parsed := n1Insufficient(t, body2)
	if parsed["needed_micros"] != float64(4*cost) {
		t.Fatalf("the account scope did not count every order: %s", body2)
	}
}

func TestN1BrokerRestartStillRefusesTheSecondCreate(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := n1Cost10(t, f.prov1.rate)
	f.n1SetServeLeft(cost + 130)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("first create: %d %s", code, body)
	}
	f2 := n1FixtureOnStoreKey(t, f.store, f.br.Key)
	f2.br.ProviderGateway = NewGateway(f2.br.Key, f2.br.AppID, false)
	f2.n1SetServeLeft(cost + 130)
	code2, body2 := f2.call(t, http.MethodPost, "/api/sandbox", createBody(f2, nil), nil)
	if code2 != http.StatusForbidden {
		t.Fatalf("second create after a broker restart: %d %s", code2, body2)
	}
	n1Insufficient(t, body2)
}

func TestN1RowsWrittenByThePreviousVersionCountAsRunning(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "old.db")
	old, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.db.Exec(`CREATE TABLE orders (
		id TEXT PRIMARY KEY,
		provider_app_id TEXT NOT NULL,
		sandbox_id TEXT NOT NULL DEFAULT '',
		account_id TEXT NOT NULL,
		principal_id TEXT NOT NULL,
		key_id TEXT NOT NULL DEFAULT '',
		cpu INTEGER NOT NULL DEFAULT 0,
		mem_gb INTEGER NOT NULL DEFAULT 0,
		disk_gb INTEGER NOT NULL DEFAULT 0,
		cpu_ksec_micros INTEGER NOT NULL DEFAULT 0,
		mem_gb_ksec_micros INTEGER NOT NULL DEFAULT 0,
		disk_gb_kmin_micros INTEGER NOT NULL DEFAULT 0,
		state TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		opened_at INTEGER NOT NULL DEFAULT 0,
		closed_at INTEGER NOT NULL DEFAULT 0,
		stop_count INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := old.db.Exec(`INSERT INTO orders (id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at,closed_at,stop_count)
		VALUES ('n1-old','prov-1','sbx-old','acc-1','pr-1','key-1',2,4,10,100,100,100,'open',1799990000,1799990000,1799990000,0,0)`); err != nil {
		t.Fatal(err)
	}
	var oldStartedAt int64
	if err := old.db.QueryRow(`SELECT started_at FROM orders WHERE id='n1-none'`).Scan(&oldStartedAt); err == nil || !strings.Contains(err.Error(), "no such column") {
		if err == nil {
			t.Fatal("started_at existed before the migration ran")
		}
		t.Fatalf("unexpected probe error: %v", err)
	}
	if err := old.Migrate(); err != nil {
		t.Fatalf("a database written by the previous version does not migrate: %v", err)
	}
	if err := old.db.QueryRow(`SELECT started_at FROM orders LIMIT 1`).Scan(&oldStartedAt); err != nil {
		t.Fatalf("the migrated orders table has no started_at: %v", err)
	}
	if oldStartedAt != 0 {
		t.Fatalf("started_at of an old row = %d, want 0", oldStartedAt)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := n1Cost10(t, f.prov1.rate)
	n1OpenOrder(t, f, "n1-old", "sbx-old", "pr-1", f.addr)
	f.n1SetServeLeft(cost + 130)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusForbidden {
		t.Fatalf("a create while a row of the previous version runs: %d %s", code, body)
	}
	parsed := n1Insufficient(t, body)
	if parsed["needed_micros"] != float64(2*cost) {
		t.Fatalf("the row of the previous version was not counted: %s", body)
	}
	f.n1SetServeLeft(2 * cost)
	code2, body2 := f.call(t, http.MethodPost, "/api/sandbox/sbx-old/start", nil, nil)
	if code2 != http.StatusOK {
		t.Fatalf("start of a row of the previous version: %d %s", code2, body2)
	}
	code3, body3 := f.call(t, http.MethodPost, "/api/sandbox/sbx-old/stop", nil, nil)
	if code3 != http.StatusOK {
		t.Fatalf("stop of a row of the previous version: %d %s", code3, body3)
	}
}

func TestN1AnAbandonedOrderOfA503DoesNotCount(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	prov2Cost := n1Cost10(t, f.prov2.rate)
	f.n1SetServeLeft(prov2Cost + 10)
	f.prov1.failMode = "503"
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create that moves to the second provider: %d %s", code, body)
	}
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp["provider_app_id"] != "prov-2" {
		t.Fatalf("provider = %v body %s", resp["provider_app_id"], body)
	}
	if f.prov1.creates.Load() != 1 || f.prov2.creates.Load() != 1 {
		t.Fatalf("creates: prov-1 %d prov-2 %d", f.prov1.creates.Load(), f.prov2.creates.Load())
	}
	code2, body2 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code2 != http.StatusForbidden {
		t.Fatalf("the create after the abandoned one: %d %s", code2, body2)
	}
	parsed := n1Insufficient(t, body2)
	if parsed["needed_micros"] != float64(prov2Cost+n1Cost10(t, f.prov1.rate)) {
		t.Fatalf("the abandoned order counted: %s", body2)
	}
}

func TestN1ConcurrentStartsOfTheSameSandboxCountItOnce(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := n1Cost10(t, f.prov1.rate)
	f.n1SetServeLeft(cost)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create with exactly ten minutes: %d %s", code, body)
	}
	sbx := n1SandboxIDs(t, f)[0]
	codes := make([]int, 5)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c, _ := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, nil)
			codes[i] = c
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("concurrent start %d: %d", i, c)
		}
	}
	code2, body2 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code2 != http.StatusForbidden {
		t.Fatalf("a create while the restarted sandbox runs: %d %s", code2, body2)
	}
}

type accountInterrupted struct {
	*stubAccount
	during func()
}

func (a accountInterrupted) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	a.during()
	return a.stubAccount.Verdict(ctx, accountID, principalID, keyID)
}

func TestAStartThatLosesToADeleteAnswersNotFound(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	n1OpenOrder(t, f, "order-1", "sbx-1", "pr-1", f.addr)
	f.br.Accounts = accountInterrupted{f.accounts, func() {
		if _, _, err := f.store.CloseOrderWithDelete(context.Background(), "order-1", "prov-1", "sbx-1", []byte(`{}`), f.br.Now().Unix()); err != nil {
			t.Error(err)
		}
	}}
	code, body := n1Call(t, f, f.key, http.MethodPost, "/api/sandbox/sbx-1/start", nil)
	if code != http.StatusNotFound {
		t.Fatalf("a start whose sandbox was deleted meanwhile: %d %s", code, body)
	}
	if f.prov1.starts.Load() != 0 {
		t.Fatal("the start of a deleted sandbox reached the provider")
	}
}
