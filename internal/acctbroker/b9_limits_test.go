package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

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

func (g *b9Gateway) payloads() []byte {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.deletePayload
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

func (g *b9Gateway) callCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.calls)
}

var farFuture = time.Unix(1900000000, 0).Unix()

func setLimit(t *testing.T, which *time.Duration, v time.Duration) {
	t.Helper()
	old := *which
	*which = v
	t.Cleanup(func() { *which = old })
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

func addSlowListing(t *testing.T, f *userFixture, p *b9SlowProvider, appID string) {
	t.Helper()
	srv := httptest.NewServer(p.handler())
	t.Cleanup(srv.Close)
	now := f.br.Now()
	l := &Listing{AppID: appID, URL: srv.URL, Registry: f.br.Registry, ChainID: f.br.ChainID,
		Owner: strings.ToLower(f.ownerAddr.Hex()), Nonce: appID + "-nonce", ExpiresAt: now.Add(time.Hour).Unix(),
		State: ListingListed, Rate: b9Rate100(), SealedOnly: false, BrokerAppID: "broker-1",
		FirstListedAt: now.Unix() - 3600, CreatedAt: now.Unix(), UpdatedAt: now.Unix()}
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	if applied, err := f.store.AdmitListing(context.Background(), appID, "0xadmin", strings.ToLower(f.ownerAddr.Hex()), now.Unix()-1); err != nil || !applied {
		t.Fatal(applied, err)
	}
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

func TestB9CreateAnsweredAfterTheOldLimitSucceeds(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	slow := &b9SlowProvider{delay: 900 * time.Millisecond}
	addSlowListing(t, f, slow, "prov-slow")
	refreshWithSlow(t, f)
	setLimit(t, &otherCallLimit, 300*time.Millisecond)
	setLimit(t, &actionCallLimit, 300*time.Millisecond)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = "prov-slow"
	}), nil)
	if code != http.StatusOK {
		t.Fatalf("create answered within the limit: %d %s", code, body)
	}
	if got := slow.creates.Load(); got != 1 {
		t.Fatalf("the slow provider was called %d times, want 1", got)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].SandboxID != "sbx-slow" {
		t.Fatalf("orders: %+v", orders)
	}
}

