package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func r5FailDeleteQueue(t *testing.T, f *userFixture) {
	t.Helper()
	if _, err := f.store.db.Exec(`CREATE TRIGGER r5_fail_pd BEFORE INSERT ON provider_deletes BEGIN SELECT RAISE(ABORT, 'queue down'); END`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.store.db.Exec(`DROP TRIGGER r5_fail_pd`) })
}

func r5DropFailDeleteQueue(t *testing.T, f *userFixture) {
	t.Helper()
	if _, err := f.store.db.Exec(`DROP TRIGGER r5_fail_pd`); err != nil {
		t.Fatal(err)
	}
}

func r5ProviderDeleteRows(t *testing.T, f *userFixture) int64 {
	t.Helper()
	var rows int64
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM provider_deletes`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

func r5PlacingForward(t *testing.T, f *userFixture, orderID string, updatedAt int64) {
	t.Helper()
	forward := map[string]any{"cpu": 2, "mem_gb": 4, "disk_gb": 10, "image": "img"}
	fwdJSON, _ := json.Marshal(forward)
	payload, _ := json.Marshal(map[string]any{"account_id": "acc-1", "principal_id": "pr-1", "key_id": "key-1", "order_id": orderID})
	if err := f.store.SavePlacingForward(context.Background(), orderID, "prov-1", fwdJSON, payload, updatedAt); err != nil {
		t.Fatal(err)
	}
}

func TestR5ReaperAbandonAndDeleteAreOneTransaction(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	now := f.br.Now().Unix()
	orderID := "ord-r5-reaper"
	if err := f.store.CreateOrder(context.Background(), &Order{
		ID: orderID, ProviderAppID: "prov-1", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		CPU: 2, MemGB: 4, DiskGB: 10, Rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		State: OrderPlacing, CreatedAt: now - 120, UpdatedAt: now - 120,
	}); err != nil {
		t.Fatal(err)
	}
	r5PlacingForward(t, f, orderID, now-120)
	r5FailDeleteQueue(t, f)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	ord, err := f.store.GetOrder(context.Background(), orderID)
	if err != nil {
		t.Fatal(err)
	}
	if ord.State != OrderPlacing {
		t.Fatalf("a failed delete queue left the order %s, want placing", ord.State)
	}
	if rows := r5ProviderDeleteRows(t, f); rows != 0 {
		t.Fatalf("a failed abandon still queued %d deletes", rows)
	}
	r5DropFailDeleteQueue(t, f)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	ord, err = f.store.GetOrder(context.Background(), orderID)
	if err != nil {
		t.Fatal(err)
	}
	if ord.State != OrderAbandoned {
		t.Fatalf("after the queue recovers the order is %s, want abandoned", ord.State)
	}
	if rows := r5ProviderDeleteRows(t, f); rows != 1 {
		t.Fatalf("after the queue recovers %d deletes queued, want 1", rows)
	}
}

func TestR5SizeMismatchAbandonAndDeleteAreOneTransaction(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.answerCpuDelta = 1
	f.prov1.failMode = "delete_503"
	r5FailDeleteQueue(t, f)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = "prov-1"
	}), nil)
	if code != http.StatusConflict {
		t.Fatalf("size mismatch answered %d %s", code, body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	states := map[string]bool{}
	for _, o := range orders {
		states[string(o.State)] = true
	}
	if !states[string(OrderPlacing)] {
		t.Fatalf("a failed delete queue left no placing order: %v", orders)
	}
	if rows := r5ProviderDeleteRows(t, f); rows != 0 {
		t.Fatalf("a failed size-mismatch abandon queued %d deletes", rows)
	}
}

func TestR5UserDeleteCloseAndDeleteAreOneTransaction(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	sbx := orders[0].SandboxID
	f.prov1.failMode = "delete_503"
	r5FailDeleteQueue(t, f)
	f.call(t, http.MethodDelete, "/api/sandbox/"+sbx, nil, nil)
	after, _ := f.store.GetOrder(context.Background(), orders[0].ID)
	if after.State != OrderOpen {
		t.Fatalf("a failed delete queue closed the order: %s", after.State)
	}
	if rows := r5ProviderDeleteRows(t, f); rows != 0 {
		t.Fatalf("a failed close queued %d deletes", rows)
	}
	r5DropFailDeleteQueue(t, f)
	f.call(t, http.MethodDelete, "/api/sandbox/"+sbx, nil, nil)
	after, _ = f.store.GetOrder(context.Background(), orders[0].ID)
	if after.State != OrderClosed {
		t.Fatalf("after the queue recovers the order is %s, want closed", after.State)
	}
	if rows := r5ProviderDeleteRows(t, f); rows != 1 {
		t.Fatalf("after the queue recovers %d deletes queued, want 1", rows)
	}
}
