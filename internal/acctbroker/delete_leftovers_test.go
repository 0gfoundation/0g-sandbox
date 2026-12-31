package acctbroker

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
)

func r4P2Fixture(t *testing.T) (*userFixture, *clockBox) {
	t.Helper()
	f := newUserFixture(t)
	f.addListings()
	cl := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = cl.Now
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	return f, cl
}

type r7bPanicGateway struct{}

func q2Fixture(t *testing.T) (*SQLiteStore, *Broker, *clockBox, *b9Gateway) {
	t.Helper()
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	cl := &clockBox{t: time.Unix(1800000000, 0)}
	gw := &b9Gateway{}
	gw.script = func(c b9Call) (int, []byte, error) {
		t.Errorf("the provider was asked anyway: %v", c)
		return http.StatusServiceUnavailable, []byte(`{}`), nil
	}
	br := &Broker{Store: store,
		AppID:           "broker-1",
		ProviderGateway: gw,
		Now:             cl.Now}
	return store, br, cl, gw
}

func r5FailDeleteQueue(t *testing.T, f *userFixture) {
	t.Helper()
	if _, err := f.store.db.Exec(`CREATE TRIGGER r5_fail_pd BEFORE INSERT ON provider_deletes BEGIN SELECT RAISE(ABORT, 'queue down'); END`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.store.db.Exec(`DROP TRIGGER r5_fail_pd`) })
}

func (g r7bPanicGateway) Forward(ctx context.Context, l *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	panic("gateway panic")
}

type recordingAlerter struct {
	mu     sync.Mutex
	alerts []recordedAlert
}

func d22CreateSizeMismatchWithHeldID(gw *b9Gateway, id string) {
	gw.script = func(c b9Call) (int, []byte, error) {
		if c.method == http.MethodPost {
			raw, _ := json.Marshal(map[string]any{"id": id, "cpu": 1, "memory": 1, "disk": 1})
			return 200, raw, nil
		}
		return 200, []byte(`{}`), nil
	}
}

type d23FailClose struct{ Store }

func d24Listing(t *testing.T, s Store, appID string, now time.Time) {
	t.Helper()
	l := &Listing{AppID: appID,
		URL:           "https://" + appID + ".example",
		Owner:         "0x1234567890123456789012345678901234567890",
		State:         ListingListed,
		Rate:          appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		BrokerAppID:   "broker-1",
		FirstListedAt: now.Unix() - 3600,
		CreatedAt:     now.Unix(),
		UpdatedAt:     now.Unix()}
	if err := s.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
}

type r7bPanicAccount struct{}

type recordedAlert struct {
	kind     alert.Kind
	severity alert.Severity
	message  string
	details  map[string]any
}

func (a r7bPanicAccount) LookupKey(ctx context.Context, address string) (Key, error) {
	return Key{}, ErrKeyUnknown
}

func r5DropFailDeleteQueue(t *testing.T, f *userFixture) {
	t.Helper()
	if _, err := f.store.db.Exec(`DROP TRIGGER r5_fail_pd`); err != nil {
		t.Fatal(err)
	}
}

func (a r7bPanicAccount) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (a *recordingAlerter) Notify(ctx context.Context, kind alert.Kind, severity alert.Severity, message string, details map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.alerts = append(a.alerts, recordedAlert{kind: kind, severity: severity, message: message, details: details})
}

