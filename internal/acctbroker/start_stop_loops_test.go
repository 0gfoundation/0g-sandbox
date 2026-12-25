package acctbroker

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
	"net/http"
	"path/filepath"
)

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

func TestR4AnyUsableKeyOfAnAccountMayStartItsSandbox(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	keyB, _ := crypto.GenerateKey()
	addrB := strings.ToLower(crypto.PubkeyToAddress(keyB.PublicKey).Hex())
	f.accounts.keys[addrB] = Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: addrB, Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-1/pr-1/"+addrB] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1"}}}
	code, body := f.call(t, "POST", "/api/sandbox", []byte(`{"snapshot":"agentdna-base","name":"agent-1","provider_app_id":"prov-1"}`), nil)
	if code != 200 {
		t.Fatalf("create: %d %s", code, body)
	}
	var created map[string]any
	json.Unmarshal(body, &created)
	id, _ := created["id"].(string)
	hdrB := f.signUserReq(f.t, "POST", "/api/sandbox/"+id+"/start", []byte{}, keyB)
	code, body = f.call(t, "POST", "/api/sandbox/"+id+"/start", []byte{}, hdrB)
	if code != 200 {
		t.Fatalf("a usable key of the same account could not start the sandbox: %d %s", code, body)
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range orders {
		if o.SandboxID == id && o.KeyID != addrB {
			t.Fatalf("the start did not move the order's charging key to the starter's: %s", o.KeyID)
		}
	}
}

