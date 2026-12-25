package acctbroker

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"crypto/ecdsa"
	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"net/http"
)

type r4P6Account struct {
	verdicts map[string]Verdict
}

func (a *r4P6Account) LookupKey(ctx context.Context, address string) (Key, error) {
	return Key{}, ErrKeyUnknown
}

type l3Call struct {
	listing *Listing
	method  string
	path    string
	payload []byte
}

func (a *r4P6Account) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	return a.verdicts[accountID+"/"+principalID+"/"+keyID], nil
}

func (a *r4P6Account) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, entries)
}

type l3Gateway struct {
	mu     sync.Mutex
	calls  []l3Call
	script func(l3Call) (int, []byte, error)
}

func (a *r4P6Account) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	outcomes := []ItemOutcome{}
	accounts := map[string]bool{}
	for _, it := range items {
		outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
		accounts[it.AccountID] = true
	}
	verdicts := []Verdict{}
	for acc := range accounts {
		bal := int64(1000000)
		verdicts = append(verdicts, Verdict{Serve: true,
			Scopes: []Scope{{Kind: "account", ID: acc, LeftMicros: &bal}}})
	}
	return outcomes, verdicts, nil
}

type d11Caller struct {
	f    *userFixture
	key  *ecdsa.PrivateKey
	addr string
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

func (c *d11Caller) do(t *testing.T, method, path string, body []byte) (int, []byte) {
	t.Helper()
	hdr := c.f.signUserReq(t, method, path, body, c.key)
	return c.f.call(t, method, path, body, hdr)
}

func (a *r4P6Account) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func d11Create(t *testing.T, f *userFixture) Order {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = "prov-1"
	}), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range orders {
		if o.SandboxID != "" {
			return o
		}
	}
	t.Fatal("no open order with a sandbox id")
	return Order{}
}

func (a *r4P6Account) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func r4P6Report(t *testing.T, b *Broker, windowStart int64, sbx, order, account, principal, key string) ItemAnswer {
	t.Helper()
	body := map[string]any{
		"window_start": windowStart,
		"window_end":   windowStart + 60,
		"items": []map[string]any{
			{"sandbox_id": sbx, "order_id": order, "account_id": account, "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": false},
		},
	}
	raw, _ := json.Marshal(body)
	_, _, answers, _, err := b.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil {
		t.Fatalf("handle usage: %v", err)
	}
	return answers[sbx]
}

func b3ServeBody(f *httpUsageFixture, key *ecdsa.PrivateKey, appID string, nonce int64, raw []byte) (int, []byte) {
	headers, err := appauth.SignWithNonce(key, appID, "broker-1", http.MethodPost, "/v1/usage", raw, nil, time.Now(), fmt.Sprintf("b5%030x", nonce))
	if err != nil {
		return -1, nil
	}
	req, _ := http.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader(string(raw)))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptestRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func d11Report(t *testing.T, f *userFixture, order Order, windowStart int64) ([]AccountItem, map[string]ItemAnswer) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": []map[string]any{{
		"sandbox_id": order.SandboxID, "order_id": order.ID, "account_id": order.AccountID,
		"cpu": order.CPU, "mem_gb": order.MemGB, "disk_gb": order.DiskGB,
		"run_secs": 45, "present": true, "closed": false}}})
	code, _, answers, items, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != http.StatusOK {
		t.Fatalf("report at %d: code %d err %v", windowStart, code, err)
	}
	return items, answers
}

type l3Store struct {
	*SQLiteStore
	onStartOrder func(orderID string)
	keyUnusable  func() (bool, error)
}

func (s *l3Store) StartOrder(ctx context.Context, orderID string, payer TripleVerdict, address string, byItsApp bool, stopPresses, now int64) (*Order, error) {
	if s.onStartOrder != nil {
		s.onStartOrder(orderID)
	}
	return s.SQLiteStore.StartOrder(ctx, orderID, payer, address, byItsApp, stopPresses, now)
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

func errR4Reaper() error {
	return &r4ReaperError{}
}

type r4ReaperError struct{}

type r4P7Account struct {
	mu    sync.Mutex
	seen  []UsageItemReport
	held  bool
	outIn int
}

func (a *r4P7Account) LookupKey(ctx context.Context, address string) (Key, error) {
	return Key{}, ErrKeyUnknown
}

func (a *r4P7Account) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	return Verdict{Serve: true, PrincipalID: principalID, KeyID: keyID,
		Scopes: []Scope{{Kind: "account", ID: accountID}}}, nil
}