func r5ProviderDeleteRows(t *testing.T, f *userFixture) int64 {
	t.Helper()
	var rows int64
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM provider_deletes`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

func (a r7bPanicAccount) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func d23DeleteRows(t *testing.T, s Store) []ProviderDelete {
	t.Helper()
	rows, err := s.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func d24Providers(t *testing.T, f *userFixture, n int) time.Time {
	t.Helper()
	now := f.br.Now()
	for i := 0; i < n; i++ {
		d24Listing(t, f.store, fmt.Sprintf("prov-%03d", i), now)
	}
	return now
}

func createUserForK6(t *testing.T, f *userFixture) string {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderOpen {
		t.Fatalf("orders = %+v", orders)
	}
	return orders[0].SandboxID
}

func (a r7bPanicAccount) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

type k5Resp struct {
	status int
	body   string
	err    error
}

func q2Order(t *testing.T, store *SQLiteStore, now time.Time, id string, state OrderState, age time.Duration) {
	t.Helper()
	o := &Order{ID: id, ProviderAppID: "prov-1", AccountID: "acc-1",
		PrincipalID: "pr-1", KeyID: "k-1", CPU: 2, MemGB: 4, DiskGB: 10,
		State: state, CreatedAt: now.Add(-age).Unix(), UpdatedAt: now.Unix()}
	if err := store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
}

func r5PlacingForward(t *testing.T, f *userFixture, orderID string, updatedAt int64) {
	t.Helper()
	forward := map[string]any{"snapshot": "agentdna-base", "name": "agent-1"}
	fwdJSON, _ := json.Marshal(forward)
	payload, _ := json.Marshal(map[string]any{"account_id": "acc-1", "principal_id": "pr-1", "key_id": "key-1", "order_id": orderID})
	if err := f.store.SavePlacingForward(context.Background(), orderID, "prov-1", fwdJSON, payload, updatedAt); err != nil {
		t.Fatal(err)
	}
}

func (g *b9Gateway) Forward(ctx context.Context, l *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	g.mu.Lock()
	g.calls = append(g.calls, b9Call{listing: l, method: method, path: pathAndQuery})
	if method == http.MethodDelete {
		g.deletePayload = payload
	}
	g.mu.Unlock()
	if g.script == nil {
		return http.StatusOK, []byte(`{"id":"sbx-b9","cpu":2,"memory":4,"disk":10}`), nil
	}
	return g.script(b9Call{listing: l, method: method, path: pathAndQuery})
}

type k5Gateway struct {
	mu         sync.Mutex
	calls      []scriptCall
	creates    atomic.Int64
	deletes    atomic.Int64
	release    chan k5Resp
	advanceFor func(n int64) time.Duration
}

func k6DeleteRows(t *testing.T, b *Broker) []ProviderDelete {
	t.Helper()
	rows, err := b.Store.DueProviderDeletes(context.Background(), b.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func (g *k5Gateway) Forward(ctx context.Context, l *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	g.mu.Lock()
	g.calls = append(g.calls, scriptCall{method: method, path: pathAndQuery})
	n := int64(len(g.calls))
	g.mu.Unlock()
	if method == http.MethodDelete {
		g.deletes.Add(1)
		return http.StatusOK, []byte(`{}`), nil
	}
	g.creates.Add(1)
	switch n {
	case 1, 2:
		if d := g.advanceFor(n); d > 0 {
			time.Sleep(2 * time.Millisecond)
		}
		return http.StatusConflict, []byte(`{"error":"rate_mismatch","rate":{"cpu_ksec_micros":100,"mem_gb_ksec_micros":100,"disk_gb_kmin_micros":100}}`), nil
	case 3:
		r := <-g.release
		return r.status, []byte(r.body), r.err
	default:
		return http.StatusOK, []byte(`{"id":"sbx-reaped","cpu":2,"memory":4,"disk":10}`), nil
	}
}

func (g *b9Gateway) createsTo(appID string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if c.method == http.MethodPost && c.path == "/api/sandbox" && c.listing.AppID == appID {
			n++
		}
	}
	return n
}

type r4BlockingGateway struct {
	release chan struct{}
}

func (g *r4BlockingGateway) Forward(ctx context.Context, listing *Listing, method, path string, body, payload []byte) (int, []byte, error) {
	<-g.release
	return 0, nil, nil
}

func k5ThirdListing(t *testing.T, f *userFixture) {
	t.Helper()
	now := f.br.Now()
	l := &Listing{AppID: "prov-3",
		URL:           f.srv2.URL,
		Owner:         "0xowner3",
		State:         ListingListed,
		Rate:          appauth.Rate{CPUKSecMicros: 900, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		SealedOnly:    false,
		BrokerAppID:   "broker-1",
		FirstListedAt: now.Unix() - 3600,
		CreatedAt:     now.Unix(),
		UpdatedAt:     now.Unix()}
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), "prov-3",
		[]SnapshotSize{{Name: "agentdna-base", State: "active", CPU: 2, MemGB: 4, DiskGB: 10}}); err != nil {
		t.Fatal(err)
	}
}

type k6HangGateway struct {
	mu       sync.Mutex
	perCalls map[string]int64
	hang     chan struct{}
	hangFor  string
	blocked  chan struct{}
}

func setLimit(t *testing.T, which *time.Duration, v time.Duration) {
	t.Helper()
	old := *which
	*which = v
	t.Cleanup(func() { *which = old })
}

func (g *k6HangGateway) Forward(ctx context.Context, l *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	if l.AppID == g.hangFor && method == http.MethodPost {
		close(g.blocked)
		<-g.hang
		return 0, nil, fmt.Errorf("unblocked")
	}
	g.mu.Lock()
	g.perCalls[l.AppID]++
	g.mu.Unlock()
	if method == http.MethodDelete {
		return http.StatusOK, []byte(`{}`), nil
	}
	return http.StatusOK, []byte(`{"id":"sbx-` + l.AppID + `","cpu":2,"memory":4,"disk":10}`), nil
}

func b9Rate100() appauth.Rate {
	return appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}
}

type b9SlowProvider struct {
	mu      sync.Mutex
	creates atomic.Int64
	deletes atomic.Int64
	delay   time.Duration
	sbxID   string
}

func k5CreateAsync(t *testing.T, f *userFixture, done chan<- int) {
	t.Helper()
	go func() {
		code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
		done <- code
	}()
}

func (p *b9SlowProvider) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/sandbox":
			p.creates.Add(1)
			time.Sleep(p.delay)
			if p.sbxID != "" {
				fmt.Fprintf(w, `{"id":%q,"cpu":2,"memory":4,"disk":10}`, p.sbxID)
			} else {
				w.WriteHeader(http.StatusOK)
				fmt.Fprint(w, `{"id":"sbx-slow","cpu":2,"memory":4,"disk":10}`)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/api/info":
			fmt.Fprint(w, `{"sealed_only":false,"account":{"broker_app_id":"broker-1","rate":{"cpu_ksec_micros":100,"mem_gb_ksec_micros":100,"disk_gb_kmin_micros":100}}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/snapshots":
			fmt.Fprint(w, defaultProviderSnapshots)
		case r.Method == http.MethodDelete:
			p.deletes.Add(1)
			fmt.Fprint(w, `{}`)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	})
}

