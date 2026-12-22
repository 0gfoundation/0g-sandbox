package acctbroker

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestR4ErrorBodiesAreTruncatedObjectsOnly(t *testing.T) {
	out, _, ok := parsedJSONBody(400, []byte(`{"error":"boom","secret":"keep"}`))
	if !ok {
		t.Fatal("an error body is an answer")
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("not json: %v", err)
	}
	if _, has := m["secret"]; has {
		t.Fatalf("a provider error body passed through fields other than error: %s", out)
	}
	if m["error"] != "boom" {
		t.Fatalf("error = %v, want boom", m["error"])
	}
	long := strings.Repeat("x", 400)
	out, _, ok = parsedJSONBody(400, []byte(`{"error":"`+long+`"}`))
	if !ok {
		t.Fatal("long error body not an answer")
	}
	m = map[string]any{}
	json.Unmarshal(out, &m)
	got, _ := m["error"].(string)
	if len(got) > 300 {
		t.Fatalf("error field of %d characters, want at most 300", len(got))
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

func TestR4ReaperAbandonsBeforeItQueuesTheDelete(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	cl := &k6Clock{t: f.br.Now()}
	f.br.Now = cl.Now
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	orderID := "ord-r4-reaper"
	now := cl.Now().Unix()
	if err := f.store.CreateOrder(context.Background(), &Order{
		ID: orderID, ProviderAppID: "prov-1", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		CPU: 2, MemGB: 4, DiskGB: 10, Rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		State: OrderPlacing, CreatedAt: now - 120, UpdatedAt: now - 120,
	}); err != nil {
		t.Fatal(err)
	}
	forward := map[string]any{"snapshot": "agentdna-base", "name": "agent-1"}
	fwdJSON, _ := json.Marshal(forward)
	payload, _ := json.Marshal(map[string]any{"account_id": "acc-1", "principal_id": "pr-1", "key_id": "key-1", "order_id": orderID})
	if err := f.store.SavePlacingForward(context.Background(), orderID, "prov-1", fwdJSON, payload, now-120); err != nil {
		t.Fatal(err)
	}
	failing := &failingForwardStore{SQLiteStore: f.store, forwardErr: errR4Reaper()}
	inner := f.store
	f.br.Store = failing
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.br.Store = inner
	var rows int64
	if err := inner.db.QueryRow(`SELECT COUNT(*) FROM provider_deletes`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("a delete was queued before the order was abandoned: %d rows", rows)
	}
	ord, err := inner.GetOrder(context.Background(), orderID)
	if err != nil {
		t.Fatal(err)
	}
	if ord.State != OrderPlacing {
		t.Fatalf("a failed abandon moved the order to %s", ord.State)
	}
}

func errR4Reaper() error {
	return &r4ReaperError{}
}

type r4ReaperError struct{}

func (*r4ReaperError) Error() string { return "forward failed" }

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

func (a *r4P7Account) reported() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.seen)
}

func r4P7OutboxRows(t *testing.T, f *usageFixture, n int) {
	t.Helper()
	items := []AccountItem{
		{EventID: "e-cpu", SKU: "sandbox.cpu", QuantityMicros: 1, AmountMicros: 1},
		{EventID: "e-mem", SKU: "sandbox.mem", QuantityMicros: 1, AmountMicros: 1},
		{EventID: "e-disk", SKU: "sandbox.disk", QuantityMicros: 1, AmountMicros: 1},
	}
	raw, _ := json.Marshal(items)
	for i := 0; i < n; i++ {
		if _, err := f.store.db.Exec(`INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,items_json,created_at)
			VALUES ('prov-1','sbx-p7',?,?,?,strftime('%s','now'))`,
			1800000000-60*int64(i), "acc-1", raw); err != nil {
			t.Fatal(err)
		}
	}
}

func TestR4DrainSendsAtMostThousandItemsPerAccountPerPass(t *testing.T) {
	f := newUsageFixture(t)
	acct := &r4P7Account{}
	f.br.Accounts = acct
	r4P7OutboxRows(t, f, 400)
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	if got := acct.reported(); got > 1000 {
		t.Fatalf("one pass sent %d items for one account, want at most 1000", got)
	}
	pending := 0
	rows, err := f.store.db.Query(`SELECT * FROM account_outbox LIMIT 1`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		pending++
	}
	rows.Close()
	_ = pending
}

func TestR4HeldOutcomesAlertOncePerAccountPerHour(t *testing.T) {
	f := newUsageFixture(t)
	cl := &k6Clock{t: f.br.Now()}
	f.br.Now = cl.Now
	acct := &r4P7Account{held: true}
	f.br.Accounts = acct
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.report(t, nil)
	f.report(t, func(body map[string]any) {
		body["window_start"] = int64(1800000000 - 120)
		body["window_end"] = int64(1800000000 - 60)
	})
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if n := heldAlertsFor(rec, "acc-1"); n != 1 {
		t.Fatalf("held outcomes raised %d alerts for acc-1, want 1", n)
	}
	f.report(t, func(body map[string]any) {
		body["window_start"] = int64(1800000000 - 180)
		body["window_end"] = int64(1800000000 - 120)
	})
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if n := heldAlertsFor(rec, "acc-1"); n != 1 {
		t.Fatalf("a second held within the hour raised %d alerts for acc-1, want still 1", n)
	}
	cl.advance(61 * time.Minute)
	f.report(t, func(body map[string]any) {
		body["window_start"] = int64(1800000000 + 3600)
		body["window_end"] = int64(1800000000 + 3660)
	})
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if n := heldAlertsFor(rec, "acc-1"); n != 2 {
		t.Fatalf("a held after an hour raised %d alerts for acc-1, want 2 total", n)
	}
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

func TestR4AccountEventRereadsOnlyThatAccountsOpenOrders(t *testing.T) {
	f := newUsageFixture(t)
	fan := &r4FanoutAccount{}
	f.br.Accounts = fan
	now := f.br.Now().Unix()
	seedOrderTriple(t, f, "ord-open", "prov-1", "sbx-open", "acc-1", "pr-1", "key-1", OrderOpen, now)
	seedOrderTriple(t, f, "ord-closed", "prov-1", "sbx-closed", "acc-1", "pr-9", "key-9", OrderClosed, now)
	seedOrderTriple(t, f, "ord-other", "prov-1", "sbx-other", "acc-2", "pr-2", "key-2", OrderOpen, now)
	f.br.Accounts = &r4EventFeed{AccountClient: fan, events: []AccountEvent{{AccountID: "acc-1", Type: "suspension", Reason: "non_payment"}}}
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := [][3]string{{"acc-1", "pr-1", "key-1"}}
	got := fan.calls
	if len(got) != len(want) {
		t.Fatalf("an account-level event re-read %d triples (%v), want only the open orders' triples (%v)", len(got), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("re-read triple %v, want %v", got[i], want[i])
		}
	}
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
