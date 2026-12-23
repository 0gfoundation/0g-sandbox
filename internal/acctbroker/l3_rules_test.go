package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

type l3Call struct {
	listing *Listing
	method  string
	path    string
	payload []byte
}

type l3Gateway struct {
	mu     sync.Mutex
	calls  []l3Call
	script func(l3Call) (int, []byte, error)
}

func (g *l3Gateway) Forward(ctx context.Context, l *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	g.mu.Lock()
	g.calls = append(g.calls, l3Call{listing: l, method: method, path: pathAndQuery, payload: payload})
	g.mu.Unlock()
	if g.script != nil {
		return g.script(l3Call{listing: l, method: method, path: pathAndQuery, payload: payload})
	}
	return http.StatusOK, []byte(`{"id":"sbx-l3","cpu":2,"memory":4,"disk":10}`), nil
}

func (g *l3Gateway) matching(method, path string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if c.method == method && c.path == path {
			n++
		}
	}
	return n
}

func (g *l3Gateway) payloadsOf(method, path string) []map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := []map[string]any{}
	for _, c := range g.calls {
		if c.method != method || c.path != path {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(c.payload, &m); err != nil {
			continue
		}
		out = append(out, m)
	}
	return out
}

type l3Store struct {
	*SQLiteStore
	onStartOrder func(orderID string)
	keyUnusable  func() (bool, error)
}

func (s *l3Store) KeyUnusable(ctx context.Context, keyID string) (bool, error) {
	if s.keyUnusable != nil {
		return s.keyUnusable()
	}
	return s.SQLiteStore.KeyUnusable(ctx, keyID)
}

func (s *l3Store) StartOrder(ctx context.Context, orderID, principalID, keyID string, startedAt int64, tv TripleVerdict) (bool, error) {
	if s.onStartOrder != nil {
		s.onStartOrder(orderID)
	}
	return s.SQLiteStore.StartOrder(ctx, orderID, principalID, keyID, startedAt, tv)
}

func l3OrderCost(o *Order) int64 {
	cost, ok := checkedPrecheckCost(o.CPU, o.MemGB, o.DiskGB, &o.Rate)
	if !ok {
		return 0
	}
	return cost
}

func l3RestingOrder(t *testing.T, store *SQLiteStore, id, sbx, key string, now int64) *Order {
	t.Helper()
	o := openOrder(id, "prov-1", sbx, "acc-1", "pr-1", key)
	if err := store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	_, err := store.db.Exec(`UPDATE orders SET started_at=? WHERE id=?`, now-3700, id)
	if err != nil {
		t.Fatal(err)
	}
	k1InsertWindow(t, store, "prov-1", sbx, "acc-1", now-3640, k1NoOutbox, [][2]int64{{1, 1}}, false)
	return o
}

