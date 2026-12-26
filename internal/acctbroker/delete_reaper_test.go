package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"net/http"
)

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
	r5PlacingForward(t, f, orderID, now-300)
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

func TestR5TwoDeletePassesNeverSendTheSameDeleteAtOnce(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.PassDeadline = 100 * time.Millisecond
	gate := &r5HangingGateway{release: make(chan struct{})}
	f.br.ProviderGateway = gate
	defer gate.shutdown()
	r5DueDeletes(t, f, 1)
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := gate.entries.Load(); got != 1 {
		t.Fatalf("two passes sent %d forwards for one delete, want 1", got)
	}
}

func TestR7bAStrayPlacingForwardRowIsSweptOnTheReaperPass(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, _ := r7bCreateWithEnvMarker(t, f, nil)
	if code != http.StatusOK {
		t.Fatal("create did not open")
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err := f.store.SavePlacingForward(context.Background(), orders[0].ID, "prov-1",
		[]byte(`{"env":{"SECRET":"r7b-env-at-rest-marker"}}`), []byte(`{}`), f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.store.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM placing_forwards`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("stray row not planted: %d", count)
	}
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.store.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM placing_forwards`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("the sweep left %d placing-forward rows behind", count)
	}
}

func TestAR1ReaperRepeatsTheUnansweredCreateWithItsOwnName(t *testing.T) {
	f := newUserFixture(t)
	f.prov1.snapshots.Store(ar1Snaps(ar1Snap("alpha", ar1OtherImage, 2)))
	f.prov2.snapshots.Store(ar1Snaps(ar1Snap("beta", ar1Image, 2)))
	f.addListings()
	gw := &ar1Gateway{err: errors.New("deadline exceeded"),
		answer: `{"id":"sbx-repeated","cpu":2,"memory":4,"disk":10}`}
	f.br.ProviderGateway = gw
	body, _ := json.Marshal(map[string]any{"image_hash": ar1Image})
	code, _ := f.call(t, http.MethodPost, "/api/sandbox", body, nil)
	if code != http.StatusGatewayTimeout {
		t.Fatalf("unanswered create: code %d", code)
	}
	if len(gw.bodies) != 1 {
		t.Fatalf("the broker moved on after an unanswered create: %d tries", len(gw.bodies))
	}
	var got map[string]any
	json.Unmarshal([]byte(gw.bodies[0]), &got)
	if got["snapshot"] != "beta" {
		t.Fatalf("stored forward names %v", got["snapshot"])
	}
	later := f.br.Now().Add(reaperQuietAfter + time.Minute)
	f.br.Now = func() time.Time { return later }
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(gw.bodies) != 2 {
		t.Fatalf("the reaper did not repeat the create: %d tries", len(gw.bodies))
	}
	json.Unmarshal([]byte(gw.bodies[1]), &got)
	if got["snapshot"] != "beta" {
		t.Fatalf("the reaper repeated snapshot %v", got["snapshot"])
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderAbandoned {
		t.Fatalf("orders = %+v", orders)
	}
	deletes, _ := f.store.DueProviderDeletes(context.Background(), farFuture)
	if len(deletes) != 1 || deletes[0].SandboxID != "sbx-repeated" {
		t.Fatalf("deletes = %+v", deletes)
	}
}

func TestAR3TheReaperFindsAndDeletesTheSandboxOfAKilledCheck(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	f.prov1.answerEnv.Store(ar3CertEnv(ar3WrongImage))
	split, _, err := splitCreateBody([]byte(fmt.Sprintf(`{"snapshot":"agentdna-base","sealed":true,"image_hash":%q}`, ar3Image)))
	if err != nil {
		t.Fatal(err)
	}
	now := f.br.Now().Unix()
	order := &Order{ID: "ord-ar3", ProviderAppID: "prov-1", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr,
		CPU: 2, MemGB: 4, DiskGB: 10, Rate: f.prov1.rate, State: OrderPlacing, CreatedAt: now, UpdatedAt: now}
	payload, _ := json.Marshal(map[string]any{"account_id": "acc-1", "principal_id": "pr-1", "key_id": f.addr, "order_id": "ord-ar3"})
	if err := f.store.PlaceOrder(context.Background(), order, now+300, now, split.forwardFor("agentdna-base"), payload, KeyState{}); err != nil {
		t.Fatal(err)
	}
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	later := f.br.Now().Add(reaperQuietAfter + orderClaimSpan)
	f.br.Now = func() time.Time { return later }
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	after, _ := f.store.GetOrder(context.Background(), "ord-ar3")
	if after.State != OrderAbandoned {
		t.Fatalf("order = %s", after.State)
	}
	deletes, _ := f.store.DueProviderDeletes(context.Background(), farFuture)
	if len(deletes) != 1 || deletes[0].SandboxID == "" {
		t.Fatalf("deletes = %+v", deletes)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.prov1.deletes.Load() != 1 {
		t.Fatalf("the delete of the dead check's sandbox was not sent: %d", f.prov1.deletes.Load())
	}
}

func (a r7bPanicAccount) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	panic("account panic")
}

func (a r7bPanicAccount) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, entries)
}