func waitForCreates(t *testing.T, g *k5Gateway, n int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if g.creates.Load() >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("only %d creates reached the gateway", g.creates.Load())
}

func addSlowListing(t *testing.T, f *userFixture, p *b9SlowProvider, appID string) {
	t.Helper()
	srv := httptest.NewServer(p.handler())
	t.Cleanup(srv.Close)
	now := f.br.Now()
	l := &Listing{AppID: appID,
		URL:           srv.URL,
		Owner:         strings.ToLower(f.ownerAddr.Hex()),
		State:         ListingListed,
		Rate:          b9Rate100(),
		SealedOnly:    false,
		BrokerAppID:   "broker-1",
		FirstListedAt: now.Unix() - 3600,
		CreatedAt:     now.Unix(),
		UpdatedAt:     now.Unix()}
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	letIn(t, f.store, appID, strings.ToLower(f.ownerAddr.Hex()), now.Unix()-1)
	f.br.OwnerReader.(*fakeRegistry).owners["prov-slow"] = f.ownerAddr
	f.br.Resolver, _ = appauth.NewStaticResolver(strings.Join([]string{
		"prov-1=0x0000000000000000000000000000000000000001",
		"prov-2=0x0000000000000000000000000000000000000002",
		"prov-slow=0x0000000000000000000000000000000000000003",
	}, ","))
}

func refreshWithSlow(t *testing.T, f *userFixture) {
	t.Helper()
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func d22DeletesOf(g *b9Gateway, sandbox string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if c.method == http.MethodDelete && strings.Contains(c.path, sandbox) {
			n++
		}
	}
	return n
}

func TestB10TwoLeftoversOfOneOrderQueueTwoDeletes(t *testing.T) {
	f := newUsageFixture(t)
	b10AbandonedOrder(t, f, "ord-2l", "acc-1", "pr-1", "key-1")
	_, _, code, _ := b10Report(t, f, []map[string]any{
		b10LeftoverItem("sbx-left-1", "ord-2l", "acc-1"),
	})
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	_, _, code, _ = b10Report(t, f, []map[string]any{
		b10LeftoverItem("sbx-left-2", "ord-2l", "acc-1"),
	})
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	rows := b10DeleteRows(t, f)
	if len(rows) != 2 {
		t.Fatalf("two leftovers of one order must queue two deletes: %+v", rows)
	}
}

func TestB9HangUpDuringDeleteClosesAndQueuesAnyway(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.br.Now = func() time.Time { return time.Unix(1800000000, 0) }
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = "prov-1"
	}), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	sbx := orders[0].SandboxID

	ctx, cancel := context.WithCancel(context.Background())
	gw := &b9Gateway{}
	gw.script = func(c b9Call) (int, []byte, error) {
		cancel()
		return 502, nil, fmt.Errorf("%w: connection closed", ErrRequestUnanswered)
	}
	f.br.ProviderGateway = gw
	path := "/api/sandbox/" + sbx
	req := httptest.NewRequest(http.MethodDelete, path, nil).WithContext(ctx)
	for k, v := range f.signUserReq(t, http.MethodDelete, path, nil, f.key) {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("hung-up delete: %d %s, want 202", rec.Code, rec.Body.String())
	}
	var parsed map[string]any
	json.Unmarshal(rec.Body.Bytes(), &parsed)
	if parsed["id"] != sbx || parsed["state"] != "deleting" {
		t.Fatalf("202 body: %s", rec.Body.String())
	}
	fresh, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh) != 1 || fresh[0].State != OrderClosed {
		t.Fatalf("the hung-up delete must close the order: %+v", fresh)
	}
	rows, err := f.store.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SandboxID != sbx {
		t.Fatalf("the hung-up delete must queue the provider delete: %+v", rows)
	}
}