func TestR5StartRunsOnTheStarterKeysWithTheOrdersKeyStopped(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	sbx := orders[0].SandboxID
	keyB, _ := crypto.GenerateKey()
	addrB := strings.ToLower(crypto.PubkeyToAddress(keyB.PublicKey).Hex())
	f.accounts.keys[addrB] = Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: addrB, Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-1/pr-1/"+addrB] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: false, Reason: "over_budget", Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	hdrB := f.signUserReq(f.t, http.MethodPost, "/api/sandbox/"+sbx+"/start", []byte{}, keyB)
	code, body = f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", []byte{}, hdrB)
	if code != http.StatusOK {
		t.Fatalf("a serving key of the account could not start a sandbox whose order key is stopped: %d %s", code, body)
	}
	for _, o := range orders {
		if o.SandboxID == sbx {
			fresh, err := f.store.GetOrder(context.Background(), o.ID)
			if err != nil {
				t.Fatal(err)
			}
			if fresh.KeyID != addrB {
				t.Fatalf("the order still charges the stopped key %s, want the starter's %s", fresh.KeyID, addrB)
			}
		}
	}
	var serve int64
	if err := f.store.db.QueryRow(`SELECT serve FROM triple_verdicts WHERE account_id='acc-1' AND principal_id='pr-1' AND key_id=?`, addrB).Scan(&serve); err != nil {
		t.Fatalf("the starter's verdict was not stored at start: %v", err)
	}
	if serve != 1 {
		t.Fatalf("the start cached a stopped verdict for the serving starter: serve=%d", serve)
	}
	f.accounts.verdicts["acc-1/pr-1/"+addrB] = Verdict{Serve: false, Reason: "over_budget", Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	code, _ = f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", []byte{}, f.signUserReq(f.t, http.MethodPost, "/api/sandbox/"+sbx+"/start", []byte{}, keyB))
	if code != http.StatusForbidden {
		t.Fatalf("a stopped starter is refused although the order's old key serves: %d", code)
	}
}

func d11SecondKey(t *testing.T, f *userFixture, serve bool) (*d11Caller, string) {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := strings.ToLower(crypto.PubkeyToAddress(k.PublicKey).Hex())
	f.accounts.keys[addr] = Key{AccountID: "acc-1", PrincipalID: "pr-1b", KeyID: addr, Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-1/pr-1b/"+addr] = Verdict{Serve: serve,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	return &d11Caller{f: f, key: k, addr: addr}, addr
}

func TestR7bStartRefusesAKeyMarkedUnusable(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatal("no sandbox to start")
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	caller, addr := d11SecondKey(t, f, true)
	if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: orders[0].KeyID, BegunAt: f.br.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	startPath := "/api/sandbox/" + orders[0].SandboxID + "/start"
	if c, _ := caller.do(t, http.MethodPost, startPath, nil); c != http.StatusOK {
		t.Fatalf("start with another usable key of the account: code %d, want 200", c)
	}
	suspended := f.accounts.keys[addr]
	suspended.Suspended = true
	f.accounts.keys[addr] = suspended
	c, _ := caller.do(t, http.MethodPost, startPath, nil)
	if c != http.StatusForbidden {
		t.Fatalf("start with the caller's own key suspended: code %d, want 403", c)
	}
}

func TestAR2ExcludedCountsEveryProviderOnce(t *testing.T) {
	rows := []struct {
		name string
		body map[string]any
		want map[string]float64
	}{
		{"no wishes", map[string]any{"snapshot": "missing"},
			map[string]float64{"not_listed": 1, "sealed": 2, "snapshot": 3}},
		{"a sealed create", map[string]any{"sealed": true, "snapshot": "missing"},
			map[string]float64{"not_listed": 1, "snapshot": 5}},
		{"sealed_only", map[string]any{"sealed": true, "sealed_only": true, "snapshot": "missing"},
			map[string]float64{"not_listed": 1, "sealed_only": 3, "snapshot": 2}},
		{"regions", map[string]any{"sealed": true, "regions": []string{"eu-west"}, "snapshot": "missing"},
			map[string]float64{"not_listed": 1, "regions": 4, "snapshot": 1}},
		{"sealed_only and regions", map[string]any{"sealed": true, "sealed_only": true, "regions": []string{"eu-west"}, "snapshot": "missing"},
			map[string]float64{"not_listed": 1, "sealed_only": 3, "regions": 1, "snapshot": 1}},
		{"sealed only false is no wish", map[string]any{"sealed": true, "sealed_only": false, "snapshot": "missing"},
			map[string]float64{"not_listed": 1, "snapshot": 5}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			f := newUserFixture(t)
			ar2Store(t, f)
			code, parsed := ar2Create(t, f, row.body)
			if code != http.StatusConflict || parsed["error"] != "no_provider" {
				t.Fatalf("row %s: code %d body %v", row.name, code, parsed)
			}
			ar2CheckRow(t, parsed, row.want, len(ar2Providers))
		})
	}
}

func TestB5EmptyHeartbeatBeforeTheFirstListingIs200(t *testing.T) {
	f := newHTTPUsageFixture(t)
	if l, err := f.store.GetListing(context.Background(), "prov-1"); err != nil {
		t.Fatal(err)
	} else {
		l.FirstListedAt = time.Now().Unix()
		if err := f.store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
	}
	window := alignedNow() - 60
	raw := b3Raw(f, map[string]any{"window_start": window, "window_end": window + 60, "items": []map[string]any{}})
	code, body := b3ServeBody(f, f.provKey, "prov-1", 51, raw)
	if code != 200 {
		t.Fatalf("an empty heartbeat before the first listing answered %d, want 200", code)
	}
	if string(body) != `{"sandboxes":{}}` {
		t.Fatalf("heartbeat body = %s, want the empty sandbox map", body)
	}
}

func (s *l3Store) KeyUnusable(ctx context.Context, keyID string, now int64) (bool, error) {
	if s.keyUnusable != nil {
		return s.keyUnusable()
	}
	return s.SQLiteStore.KeyUnusable(ctx, keyID, 1800000000)
}

func TestD1AnUnknownKeyEventCountsAsUnusable(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	d11Create(t, f)
	f.accounts.lookupHook = func(addr string) (Key, error) {
		return Key{}, ErrKeyUnknown
	}
	if err := f.br.handleAccountEvents(context.Background(), []AccountEvent{{Type: "key", KeyID: f.addr}}); err != nil {
		t.Fatal(err)
	}
	unusable, err := f.store.KeyUnusable(context.Background(), f.addr, 1800000000)
	if err != nil {
		t.Fatal(err)
	}
	if !unusable {
		t.Fatal("an unknown key must count as unusable")
	}
}

func TestTheLastAddressAProviderGivesCounts(t *testing.T) {
	const home, away = "https://prov-1.example", "https://prov-1.example:8443"
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	w.web.infos[away] = goodInfo()
	hang, ended := make(chan struct{}), make(chan struct{})
	w.web.hang[away] = hang
	before := w.web.asked.Load()
	go func() { w.br.checkNow(context.Background(), "prov-1", away); close(ended) }()
	waitFor(t, func() bool { return w.web.asked.Load() > before })
	w.br.checkNow(context.Background(), "prov-1", home)
	close(hang)
	<-ended
	if l := w.row(t, "prov-1"); l.URL != home {
		t.Fatalf("its address is %s", l.URL)
	}
}

func TestK7ContinueResetsTheCount(t *testing.T) {
	m := newK7Minutes(t)
	m.serve(t, false, "over_budget")
	if got := m.billed(t, 6, "stop"); got != "xxxxxx" {
		t.Fatalf("before the cap: %s", got)
	}
	m.serve(t, true, "")
	m.billed(t, 1, "continue")
	m.serve(t, false, "over_budget")
	if got := m.billed(t, 8, "stop"); got != "xxxxxxx-" {
		t.Fatalf("the count was not reset by the continue window: %s", got)
	}
}

func TestARefreshThatUsesUpItsTimeCountsAsAFailure(t *testing.T) {
	setLimit(t, &checkTotalLimit, 100*time.Millisecond)
	f := newB4Fixture(t, "prov-a")
	f.srvs["prov-a"].hangListed.Store(true)
	for i := 0; i < 3; i++ {
		f.refresh()
	}
	if l := f.listing("prov-a"); l.State != ListingSuspended || l.RefreshNote != "provider unreachable" {
		t.Fatalf("after three refreshes without an answer: %s, %q", l.State, l.RefreshNote)
	}
}

func (*r4ReaperError) Error() string { return "forward failed" }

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

func TestCheckSaveStopsAtMovedVersion(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	e1Upsert(t, s, "prov-1")
	before, err := s.GetListing(ctx, "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	v0 := before.Version
	if err := s.TouchCheckin(ctx, "prov-1", 5); err != nil {
		t.Fatal(err)
	}
	l, err := s.GetListing(ctx, "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if l.Version != v0 || l.LastCheckinAt != 5 {
		t.Fatalf("a check-in time must not move the version: v=%d checkin=%d", l.Version, l.LastCheckinAt)
	}
	if _, err := s.StopListing(ctx, "prov-1", "admin", "the operator left", 10); err != nil {
		t.Fatal(err)
	}
	mid, err := s.GetListing(ctx, "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if mid.Version == v0 {
		t.Fatal("an admission write must grow the version")
	}
	if mid.State != ListingStopped {
		t.Fatalf("state %s after stop, want stopped", mid.State)
	}
	upd := CheckWrite{State: ListingSuspended, Suspended: true, Note: "provider unreachable", CheckedAt: 20}
	applied, err := s.WriteCheck(ctx, "prov-1", v0, upd)
	if err != nil {
		t.Fatal(err)
	}
	if applied {
		t.Fatal("a check that began at the older version must not store its outcome")
	}
	afterStop, err := s.GetListing(ctx, "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if afterStop.State != ListingStopped || afterStop.Version != mid.Version {
		t.Fatal("the stale check changed the row")
	}
	applied, err = s.WriteCheck(ctx, "prov-1", mid.Version, upd)
	if err != nil || !applied {
		t.Fatalf("the retried check must apply: applied=%v err=%v", applied, err)
	}
	fresh, err := s.GetListing(ctx, "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.State != ListingSuspended || fresh.Version == mid.Version {
		t.Fatalf("the check outcome must be stored with a new version: state=%s v=%d", fresh.State, fresh.Version)
	}
}

func TestK1UnusableKeyStopsItsOpenOrders(t *testing.T) {
	f := newK1Fixture(t)
	if _, err := f.store.db.Exec(`UPDATE orders SET key_address='key-1' WHERE id='ord-key-1'`); err != nil {
		t.Fatal(err)
	}
	if a := f.report(t, 1800000000-120, "key-1", "key-2"); a["sbx-key-1"].Verdict != "continue" {
		t.Fatalf("baseline = %+v", a)
	}
	k := f.acct.stubAccount.keys["key-1"]
	k.Suspended = true
	f.acct.stubAccount.keys["key-1"] = k
	f.acct.push(AccountEvent{AccountID: "acc-1", KeyID: "key-1", Type: "key", Reason: "suspended"})
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	answers := f.report(t, 1800000000-60, "key-1", "key-2")
	if answers["sbx-key-1"].Verdict != "stop" {
		t.Fatalf("an unusable key's open order was not stopped: %+v", answers["sbx-key-1"])
	}
	if answers["sbx-key-2"].Verdict != "continue" {
		t.Fatalf("another key affected: %+v", answers["sbx-key-2"])
	}
}

func TestR4KeyStopSurvivesAnAccountServeDrain(t *testing.T) {
	f := newUsageFixture(t)
	now := f.br.Now().Unix()
	f.br.Accounts = &r4P6Account{verdicts: map[string]Verdict{
		"acc-1/pr-1/key-1": {Serve: true},
		"acc-1/pr-2/key-2": {Serve: true},
	}}
	if err := f.store.CreateOrder(context.Background(), &Order{
		ID: "ord-key-2", ProviderAppID: "prov-1", SandboxID: "sbx-key-2",
		AccountID: "acc-1", PrincipalID: "pr-2", KeyID: "key-2",
		CPU: 2, MemGB: 4, DiskGB: 10,
		Rate:  appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000},
		State: OrderOpen, CreatedAt: now - 7200, UpdatedAt: now - 7200, OpenedAt: now - 7200,
	}); err != nil {
		t.Fatal(err)
	}
	for _, tv := range []TripleVerdict{
		{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now},
		{AccountID: "acc-1", PrincipalID: "pr-2", KeyID: "key-2", Serve: false, Reason: "key_stopped", RefreshedAt: now},
	} {
		if err := f.store.SetTripleVerdict(context.Background(), tv); err != nil {
			t.Fatal(err)
		}
	}
	base := int64(1800000000 - 3600)
	if a := r4P6Report(t, f.br, base, "sbx-key-2", "ord-key-2", "acc-1", "pr-2", "key-2"); a.Verdict != "stop" || a.Reason != "key_stopped" {
		t.Fatalf("key-2's orders start out stopped: %+v", a)
	}
	if a := r4P6Report(t, f.br, base, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1"); a.Verdict != "continue" {
		t.Fatalf("sbx-1 not serving: %+v", a)
	}
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if a := r4P6Report(t, f.br, base+60, "sbx-key-2", "ord-key-2", "acc-1", "pr-2", "key-2"); a.Verdict != "stop" || a.Reason != "key_stopped" {
		t.Fatalf("the drain overwrote a key-level stop with the account verdict: %+v", a)
	}
	if a := r4P6Report(t, f.br, base+60, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1"); a.Verdict != "continue" {
		t.Fatalf("sbx-1 not serving after the drain: %+v", a)
	}
}

func TestR4EmptyProviderBodyOnStopAnswers200WithBrokerView(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, "POST", "/api/sandbox", []byte(`{"snapshot":"agentdna-base","name":"agent-1","provider_app_id":"prov-1"}`), nil)
	if code != 200 {
		t.Fatalf("create: %d %s", code, body)
	}
	var created map[string]any
	json.Unmarshal(body, &created)
	id, _ := created["id"].(string)
	if id == "" {
		t.Fatalf("no sandbox id: %s", body)
	}
	f.prov1.failMode = "empty_action"
	code, body = f.call(t, "POST", "/api/sandbox/"+id+"/stop", []byte{}, nil)
	if code != 200 {
		t.Fatalf("a stop whose action succeeded answered %d %s, want 200", code, body)
	}
	var view map[string]any
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatalf("answer is not the broker's view: %s", body)
	}
	if view["id"] != id || view["provider_app_id"] != "prov-1" {
		t.Fatalf("view missing order fields: %s", body)
	}
	if view["state"] != string(OrderOpen) {
		t.Fatalf("view state = %v, want open", view["state"])
	}
}