func (a *r4P7Account) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, entries)
}

func (a *r4P7Account) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	outcomes := []ItemOutcome{}
	for _, it := range items {
		a.seen = append(a.seen, it)
		oc := "applied"
		if a.held {
			oc = "held"
		}
		outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: oc})
	}
	return outcomes, nil, nil
}

func (a *r4P7Account) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func (a *r4P7Account) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

type r4FanoutAccount struct {
	calls [][3]string
}

func (a *r4FanoutAccount) LookupKey(ctx context.Context, address string) (Key, error) {
	return Key{}, ErrKeyUnknown
}

func (a *r4FanoutAccount) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	a.calls = append(a.calls, [3]string{accountID, principalID, keyID})
	return Verdict{Serve: true}, nil
}

func (a *r4FanoutAccount) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, entries)
}

func (a *r4FanoutAccount) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (a *r4FanoutAccount) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func (a *r4FanoutAccount) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func heldAlertsFor(rec *recordingAlerter, account string) int {
	n := 0
	for _, a := range rec.alerts {
		if a.kind == alert.KindAccountItemHeld && a.details["account"] == account {
			n++
		}
	}
	return n
}

type r4EventFeed struct {
	AccountClient
	events []AccountEvent
}

func (e *r4EventFeed) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return e.events, "", nil
}