func TestB9UnansweredCreateIs504AndTheReaperSettlesIt(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	oldCreate := createCallLimit
	createCallLimit = 400 * time.Millisecond
	t.Cleanup(func() { createCallLimit = oldCreate })
	slow := &b9SlowProvider{delay: 1200 * time.Millisecond}
	addSlowListing(t, f, slow, "prov-slow")
	refreshWithSlow(t, f)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = "prov-slow"
	}), nil)
	if code != http.StatusGatewayTimeout {
		t.Fatalf("unanswered create: %d %s, want 504", code, body)
	}
	var parsed map[string]any
	json.Unmarshal(body, &parsed)
	if parsed["error"] != "create_unanswered" {
		t.Fatalf("unanswered create body: %s", body)
	}
	if parsed["provider_app_id"] != "prov-slow" {
		t.Fatalf("unanswered create must name its provider: %s", body)
	}
	if got := f.prov1.creates.Load() + f.prov2.creates.Load(); got != 0 {
		t.Fatalf("an unanswered create moved on: %d creates at other providers", got)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].SandboxID != "" || orders[0].State != OrderPlacing {
		t.Fatalf("the unanswered order must stay placing: %+v", orders)
	}
	forwards, _ := f.store.ListPlacingForwards(context.Background())
	if len(forwards) != 1 || forwards[0].OrderID != orders[0].ID {
		t.Fatalf("the unanswered order must keep its forward: %+v", forwards)
	}
	var claims int64
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM order_work_claims`).Scan(&claims); err != nil {
		t.Fatal(err)
	}
	if claims != 0 {
		t.Fatalf("claims left behind: %d", claims)
	}

	setLimit(t, &reaperQuietAfter, 900*time.Millisecond)
	cl := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = cl.Now
	cl.advance(400 * time.Millisecond)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := slow.creates.Load(); got != 1 {
		t.Fatalf("the reaper did not leave the order alone until the window passed (creates: %d)", got)
	}
	createCallLimit = 20 * time.Second
	cl.advance(2 * time.Second)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := slow.creates.Load(); got != 2 {
		t.Fatalf("the reaper did not settle the order after its window (creates: %d)", got)
	}
	orders, _ = f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderAbandoned {
		t.Fatalf("the reaper did not abandon the order: %+v", orders)
	}
	forwards, _ = f.store.ListPlacingForwards(context.Background())
	if len(forwards) != 0 {
		t.Fatalf("the settled order kept its forward: %+v", forwards)
	}
}

func TestB9UnsentCreateAbandonsAtOnceAndMovesOn(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	gw := &b9Gateway{}
	gw.script = func(c b9Call) (int, []byte, error) {
		if c.listing.AppID == "prov-1" {
			return 0, nil, fmt.Errorf("%w: dial refused", ErrRequestUnsent)
		}
		return http.StatusOK, []byte(`{"id":"sbx-second","cpu":2,"memory":4,"disk":10}`), nil
	}
	f.br.ProviderGateway = gw
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	if gw.createsTo("prov-2") != 1 {
		t.Fatal("the unsent create did not move on to the second candidate")
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 2 {
		t.Fatalf("want two orders, got %+v", orders)
	}
	for _, o := range orders {
		if o.ProviderAppID == "prov-1" && o.State != OrderAbandoned {
			t.Fatalf("the unsent candidate's order must be abandoned at once: %+v", o)
		}
	}
	forwards, _ := f.store.ListPlacingForwards(context.Background())
	if len(forwards) != 0 {
		t.Fatalf("the abandoned order is repeated by the reaper: %+v", forwards)
	}
	cl := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = cl.Now
	setLimit(t, &reaperQuietAfter, 100*time.Millisecond)
	cl.advance(time.Second)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := gw.createsTo("prov-1"); got != 1 {
		t.Fatalf("a create was repeated at the first provider after its order was abandoned: %d", got)
	}
}

func TestB9HangUpDuringCreateSettlesAsUnanswered(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	setLimit(t, &createCallLimit, 25*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gw := &b9Gateway{}
	gw.script = func(c b9Call) (int, []byte, error) {
		cancel()
		return 0, nil, fmt.Errorf("%w: connection closed", ErrRequestUnanswered)
	}
	f.br.ProviderGateway = gw
	key, _ := f.accounts.LookupKey(ctx, f.addr)
	uc := &userContext{address: f.addr, key: key}
	body := createBody(f, func(b map[string]any) { b["provider_app_id"] = "prov-1" })
	resp, code := f.br.handleCreate(ctx, uc, body)
	if code != http.StatusGatewayTimeout {
		t.Fatalf("a hung-up create must end unanswered: %d %s", code, resp)
	}
	var parsed map[string]any
	json.Unmarshal(resp, &parsed)
	if parsed["error"] != "create_unanswered" {
		t.Fatalf("body: %s", resp)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderPlacing || orders[0].SandboxID != "" {
		t.Fatalf("the hung-up order must stay placing with its forward: %+v", orders)
	}
	forwards, _ := f.store.ListPlacingForwards(context.Background())
	if len(forwards) != 1 {
		t.Fatalf("the hung-up create lost its forward: %+v", forwards)
	}
	var claims int64
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM order_work_claims`).Scan(&claims); err != nil {
		t.Fatal(err)
	}
	if claims != 0 {
		t.Fatalf("claims left behind: %d", claims)
	}
}