func (g *b9Gateway) payloads() []byte {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.deletePayload
}

func TestB10LeftoverOfAnAbandonedOrderIsDeletedOnceAndNotBilled(t *testing.T) {
	f := newUsageFixture(t)
	b10AbandonedOrder(t, f, "ord-l", "acc-1", "pr-1", "key-1")
	item := b10LeftoverItem("sbx-left", "ord-l", "acc-1")
	_, items, code, answers := b10Report(t, f, []map[string]any{item})
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	if answers["sbx-left"].Verdict != "stop" || answers["sbx-left"].Reason != "unknown_order" {
		t.Fatalf("answer = %+v, want stop/unknown_order", answers["sbx-left"])
	}
	if len(items) != 0 {
		t.Fatalf("a leftover was billed: %+v", items)
	}
	rows := b10DeleteRows(t, f)
	if len(rows) != 1 || rows[0].OrderID != "ord-l" || rows[0].SandboxID != "sbx-left" {
		t.Fatalf("the leftover was not queued: %+v", rows)
	}
	_, items, code, answers = b10Report(t, f, []map[string]any{item})
	if code != 200 {
		t.Fatalf("second report: %d", code)
	}
	if len(items) != 0 {
		t.Fatalf("a leftover was billed twice: %+v", items)
	}
	rows = b10DeleteRows(t, f)
	if len(rows) != 1 {
		t.Fatalf("the same leftover was queued twice: %+v", rows)
	}

	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) {
		return http.StatusOK, []byte(`{}`), nil
	}}
	f.br.ProviderGateway = gw
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	var calls []b9Call
	gw.mu.Lock()
	calls = append(calls, gw.calls...)
	gw.mu.Unlock()
	if len(calls) != 1 || calls[0].method != http.MethodDelete || calls[0].path != "/api/sandbox/sbx-left" {
		t.Fatalf("the queued delete was not sent to the provider: %+v", calls)
	}
	rows = b10DeleteRows(t, f)
	if len(rows) != 0 {
		t.Fatalf("the sent delete stayed due: %+v", rows)
	}

	sentPayload := gw.payloads()
	if string(sentPayload) == "" {
		t.Fatal("the delete carried no payload")
	}
	var payload struct {
		AccountID string `json:"account_id"`
	}
	if err := json.Unmarshal(sentPayload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.AccountID != "acc-1" {
		t.Fatalf("the delete payload names %q, want the order's account acc-1", payload.AccountID)
	}
}

func TestB10LeftoverWithNoClaimOnThisBrokerIsNotDeleted(t *testing.T) {
	f := newUsageFixture(t)
	_, _, code, answers := b10Report(t, f, []map[string]any{b10LeftoverItem("sbx-ghost", "ord-ghost", "acc-1")})
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	if answers["sbx-ghost"].Verdict != "stop" {
		t.Fatalf("answer = %+v", answers["sbx-ghost"])
	}
	if rows := b10DeleteRows(t, f); len(rows) != 0 {
		t.Fatalf("an unknown order id queued a delete: %+v", rows)
	}
}