func seedOrderTriple(t *testing.T, f *usageFixture, id, prov, sbx, acc, principal, key string, state OrderState, now int64) {
	t.Helper()
	if err := f.store.CreateOrder(context.Background(), &Order{
		ID: id, ProviderAppID: prov, SandboxID: sbx, AccountID: acc, PrincipalID: principal, KeyID: key,
		CPU: 2, MemGB: 4, DiskGB: 10,
		Rate:  appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000},
		State: state, CreatedAt: now - 7200, UpdatedAt: now - 7200, OpenedAt: now - 7200,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: acc, PrincipalID: principal, KeyID: key, Serve: true, RefreshedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestD11StartByAnotherUsableKeyOfTheAccountMovesTheOrder(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	order := d11Create(t, f)
	if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: order.KeyID, BegunAt: f.br.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	caller, addr := d11SecondKey(t, f, true)
	code, body := caller.do(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/start", nil)
	if code != http.StatusOK {
		t.Fatalf("start by another key of the account: code %d body %s, want 200", code, body)
	}
	fresh, err := f.store.GetOrder(context.Background(), order.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.PrincipalID != "pr-1b" || fresh.KeyID != addr {
		t.Fatalf("order not moved to the starter: principal %s key %s", fresh.PrincipalID, fresh.KeyID)
	}
	ordered := f.br.Now()
	f.br.Now = func() time.Time { return ordered.Add(time.Minute) }
	items, answers := d11Report(t, f, order, ordered.Unix())
	if len(items) != 3 {
		t.Fatalf("billed %d items, want 3", len(items))
	}
	for _, it := range items {
		if it.PrincipalID != "pr-1b" || it.KeyID != addr {
			t.Fatalf("billed principal %s key %s, want the starter's", it.PrincipalID, it.KeyID)
		}
	}
	if answers[order.SandboxID].Verdict != "continue" {
		t.Fatalf("answer = %+v, want continue", answers[order.SandboxID])
	}
}

func TestD11StartWithStopVerdictRefusedAndMovesNothing(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	order := d11Create(t, f)
	caller, _ := d11SecondKey(t, f, false)
	code, _ := caller.do(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/start", nil)
	if code != http.StatusForbidden {
		t.Fatalf("start with a stop verdict: code %d, want 403", code)
	}
	fresh, err := f.store.GetOrder(context.Background(), order.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.PrincipalID != order.PrincipalID || fresh.KeyID != order.KeyID {
		t.Fatalf("a refused start moved the order: principal %s key %s", fresh.PrincipalID, fresh.KeyID)
	}
}

func TestD11ReportDuringAStartIsChargedOnceToOneOfTheTwo(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	order := d11Create(t, f)
	ordered := f.br.Now()
	f.br.Now = func() time.Time { return ordered.Add(time.Minute) }
	caller, addr := d11SecondKey(t, f, true)
	gate := make(chan struct{})
	f.prov1.actionGate.Store(gate)
	startDone := make(chan struct{})
	go func() {
		defer close(startDone)
		code, _ := caller.do(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/start", nil)
		if code != http.StatusOK {
			t.Errorf("start: code %d", code)
		}
	}()
	for i := 0; i < 5000 && f.prov1.gateWaiting.Load() == 0; i++ {
		time.Sleep(2 * time.Millisecond)
	}
	if f.prov1.gateWaiting.Load() == 0 {
		t.Fatal("the start never reached the provider")
	}
	items, _ := d11Report(t, f, order, f.br.Now().Unix()-60)
	close(gate)
	<-startDone
	after := f.br.Now().Add(120 * time.Second)
	f.br.Now = func() time.Time { return after }
	fresh, err := f.store.GetOrder(context.Background(), order.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.PrincipalID != "pr-1b" || fresh.KeyID != addr {
		t.Fatalf("order not moved to the starter: %s %s", fresh.PrincipalID, fresh.KeyID)
	}
	var principals []string
	for _, it := range items {
		principals = append(principals, it.PrincipalID)
	}
	if len(items) != 3 {
		t.Fatalf("the window was charged %d items, want 3 (one per sku), principals %v", len(items), principals)
	}
	for _, it := range items {
		if it.PrincipalID != items[0].PrincipalID {
			t.Fatalf("the concurrent window was charged to %s, want exactly one principal", it.PrincipalID)
		}
	}
	nextItems, answers := d11Report(t, f, order, after.Unix()-60)
	if len(nextItems) != 3 {
		t.Fatalf("the next window billed %d items, want 3", len(nextItems))
	}
	for _, it := range nextItems {
		if it.PrincipalID != "pr-1b" || it.KeyID != addr {
			t.Fatalf("after the move the report bills %s/%s, want the starter's", it.PrincipalID, it.KeyID)
		}
	}
	if answers[order.SandboxID].Verdict != "continue" {
		t.Fatalf("after the move, answer = %+v", answers[order.SandboxID])
	}
}

func TestNoSandboxStartsOnCodeThatIsNotApproved(t *testing.T) {
	cases := []struct {
		admission           ListingAdmission
		suspended, approved bool
	}{
		{AdmissionAdmitted, false, true},
		{AdmissionAdmitted, true, true},
		{AdmissionAdmitted, true, false},
		{AdmissionPending, false, true},
		{AdmissionPending, true, false},
		{AdmissionStopped, false, true},
		{AdmissionStopped, true, false},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s, suspended %v, approved %v", c.admission, c.suspended, c.approved), func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			gw := &b9Gateway{}
			f.br.ProviderGateway = gw
			e5SeedProvider(t, f, "prov-1", f.srv1.URL, ListingListed)
			code, body := f.createSandboxAt(t, "prov-1")
			if code != http.StatusOK {
				t.Fatalf("create: %d %s", code, body)
			}
			orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
			if len(orders) != 1 {
				t.Fatalf("%d open orders", len(orders))
			}
			sbx := orders[0].SandboxID
			e5MoveProvider(t, f, "prov-1", c.admission, c.suspended, c.approved)
			before := gw.callCount()
			startCode, startBody := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, nil)
			if !c.approved {
				if startCode != http.StatusForbidden {
					t.Fatalf("start: %d %s, want 403", startCode, startBody)
				}
				var parsed map[string]any
				json.Unmarshal(startBody, &parsed)
				if parsed["error"] != "provider_code_not_approved" {
					t.Fatalf("start error %v", parsed)
				}
				if gw.callCount() != before {
					t.Fatal("something was sent to the provider")
				}
				return
			}
			if startCode != http.StatusOK {
				t.Fatalf("start: %d %s", startCode, startBody)
			}
		})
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

func TestAShutdownDuringARefreshIsNoFailure(t *testing.T) {
	f := newB4Fixture(t, "prov-a")
	f.srvs["prov-a"].hangListed.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := f.br.RefreshListings(ctx); err != nil {
		t.Fatal(err)
	}
	if note := f.listing("prov-a").RefreshNote; note != "" {
		t.Fatalf("a refresh cut off by the shutdown left the note %q", note)
	}
	if n := f.br.listingFails["prov-a"]; n != 0 {
		t.Fatalf("a refresh cut off by the shutdown counts %d failures", n)
	}
}