func TestB9UnreachableDeleteIsAcceptedAsDeleting(t *testing.T) {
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
	gw := &b9Gateway{}
	gw.script = func(c b9Call) (int, []byte, error) {
		if c.method == http.MethodDelete {
			return 502, []byte(`{"error":"unreachable"}`), fmt.Errorf("dial failed")
		}
		return http.StatusOK, []byte(`{}`), nil
	}
	f.br.ProviderGateway = gw
	code, body = f.call(t, http.MethodDelete, "/api/sandbox/"+sbx, nil, nil)
	if code != http.StatusAccepted {
		t.Fatalf("unreachable delete: %d %s, want 202", code, body)
	}
	var parsed map[string]any
	json.Unmarshal(body, &parsed)
	if parsed["id"] != sbx || parsed["state"] != "deleting" {
		t.Fatalf("202 body: %s", body)
	}
	fresh, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(fresh) != 1 || fresh[0].State != OrderClosed {
		t.Fatalf("the order must be closed whatever the provider answered: %+v", fresh)
	}
	rows, err := f.store.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SandboxID != sbx {
		t.Fatalf("the delete must be queued: %+v", rows)
	}
	cl := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = cl.Now
	gw.script = func(c b9Call) (int, []byte, error) {
		return http.StatusOK, []byte(`{}`), nil
	}
	cl.advance(2 * time.Minute)
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := gw.deletesTo("prov-1"); got != 2 {
		t.Fatalf("the queued delete was not retried once the provider was back (%d)", got)
	}
	rows, err = f.store.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("the queued delete stayed due: %+v", rows)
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
	br := &Broker{Store: store, AppID: "broker-1", ChainID: 16602,
		Registry:        "0x1234567890123456789012345678901234567890",
		ProviderGateway: gw, Now: cl.Now, PassDeadline: 100 * time.Millisecond}
	now := cl.Now()
	if err := store.UpsertListing(context.Background(), &Listing{AppID: "prov-1", URL: "http://prov1.invalid",
		Registry: br.Registry, ChainID: br.ChainID, Owner: "0xowner", Nonce: "n", ExpiresAt: now.Add(time.Hour).Unix(),
		State: ListingListed, Rate: b9Rate100(), BrokerAppID: "broker-1", CreatedAt: now.Unix(), UpdatedAt: now.Unix()}); err != nil {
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

func TestB9TheReaperDeletesTheForeignSandboxKeepsTheOrdersOwn(t *testing.T) {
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
	br := &Broker{Store: store, AppID: "broker-1", ChainID: 16602,
		Registry:        "0x1234567890123456789012345678901234567890",
		ProviderGateway: gw, Now: cl.Now, PassDeadline: 2 * time.Second}
	now := cl.Now()
	if err := store.UpsertListing(context.Background(), &Listing{AppID: "prov-1", URL: "http://prov1.invalid",
		Registry: br.Registry, ChainID: br.ChainID, Owner: "0xowner", Nonce: "n", ExpiresAt: now.Add(time.Hour).Unix(),
		State: ListingListed, Rate: b9Rate100(), BrokerAppID: "broker-1", CreatedAt: now.Unix(), UpdatedAt: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	o := &Order{ID: "ord-lost", ProviderAppID: "prov-1", AccountID: "acc-1",
		PrincipalID: "pr-1", KeyID: "k-1", CPU: 2, MemGB: 4, DiskGB: 10,
		State: OrderPlacing, CreatedAt: now.Add(-10 * time.Minute).Unix(), UpdatedAt: now.Unix()}
	if err := store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := store.SavePlacingForward(context.Background(), "ord-lost", "prov-1", []byte(`{}`), []byte(`{}`), now.Add(-3*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	setLimit(t, &reaperQuietAfter, 100*time.Millisecond)
	setLimit(t, &createCallLimit, 30*time.Second)
	done := make(chan error, 1)
	go func() { done <- br.ReapPlacingOrders(context.Background()) }()
	time.Sleep(300 * time.Millisecond)
	if err := store.SetOrderOpen(context.Background(), "ord-lost", "sbx-orders-own", 2, 4, 10, b9Rate100()); err != nil {
		t.Fatal(err)
	}
	released <- http.StatusOK
	<-done
	fresh, err := store.GetOrder(context.Background(), "ord-lost")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.State != OrderOpen || fresh.SandboxID != "sbx-orders-own" {
		t.Fatalf("the order must keep the sandbox it opened: %+v", fresh)
	}
	rows, err := store.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SandboxID != "sbx-reaped" {
		t.Fatalf("the reaper's own sandbox must be queued for delete and the order's kept: %+v", rows)
	}
}