func (g *b9Gateway) callCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.calls)
}

func TestB9TheReapersPassReturnsWhileItsCreateRuns(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenSQLite(dir + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	cl := &clockBox{t: time.Unix(1800000000, 0)}
	released := make(chan int, 1)
	gw := &b9Gateway{}
	gw.script = func(c b9Call) (int, []byte, error) {
		return <-released, []byte(`{"id":"sbx-reaped","cpu":2,"memory":4,"disk":10}`), nil
	}
	br := &Broker{Store: store,
		AppID:           "broker-1",
		ProviderGateway: gw,
		Now:             cl.Now,
		PassDeadline:    100 * time.Millisecond}
	now := cl.Now()
	if err := store.UpsertListing(context.Background(), &Listing{AppID: "prov-1",
		URL:         "http://prov1.invalid",
		Owner:       "0xowner",
		State:       ListingListed,
		Rate:        b9Rate100(),
		BrokerAppID: "broker-1",
		CreatedAt:   now.Unix(),
		UpdatedAt:   now.Unix()}); err != nil {
		t.Fatal(err)
	}
	o := &Order{ID: "ord-pass", ProviderAppID: "prov-1", AccountID: "acc-1",
		PrincipalID: "pr-1", KeyID: "k-1", CPU: 2, MemGB: 4, DiskGB: 10,
		State: OrderPlacing, CreatedAt: now.Add(-10 * time.Minute).Unix(), UpdatedAt: now.Unix()}
	if err := store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := store.SavePlacingForward(context.Background(), "ord-pass", "prov-1", []byte(`{}`), []byte(`{}`), now.Add(-3*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	setLimit(t, &reaperQuietAfter, 100*time.Millisecond)
	setLimit(t, &createCallLimit, 30*time.Second)
	done := make(chan error, 1)
	go func() { done <- br.ReapPlacingOrders(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the reaper's pass blocked on its own create instead of returning at its deadline")
	}
	select {
	case released <- http.StatusOK:
	default:
		t.Fatal("the reaper's create never ran")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		fresh, err := store.GetOrder(context.Background(), "ord-pass")
		if err == nil && fresh.State == OrderAbandoned {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	fresh, err := store.GetOrder(context.Background(), "ord-pass")
	if err != nil || fresh.State != OrderAbandoned {
		t.Fatalf("the detached create's answer was not handled: %+v err=%v", fresh, err)
	}
	rows, err := store.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SandboxID != "sbx-reaped" {
		t.Fatalf("the reaped sandbox must be queued for delete: %+v", rows)
	}
	if err := br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := gw.callCount(); got != 1 {
		t.Fatalf("the settled order was reaped again: %d calls", got)
	}
}

func b10AbandonedOrder(t *testing.T, f *usageFixture, id, acc, principal, key string) {
	t.Helper()
	now := f.br.Now().Unix()
	o := &Order{ID: id, ProviderAppID: "prov-1", AccountID: acc,
		PrincipalID: principal, KeyID: key, CPU: 2, MemGB: 4, DiskGB: 10,
		State: OrderPlacing, CreatedAt: now, UpdatedAt: now}
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := f.store.AbandonPlacing(context.Background(), id, now); err != nil {
		t.Fatal(err)
	}
}

type b9Call struct {
	listing *Listing
	method  string
	path    string
}

type b9Gateway struct {
	mu            sync.Mutex
	calls         []b9Call
	deletePayload []byte
	script        func(call b9Call) (int, []byte, error)
}

func (a *recordingAlerter) ofKind(kind alert.Kind) []recordedAlert {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []recordedAlert
	for _, al := range a.alerts {
		if al.kind == kind {
			out = append(out, al)
		}
	}
	return out
}

func (g *b9Gateway) deletesTo(appID string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if c.method == http.MethodDelete && c.listing.AppID == appID {
			n++
		}
	}
	return n
}

var farFuture = time.Unix(1900000000, 0).Unix()
