package acctbroker

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

type q1HangupStore struct {
	Store
	before func()
}

func (s q1HangupStore) PlaceOrder(ctx context.Context, o *Order, heldUntil, now int64, forwardBody, payload []byte) error {
	s.before()
	return s.Store.PlaceOrder(ctx, o, heldUntil, now, forwardBody, payload)
}

func q1CallCtx(t *testing.T, f *userFixture, ctx context.Context, method, path string, body []byte) (int, []byte) {
	t.Helper()
	if body == nil {
		body = []byte{}
	}
	hdr := f.signUserReq(t, method, path, body, f.key)
	var rd io.Reader = bytes.NewReader(body)
	req, err := http.NewRequestWithContext(ctx, method, "http://broker"+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func q1WantNothingStored(t *testing.T, store *SQLiteStore, gw *b9Gateway) {
	t.Helper()
	orders, err := store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(orders) != 0 {
		t.Fatalf("%d orders left behind: %+v", len(orders), orders)
	}
	var claims int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM order_work_claims`).Scan(&claims); err != nil {
		t.Fatal(err)
	}
	if claims != 0 {
		t.Fatalf("%d work claims left behind", claims)
	}
	var forwards int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM placing_forwards`).Scan(&forwards); err != nil {
		t.Fatal(err)
	}
	if forwards != 0 {
		t.Fatalf("%d placing forwards left behind", forwards)
	}
	if n := gw.callCount(); n != 0 {
		t.Fatalf("the provider was asked %d times", n)
	}
}

func TestQ1HangupDuringPlacementLeavesAnOpenOrder(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	gw := &b9Gateway{}
	gw.script = func(b9Call) (int, []byte, error) {
		return 200, []byte(`{"id":"sbx-1","cpu":2,"memory":4,"disk":10}`), nil
	}
	f.br.ProviderGateway = gw
	ctx, cancel := context.WithCancel(context.Background())
	f.br.Store = q1HangupStore{Store: f.store, before: cancel}
	if code, body := q1CallCtx(t, f, ctx, http.MethodPost, "/api/sandbox", createBody(f, nil)); code != http.StatusOK {
		t.Fatalf("code = %d body %s", code, body)
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil || len(orders) != 1 || orders[0].State != OrderOpen || orders[0].SandboxID != "sbx-1" || gw.callCount() != 1 {
		t.Fatalf("%d calls, orders %+v %v", gw.callCount(), orders, err)
	}
}

func TestQ1ThirdInsertFailureLeavesNothing(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	gw := &b9Gateway{}
	gw.script = func(c b9Call) (int, []byte, error) {
		t.Errorf("the provider was asked anyway: %v", c)
		return 0, nil, nil
	}
	f.br.ProviderGateway = gw
	if _, err := f.store.db.Exec(`CREATE TRIGGER q1_no_forward BEFORE INSERT ON placing_forwards
		BEGIN SELECT RAISE(ABORT, 'q1 refuses forwards'); END;`); err != nil {
		t.Fatal(err)
	}
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusInternalServerError {
		t.Fatalf("code = %d body %s", code, body)
	}
	q1WantNothingStored(t, f.store, gw)
}