func TestB10LeftoverForAnotherProviderOrAccountIsNotDeleted(t *testing.T) {
	f := newUsageFixture(t)
	b10AbandonedOrder(t, f, "ord-here", "acc-1", "pr-1", "key-1")
	another := &Order{ID: "ord-p2", ProviderAppID: "prov-2", SandboxID: "sbx-p2", AccountID: "acc-9",
		PrincipalID: "pr-9", KeyID: "key-9", CPU: 1, MemGB: 1, DiskGB: 1,
		State: OrderOpen, CreatedAt: f.br.Now().Unix(), UpdatedAt: f.br.Now().Unix()}
	if err := f.store.CreateOrder(context.Background(), another); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetOrderForward(context.Background(), "ord-p2", OrderClosed, f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	_, _, code, _ := b10Report(t, f, []map[string]any{
		b10LeftoverItem("sbx-p2", "ord-p2", "acc-1"),
		b10LeftoverItem("sbx-here", "ord-here", "acc-2"),
	})
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	if rows := b10DeleteRows(t, f); len(rows) != 0 {
		t.Fatalf("another provider's or another account's order queued a delete: %+v", rows)
	}
	raw, err := json.Marshal(map[string]any{
		"window_start": 1800000000 - 120,
		"window_end":   1800000000 - 60,
		"items":        []map[string]any{b10LeftoverItem("sbx-here", "ord-here", "acc-1")},
	})
	if err != nil {
		t.Fatal(err)
	}
	c2, _, _, _, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil {
		t.Fatal(err)
	}
	if c2 != 200 {
		t.Fatalf("report: %d", c2)
	}
	if rows := b10DeleteRows(t, f); len(rows) != 1 {
		t.Fatalf("the order holds no sandbox, so its leftover at this provider and account must queue one delete: %+v", rows)
	}
}

func TestB10AFailingLeftoverDeleteIsRetried(t *testing.T) {
	f := newUsageFixture(t)
	b10AbandonedOrder(t, f, "ord-r", "acc-1", "pr-1", "key-1")
	_, _, code, _ := b10Report(t, f, []map[string]any{b10LeftoverItem("sbx-retry", "ord-r", "acc-1")})
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) {
		return 502, nil, context.DeadlineExceeded
	}}
	f.br.ProviderGateway = gw
	cl := &clockBox{t: f.br.Now()}
	f.br.Now = cl.Now
	for i := 0; i < 2; i++ {
		if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
			t.Fatal(err)
		}
		rows := b10DeleteRows(t, f)
		if len(rows) != 1 {
			t.Fatalf("the failing leftover delete was dropped: %+v", rows)
		}
		if rows[0].Attempts != int64(i+1) {
			t.Fatalf("attempts = %d after %d passes", rows[0].Attempts, i+1)
		}
		if rows[0].NextTryAt <= cl.Now().Unix() {
			t.Fatalf("next try %d is not in the future", rows[0].NextTryAt)
		}
		cl.advance(30 * time.Minute)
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
	br := &Broker{Store: store,
		AppID:           "broker-1",
		ProviderGateway: gw,
		Now:             cl.Now,
		PassDeadline:    2 * time.Second}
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
	if err := store.SetOrderOpen(context.Background(), "ord-lost", "sbx-orders-own", 2, 4, 10, b9Rate100(), time.Now().Unix()); err != nil {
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

func TestDeleteSizeMismatchSendsNothingAndKeepsTheHeldOrder(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	held := openOrder("ord-held", "prov-1", "sbx-held", "acc-1", "pr-held", "key-held")
	if err := f.store.CreateOrder(context.Background(), held); err != nil {
		t.Fatal(err)
	}
	gw := &b9Gateway{}
	d22CreateSizeMismatchWithHeldID(gw, "sbx-held")
	f.br.ProviderGateway = gw
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) { b["provider_app_id"] = "prov-1" }), nil)
	if code != http.StatusConflict || !strings.Contains(string(body), "size_mismatch") {
		t.Fatalf("create: %d %s, want 409 size_mismatch", code, body)
	}
	if got := gw.deletesTo("prov-1"); got != 0 {
		t.Fatalf("the size check sent %d deletes itself, want everything queued and nothing sent", got)
	}
	heldAfter, err := f.store.GetOrder(context.Background(), "ord-held")
	if err != nil {
		t.Fatal(err)
	}
	if heldAfter.State != OrderOpen || heldAfter.SandboxID != "sbx-held" {
		t.Fatalf("the held order was touched: %+v", heldAfter)
	}
	rows, _ := f.store.DueProviderDeletes(context.Background(), farFuture)
	for _, r := range rows {
		if r.SandboxID == "sbx-held" && r.OrderID != "ord-held" {
			t.Fatalf("a delete of another order's sandbox is queued: %+v", r)
		}
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	for _, o := range orders {
		if o.ID == "ord-held" {
			continue
		}
		if o.State != OrderAbandoned {
			t.Fatalf("the create's order is %s, want abandoned", o.State)
		}
	}
}

func b10Report(t *testing.T, f *usageFixture, items []map[string]any) ([]byte, []AccountItem, int, map[string]ItemAnswer) {
	t.Helper()
	body := map[string]any{
		"window_start": 1800000000 - 60,
		"window_end":   1800000000,
		"items":        items,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	code, resp, answers, billed, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil {
		t.Fatalf("handle usage: %v", err)
	}
	return resp, billed, code, answers
}

func b10LeftoverItem(sandbox, order, acc string) map[string]any {
	return map[string]any{"sandbox_id": sandbox, "order_id": order, "account_id": acc,
		"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 45, "present": true, "closed": false}
}

func b10DeleteRows(t *testing.T, f *usageFixture) []ProviderDelete {
	t.Helper()
	rows, err := f.store.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestLeftoverDeletesAreCappedAtThreePerOrder(t *testing.T) {
	f := newUsageFixture(t)
	b10AbandonedOrder(t, f, "ord-dead", "acc-1", "pr-1", "key-1")
	items := []map[string]any{}
	for i := 0; i < 2000; i++ {
		items = append(items, b10LeftoverItem(fmt.Sprintf("sbx-%06d", i), "ord-dead", "acc-1"))
	}
	rec := &d10Alerter{}
	f.br.SetAlerter(rec)
	_, _, code, _ := b10Report(t, f, items)
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	rows := b10DeleteRows(t, f)
	if len(rows) != 3 {
		t.Fatalf("delete rows queued for one order: %d, want 3", len(rows))
	}
	alerts := rec.ofKind(alert.Kind("leftover_delete_cap"))
	if len(alerts) != 1 {
		t.Fatalf("cap alerts: %d, want 1", len(alerts))
	}
}
