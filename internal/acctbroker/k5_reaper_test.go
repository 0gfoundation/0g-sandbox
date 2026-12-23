package acctbroker

import (
	"context"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type clockBox struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clockBox) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clockBox) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type k5Resp struct {
	status int
	body   string
	err    error
}

type k5Gateway struct {
	mu         sync.Mutex
	calls      []scriptCall
	creates    atomic.Int64
	deletes    atomic.Int64
	release    chan k5Resp
	advanceFor func(n int64) time.Duration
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

func (g *k5Gateway) deleteCount() int64 { return g.deletes.Load() }

func k5ThirdListing(t *testing.T, f *userFixture) {
	t.Helper()
	now := f.br.Now()
	l := &Listing{AppID: "prov-3", URL: f.srv2.URL, Registry: f.br.Registry, ChainID: f.br.ChainID,
		Owner: "0xowner3", Nonce: "n3", ExpiresAt: now.Add(time.Hour).Unix(),
		State: ListingListed, Rate: appauth.Rate{CPUKSecMicros: 900, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}, SealedOnly: false, BrokerAppID: "broker-1",
		FirstListedAt: now.Unix() - 3600, CreatedAt: now.Unix(), UpdatedAt: now.Unix()}
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), "prov-3",
		[]SnapshotSize{{Name: "agentdna-base", State: "active", CPU: 2, MemGB: 4, DiskGB: 10}}); err != nil {
		t.Fatal(err)
	}
}

func k5CreateAsync(t *testing.T, f *userFixture, done chan<- int) {
	t.Helper()
	go func() {
		code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
		done <- code
	}()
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

func TestK5ReaperLeavesInFlightCreateAlone(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	k5ThirdListing(t, f)
	c := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = c.Now
	g := &k5Gateway{release: make(chan k5Resp), advanceFor: func(n int64) time.Duration { return 29 * time.Second }}
	f.br.ProviderGateway = g
	done := make(chan int)
	k5CreateAsync(t, f, done)
	waitForCreates(t, g, 3)
	c.advance(61 * time.Second)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	g.release <- k5Resp{status: http.StatusOK, body: `{"id":"sbx-good","cpu":2,"memory":4,"disk":10}`}
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("create answered %d, want 200: the reaper acted on an in-flight create", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("create did not finish")
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	opened := false
	for _, o := range orders {
		if o.SandboxID == "sbx-good" && o.State == OrderOpen {
			opened = true
		}
	}
	if !opened {
		t.Fatalf("the just-opened order was not left open: %+v", orders)
	}
	if g.deleteCount() != 0 {
		t.Fatalf("the sandbox the user was just given was deleted: %d deletes", g.deleteCount())
	}
}

func TestK5ReaperClaimBeatsAnOldButHeldForward(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	k5ThirdListing(t, f)
	c := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = c.Now
	g := &k5Gateway{release: make(chan k5Resp), advanceFor: func(n int64) time.Duration { return 50 * time.Second }}
	f.br.ProviderGateway = g
	done := make(chan int)
	k5CreateAsync(t, f, done)
	waitForCreates(t, g, 3)
	c.advance(61 * time.Second)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if g.creates.Load() != 3 {
		t.Fatalf("the reaper repeated a create whose order the create path still holds: %d creates", g.creates.Load())
	}
	g.release <- k5Resp{status: http.StatusOK, body: `{"id":"sbx-good","cpu":2,"memory":4,"disk":10}`}
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("create answered %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("create did not finish")
	}
	if g.deleteCount() != 0 {
		t.Fatalf("the sandbox was deleted while the order was opening: %d deletes", g.deleteCount())
	}
}

func TestK5OpenOrderIsNeverAbandoned(t *testing.T) {
	f := newUserFixture(t)
	now := f.br.Now().Unix()
	o := &Order{ID: "ord-open", ProviderAppID: "prov-1", SandboxID: "sbx-open", AccountID: "acc-1",
		PrincipalID: "pr-1", KeyID: "key-1", CPU: 1, MemGB: 1, DiskGB: 1,
		State: OrderOpen, CreatedAt: now, UpdatedAt: now, OpenedAt: now}
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetOrderForward(context.Background(), "ord-open", OrderAbandoned, now+1); err == nil {
		t.Fatal("an open order was abandoned")
	}
	o2 := &Order{ID: "ord-closed", ProviderAppID: "prov-1", SandboxID: "sbx-closed", AccountID: "acc-1",
		PrincipalID: "pr-1", KeyID: "key-1", CPU: 1, MemGB: 1, DiskGB: 1,
		State: OrderClosed, CreatedAt: now, UpdatedAt: now, OpenedAt: now}
	if err := f.store.CreateOrder(context.Background(), o2); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetOrderForward(context.Background(), "ord-closed", OrderAbandoned, now+1); err == nil {
		t.Fatal("a closed order was abandoned")
	}
	o3 := &Order{ID: "ord-placing", ProviderAppID: "prov-1", AccountID: "acc-1",
		PrincipalID: "pr-1", KeyID: "key-1", CPU: 1, MemGB: 1, DiskGB: 1,
		State: OrderPlacing, CreatedAt: now, UpdatedAt: now}
	if err := f.store.CreateOrder(context.Background(), o3); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetOrderForward(context.Background(), "ord-placing", OrderAbandoned, now+1); err != nil {
		t.Fatalf("a placing order could not be abandoned: %v", err)
	}
}