func TestL3APrincipalScopeCountsOnlyItsOwnOrders(t *testing.T) {
	f := newUserFixture(t)
	ctx := context.Background()
	oa := openOrder("ord-a", "prov-1", "sbx-a", "acc-1", "pr-1", f.addr)
	ob := openOrder("ord-b", "prov-1", "sbx-b", "acc-1", "pr-2", f.addr)
	for _, o := range []*Order{oa, ob} {
		if err := f.store.CreateOrder(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	otherCost := l3OrderCost(oa)
	newCost := l3OrderCost(ob)
	left := newCost + otherCost - 1
	verdict := Verdict{Serve: true, PrincipalID: "pr-2", KeyID: f.addr,
		Scopes: []Scope{{Kind: "principal", ID: "pr-2", LeftMicros: &left}}}
	cover := f.br.scopeCover(ctx, "acc-1", ob.ID, verdict, newCost, true)
	if cover.Err != nil {
		t.Fatal(cover.Err)
	}
	if cover.Short {
		t.Fatalf("a principal's start was refused for another principal's sandbox: %+v", cover)
	}
	mine := left - 1
	verdict.Scopes = []Scope{{Kind: "principal", ID: "pr-1", LeftMicros: &mine}}
	cover = f.br.scopeCover(ctx, "acc-1", ob.ID, verdict, newCost, true)
	if !cover.Short {
		t.Fatal("a principal's own order no longer counts against the budget")
	}
}

func TestL3ASandboxThatWasJustStartedCountsAsRunning(t *testing.T) {
	f := newUserFixture(t)
	ctx := context.Background()
	now := f.br.Now().Unix()
	justStarted := openOrder("ord-j", "prov-1", "sbx-j", "acc-1", "pr-1", f.addr)
	if err := f.store.CreateOrder(ctx, justStarted); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE orders SET started_at=? WHERE id=?`, now-1900, justStarted.ID); err != nil {
		t.Fatal(err)
	}
	k1InsertWindow(t, f.store, "prov-1", "sbx-j", "acc-1", now-3700, k1NoOutbox, [][2]int64{{1, 1}}, false)
	cost := l3OrderCost(justStarted)
	if cost == 0 {
		t.Fatal("the test order costs nothing")
	}
	left := cost*2 - 1
	verdict := Verdict{Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: &left}}}
	cover := f.br.scopeCover(ctx, "acc-1", "", verdict, cost, true)
	if cover.Err != nil {
		t.Fatal(cover.Err)
	}
	if !cover.Short {
		t.Fatalf("a sandbox started half an hour ago freed its budget: %+v", cover)
	}
}

func TestL3APriceTooBigToComputeIsNotCovered(t *testing.T) {
	f := newUserFixture(t)
	left := int64(1 << 62)
	verdict := Verdict{Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: &left}}}
	cover := f.br.scopeCover(context.Background(), "acc-1", "", verdict, 123, false)
	if !cover.Short {
		t.Fatalf("a cost that does not compute was covered: %+v", cover)
	}
	if cover.Exact {
		t.Fatal("the refusal of an incomputable cost claims to be exact")
	}
}

func TestL3TwoStartsShareOneBudget(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	now := f.br.Now().Unix()
	resting := []*Order{
		l3RestingOrder(t, f.store, "ord-a", "sbx-a", f.addr, now),
		l3RestingOrder(t, f.store, "ord-b", "sbx-b", f.addr, now),
	}
	budget := l3OrderCost(resting[0])
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(budget)}}}
	gw := &l3Gateway{}
	f.br.ProviderGateway = gw
	release := make(chan struct{})
	time.AfterFunc(250*time.Millisecond, func() { close(release) })
	ws := &l3Store{SQLiteStore: f.store, onStartOrder: func(orderID string) {
		if orderID == "ord-a" {
			<-release
		}
	}}
	f.br.Store = ws
	start := func(sbx string) chan int {
		out := make(chan int, 1)
		go func() {
			code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", []byte(`{}`), nil)
			out <- code
		}()
		return out
	}
	a, b := start("sbx-a"), start("sbx-b")
	codeA, codeB := <-a, <-b
	passed := 0
	for _, code := range []int{codeA, codeB} {
		if code >= 200 && code < 300 {
			passed++
		}
	}
	if passed != 1 {
		t.Fatalf("two starts of resting sandboxes against a one-sandbox budget: %d passed (codes %d, %d), want 1",
			passed, codeA, codeB)
	}
	for _, code := range []int{codeA, codeB} {
		if code != http.StatusOK && code != http.StatusForbidden {
			t.Fatalf("start answered %d, want a start or a budget refusal", code)
		}
	}
}

func TestL3AStartWithATakenBackKeyIsRefused(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	ctx := context.Background()
	if err := f.store.CreateOrder(ctx, openOrder("ord-k", "prov-1", "sbx-k", "acc-1", "pr-1", f.addr)); err != nil {
		t.Fatal(err)
	}
	lookups := 0
	ws := &l3Store{SQLiteStore: f.store, keyUnusable: func() (bool, error) {
		lookups++
		return lookups > 1, nil
	}}
	f.br.Store = ws
	gw := &l3Gateway{}
	f.br.ProviderGateway = gw
	code, body := f.call(t, http.MethodPost, "/api/sandbox/sbx-k/start", []byte(`{}`), nil)
	if code != http.StatusForbidden {
		t.Fatalf("a start with a taken-back key answered %d %s, want 403", code, body)
	}
	if got := gw.matching(http.MethodPost, "/api/sandbox/sbx-k/start"); got != 0 {
		t.Fatalf("a taken-back key reached the provider %d times", got)
	}
}

func TestL3AStartSendsTheRateTheOrderWasMadeAt(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000)}}}
	ctx := context.Background()
	if err := f.store.CreateOrder(ctx, openOrder("ord-r", "prov-1", "sbx-r", "acc-1", "pr-1", f.addr)); err != nil {
		t.Fatal(err)
	}
	l, err := f.store.GetListing(ctx, "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	l.Rate = appauth.Rate{CPUKSecMicros: 7, MemGBKSecMicros: 7, DiskGBKMinMicros: 7}
	if err := f.store.UpsertListing(ctx, l); err != nil {
		t.Fatal(err)
	}
	gw := &l3Gateway{}
	f.br.ProviderGateway = gw
	code, body := f.call(t, http.MethodPost, "/api/sandbox/sbx-r/start", []byte(`{}`), nil)
	if code != http.StatusOK {
		t.Fatalf("start answered %d %s", code, body)
	}
	payloads := gw.payloadsOf(http.MethodPost, "/api/sandbox/sbx-r/start")
	if len(payloads) != 1 {
		t.Fatalf("the start reached the provider %d times", len(payloads))
	}
	rate, _ := payloads[0]["rate"].(map[string]any)
	if rate["cpu_ksec_micros"] != float64(1000) {
		t.Fatalf("the start sent the listing's rate %v, want the order's 1000", rate["cpu_ksec_micros"])
	}
}

func TestL3ACreateAsksAtMostThreeProviders(t *testing.T) {
	f := newUserFixture(t)
	now := f.br.Now()
	for i := 0; i < 5; i++ {
		appID := fmt.Sprintf("prov-%03d", i)
		d24Listing(t, f.store, appID, now)
		snaps := []SnapshotSize{{Name: "agentdna-base", State: "active", CPU: 2, MemGB: 4, DiskGB: 10}}
		if _, err := f.store.ReplaceProviderSnapshots(context.Background(), appID, snaps); err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int64
	gw := &l3Gateway{script: func(c l3Call) (int, []byte, error) {
		if c.method == http.MethodPost && c.path == "/api/sandbox" {
			calls.Add(1)
			return http.StatusServiceUnavailable, []byte(`{"error":"later"}`), nil
		}
		return http.StatusOK, []byte(`{}`), nil
	}}
	f.br.ProviderGateway = gw
	code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("a create with only failing providers answered %d, want 503", code)
	}
	if got := int(calls.Load()); got != 3 {
		t.Fatalf("the create asked %d providers, want 3", got)
	}
}

func TestL3AMinuteNamingAnotherAccountIsNotBilled(t *testing.T) {
	f := newUsageFixture(t)
	windowStart := int64(1800000000/60*60) - 60
	body := map[string]any{"window_start": windowStart, "window_end": windowStart + 60,
		"items": []map[string]any{{
			"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-2",
			"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false,
		}}}
	raw, _ := json.Marshal(body)
	code, _, answers, billed, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	if ans, ok := answers["sbx-1"]; !ok || ans.Verdict != "stop" || ans.Reason != "unknown_order" {
		t.Fatalf("answer = %+v, want stop/unknown_order", answers)
	}
	if len(billed) != 0 {
		t.Fatalf("a minute naming another account was billed: %+v", billed)
	}
	pending, err := f.store.PendingOutbox(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("a minute naming another account reached the outbox: %d", len(pending))
	}
}

func TestL3AnOpenCreateSkipsSealedOnlyProviders(t *testing.T) {
	f := newUserFixture(t)
	ctx := context.Background()
	now := f.br.Now()
	sealed := &Listing{AppID: "prov-sealed", URL: "https://sealed.example", Registry: f.br.Registry, ChainID: f.br.ChainID,
		Owner: "0xowner", Nonce: "n", ExpiresAt: now.Add(time.Hour).Unix(),
		State: ListingListed, SealedOnly: true, BrokerAppID: "broker-1", FirstListedAt: now.Unix() - 3600,
		CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
		Rate: appauth.Rate{CPUKSecMicros: 1, MemGBKSecMicros: 1, DiskGBKMinMicros: 1}}
	open := &Listing{AppID: "prov-open", URL: "https://open.example", Registry: f.br.Registry, ChainID: f.br.ChainID,
		Owner: "0xowner", Nonce: "n", ExpiresAt: now.Add(time.Hour).Unix(),
		State: ListingListed, BrokerAppID: "broker-1", FirstListedAt: now.Unix() - 3600,
		CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
		Rate: appauth.Rate{CPUKSecMicros: 500, MemGBKSecMicros: 500, DiskGBKMinMicros: 500}}
	for _, l := range []*Listing{sealed, open} {
		if err := f.store.UpsertListing(ctx, l); err != nil {
			t.Fatal(err)
		}
		snaps := []SnapshotSize{{Name: "agentdna-base", State: "active", CPU: 2, MemGB: 4, DiskGB: 10}}
		if _, err := f.store.ReplaceProviderSnapshots(ctx, l.AppID, snaps); err != nil {
			t.Fatal(err)
		}
	}
	gw := &l3Gateway{}
	f.br.ProviderGateway = gw
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create with one open provider answered %d %s", code, body)
	}
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp["provider_app_id"] != "prov-open" {
		t.Fatalf("an open create went to %v, a sealed-only provider", resp["provider_app_id"])
	}
}

func TestL3AListingWithAPrivateAddressIsRefused(t *testing.T) {
	f := newListingFixture(t, func(br *Broker) {
		br.InfoClient = &fakeInfo{infos: map[string]*ProviderInfo{
			"https://prov-1.example": {BrokerAppID: "broker-1",
				Rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 200, DiskGBKMinMicros: 300}},
			"https://10.7.0.9/x": {BrokerAppID: "broker-1",
				Rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 200, DiskGBKMinMicros: 300}},
		}}
	})
	resp := f.submit("prov-1", func(b map[string]any) { b["url"] = "https://10.7.0.9/x" }, nil)
	if statusOf(resp) != http.StatusBadRequest {
		t.Fatalf("a listing with a private address was accepted: status %d (%s)", statusOf(resp), resp)
	}
	if _, err := f.store.GetListing(context.Background(), "prov-1"); err == nil {
		t.Fatal("a private-address listing reached the store")
	}
}

func TestAnOrderThatIsClosedIsGoneForItsUser(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-x", "prov-1", "sbx-x", "acc-1", "pr-1", f.addr)); err != nil {
		t.Fatal(err)
	}
	gw := &l3Gateway{}
	f.br.ProviderGateway = gw
	if code, body := f.call(t, http.MethodGet, "/api/sandbox/sbx-x", nil, nil); code != http.StatusOK {
		t.Fatalf("an open order answered %d %s", code, body)
	}
	if _, err := f.store.db.Exec(`UPDATE orders SET state='closed' WHERE id='ord-x'`); err != nil {
		t.Fatal(err)
	}
	gw.calls = nil
	for _, r := range []struct{ method, path string }{
		{http.MethodGet, "/api/sandbox/sbx-x"},
		{http.MethodPost, "/api/sandbox/sbx-x/start"},
		{http.MethodPost, "/api/sandbox/sbx-x/stop"},
		{http.MethodPost, "/api/sandbox/sbx-x/archive"},
		{http.MethodDelete, "/api/sandbox/sbx-x"},
	} {
		if code, body := f.call(t, r.method, r.path, nil, nil); code != http.StatusNotFound {
			t.Errorf("%s %s of a closed order answered %d %s, want 404", r.method, r.path, code, body)
		}
	}
	if len(gw.calls) != 0 {
		t.Fatalf("a closed order reached the provider: %+v", gw.calls)
	}
}
