package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"
)

type k6Clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *k6Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *k6Clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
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

func TestK6UserDeleteClosesOrderAtOnceWithoutRequestRetries(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	sbx := createUserForK6(t, f)
	f.prov1.failMode = "delete_503"
	code, _ := f.call(t, http.MethodDelete, "/api/sandbox/"+sbx, nil, nil)
	_ = code
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if orders[0].State != OrderClosed {
		t.Fatalf("order after delete = %s, want closed at once", orders[0].State)
	}
	if got := f.prov1.deletes.Load(); got > 1 {
		t.Fatalf("the delete was retried on the request: %d attempts", got)
	}
}

func TestK6MismatchDeleteTriesItselfOnceOnRequest(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.answerCpuDelta = 1
	f.prov1.failMode = "delete_503"
	code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = "prov-1"
	}), nil)
	if code != http.StatusConflict {
		t.Fatalf("size mismatch: %d", code)
	}
	if got := f.prov1.deletes.Load(); got > 1 {
		t.Fatalf("the mismatch delete was retried on the request: %d attempts", got)
	}
}

type k6HangGateway struct {
	mu       sync.Mutex
	perCalls map[string]int64
	hang     chan struct{}
	hangFor  string
	blocked  chan struct{}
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
	return http.StatusOK, []byte(`{"id":"sbx-` + l.AppID + `","cpu":2,"mem_gb":4,"disk_gb":10}`), nil
}

func TestK6HangingProviderDoesNotStallTheReaperPass(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	cl := &k6Clock{t: time.Unix(1800000000, 0)}
	f.br.Now = cl.Now
	now := cl.Now().Unix()
	g := &k6HangGateway{hang: make(chan struct{}), hangFor: "prov-1", blocked: make(chan struct{}), perCalls: map[string]int64{}}
	f.br.ProviderGateway = g
	for _, spec := range [][2]string{{"ord-h1", "prov-1"}, {"ord-h2", "prov-2"}} {
		o := &Order{ID: spec[0], ProviderAppID: spec[1], SandboxID: "", AccountID: "acc-1",
			PrincipalID: "pr-1", KeyID: "key-1", CPU: 2, MemGB: 4, DiskGB: 10,
			State: OrderPlacing, CreatedAt: now - 300, UpdatedAt: now - 300}
		if err := f.store.CreateOrder(context.Background(), o); err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(map[string]any{"account_id": "acc-1", "principal_id": "pr-1", "key_id": "key-1", "order_id": spec[0]})
		sentAt := now - 120
		if spec[0] == "ord-h2" {
			sentAt = now - 90
		}
		if err := f.store.SavePlacingForward(context.Background(), spec[0], spec[1], []byte(`{}`), payload, sentAt); err != nil {
			t.Fatal(err)
		}
	}
	reaped := make(chan error, 1)
	go func() { reaped <- f.br.ReapPlacingOrders(context.Background()) }()
	_ = time.Now
	select {
	case <-g.blocked:
	case <-time.After(3 * time.Second):
		t.Fatal("the hanging provider was never called")
	}
	deadline := time.Now().Add(3 * time.Second)
	settled := false
	for time.Now().Before(deadline) {
		order, err := f.store.GetOrder(context.Background(), "ord-h2")
		if err == nil && order.State == OrderAbandoned {
			settled = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !settled {
		t.Fatal("the healthy provider's order was not settled while the other provider hung")
	}
	close(g.hang)
	<-reaped
}
