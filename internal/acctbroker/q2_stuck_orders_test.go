package acctbroker

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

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
	br := &Broker{Store: store, AppID: "broker-1", ChainID: 16602,
		Registry:        "0x1234567890123456789012345678901234567890",
		ProviderGateway: gw, Now: cl.Now}
	return store, br, cl, gw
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

func TestQ2StuckPlacingOrderIsAbandonedAfterGiveUp(t *testing.T) {
	store, br, cl, gw := q2Fixture(t)
	now := cl.Now()
	q2Order(t, store, now, "ord-stuck", OrderPlacing, 29*time.Minute)
	q2Order(t, store, now, "ord-fwd", OrderPlacing, 33*time.Minute)
	q2Order(t, store, now, "ord-claimed", OrderPlacing, 33*time.Minute)
	q2Order(t, store, now, "ord-open", OrderOpen, 33*time.Minute)
	if err := store.SavePlacingForward(context.Background(), "ord-fwd", "prov-1", []byte(`{}`), []byte(`{}`), now.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimOrderWork(context.Background(), "ord-claimed", now.Add(5*time.Minute).Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}

	if err := br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"ord-stuck", "ord-fwd", "ord-claimed", "ord-open"} {
		o, err := store.GetOrder(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		want := OrderPlacing
		if id == "ord-open" {
			want = OrderOpen
		}
		if o.State != want {
			t.Fatalf("%s: %s before giveup, want %s", id, o.State, want)
		}
	}

	cl.advance(2 * time.Minute)
	if err := br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	o, err := store.GetOrder(context.Background(), "ord-stuck")
	if err != nil {
		t.Fatal(err)
	}
	if o.State != OrderAbandoned {
		t.Fatalf("ord-stuck: %s after giveup, want abandoned", o.State)
	}
	for _, id := range []string{"ord-fwd", "ord-claimed"} {
		if o, err := store.GetOrder(context.Background(), id); err != nil || o.State != OrderPlacing {
			t.Fatalf("%s = %+v err %v, want still placing", id, o, err)
		}
	}
	if o, err := store.GetOrder(context.Background(), "ord-open"); err != nil || o.State != OrderOpen {
		t.Fatalf("ord-open = %+v err %v, want open", o, err)
	}
	orders, err := store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen, OrderPlacing)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range orders {
		if o.ID == "ord-stuck" {
			t.Fatal("the list still shows the abandoned order")
		}
	}
	if n := gw.callCount(); n != 0 {
		t.Fatalf("the provider was asked %d times", n)
	}
}

func TestQ2StuckOrderPassIsCapped(t *testing.T) {
	store, br, cl, _ := q2Fixture(t)
	now := cl.Now()
	for i := 0; i < 102; i++ {
		q2Order(t, store, now, fmt.Sprintf("ord-cap-%03d", i), OrderPlacing, 33*time.Minute)
	}
	if err := br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	var abandoned int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM orders WHERE state=?`, string(OrderAbandoned)).Scan(&abandoned); err != nil {
		t.Fatal(err)
	}
	if abandoned != 100 {
		t.Fatalf("%d stuck orders abandoned in one pass, want 100", abandoned)
	}
	if err := br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	var after int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM orders WHERE state=?`, string(OrderAbandoned)).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != 102 {
		t.Fatalf("%d abandoned after the second pass, want 102", after)
	}
}
