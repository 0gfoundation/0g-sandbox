package acctbroker

import (
	"context"
	"strings"
	"testing"
	"time"

	"encoding/json"
	"github.com/ethereum/go-ethereum/crypto"
	"net/http"
)

func TestGMatrixAnOrderTheReaperSettlesStillBelongsToTheApp(t *testing.T) {
	f, appKey, appAddr := g3GranteeFixture(t, "create")
	_ = appAddr
	now := f.br.Now().Unix()
	appSigner := strings.ToLower(crypto.PubkeyToAddress(appKey.PublicKey).Hex())
	order := &Order{ID: "ord-reap", ProviderAppID: "prov-1", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr,
		CPU: 2, MemGB: 4, DiskGB: 10, Rate: f.prov1.rate, State: OrderPlacing,
		CreatedAt: now - 1200, UpdatedAt: now - 1200, OrderedBy: appSigner, OrderedByApp: "attestor", ForKey: f.addr}
	heldUntil := now + 120
	forward := []byte(`{"snapshot":"agentdna-base","name":"agent-1"}`)
	payload, _ := json.Marshal(map[string]any{"account_id": "acc-1", "principal_id": "pr-1", "key_id": f.addr, "order_id": "ord-reap", "rate": f.prov1.rate})
	if err := f.store.PlaceOrder(context.Background(), order, heldUntil, now-1200, forward, payload, KeyState{}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetOrderOpen(context.Background(), "ord-reap", "sbx-reaped", 2, 4, 10, f.prov1.rate, f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	listPath := "/api/sandbox?on_behalf_of=" + f.addr
	hdrList := g2Sign(t, f, http.MethodGet, listPath, nil, appKey, "", nil)
	code, resp := g2Call(t, f, http.MethodGet, listPath, nil, hdrList)
	if code != http.StatusOK || !strings.Contains(string(resp), "sbx-reaped") || !strings.Contains(string(resp), "ordered_by") {
		t.Fatalf("the grantee does not see what was settled for it: %d %s", code, resp)
	}
	hdrDel := g2Sign(t, f, http.MethodDelete, "/api/sandbox/sbx-reaped", nil, appKey, "", nil)
	code2, resp2 := g2Call(t, f, http.MethodDelete, "/api/sandbox/sbx-reaped", nil, hdrDel)
	if code2 != http.StatusOK && code2 != http.StatusAccepted {
		t.Fatalf("the grantee cannot delete what it ordered: %d %s", code2, resp2)
	}
}

func (g *k5Gateway) deleteCount() int64 { return g.deletes.Load() }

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

func TestK6MismatchDeleteIsRetriedUntilItLands(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	cl := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = cl.Now
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.answerCpuDelta = 1
	f.prov1.failMode = "delete_503"
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = "prov-1"
	}), nil)
	if code != http.StatusConflict {
		t.Fatalf("size mismatch: %d %s", code, body)
	}
	rows := k6DeleteRows(t, f.br)
	if len(rows) != 1 || rows[0].SandboxID == "" {
		t.Fatalf("the mismatch delete was not queued: %+v", rows)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.prov1.failMode = ""
	cl.advance(90 * time.Second)
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.prov1.deletes.Load(); got < 2 {
		t.Fatalf("mismatch delete not retried: %d attempts", got)
	}
	if rows := k6DeleteRows(t, f.br); len(rows) != 0 {
		t.Fatalf("a finished delete stayed due: %+v", rows)
	}
	var doneFlag int64
	if err := f.store.db.QueryRow(`SELECT done FROM provider_deletes`).Scan(&doneFlag); err != nil {
		t.Fatal(err)
	}
	if doneFlag != 1 {
		t.Fatalf("the finished delete row is not done=1")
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

func TestR7bEnvIsGoneFromTheDatabaseAfterReaperSettlement(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.oneShotStatus = http.StatusNoContent
	code, _ := r7bCreateWithEnvMarker(t, f, nil)
	if code != http.StatusBadGateway {
		t.Fatalf("create: code %d, want 502", code)
	}
	c := &clockBox{t: f.br.Now()}
	f.br.Now = c.Now
	c.advance(200 * time.Second)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderAbandoned {
		t.Fatalf("orders after the reaper = %+v", orders)
	}
	r7bAssertNoEnvMarker(t, f, "reaper settlement")
}

func TestR7bAFailingForwardDeleteFailsTheTransition(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, _ := r7bCreateWithEnvMarker(t, f, func(b map[string]any) { delete(b, "env") })
	if code != http.StatusOK {
		t.Fatalf("create: code %d", code)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err := f.store.CreateOrder(context.Background(), &Order{ID: "ord-placing-2", ProviderAppID: "prov-1",
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: orders[0].KeyID,
		CPU: 2, MemGB: 4, DiskGB: 10, State: OrderPlacing, CreatedAt: f.br.Now().Unix(), UpdatedAt: f.br.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SavePlacingForward(context.Background(), "ord-placing-2", "prov-1",
		[]byte(`{"snapshot":"agentdna-base"}`), []byte(`{}`), f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.ExecContext(context.Background(), `DROP TABLE placing_forwards`); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetOrderOpen(context.Background(), "ord-placing-2", "sbx-x", 2, 4, 10, orders[0].Rate, f.br.Now().Unix()); err == nil {
		t.Fatal("SetOrderOpen succeeded although the placing-forward delete failed")
	}
	fresh, err := f.store.GetOrder(context.Background(), "ord-placing-2")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.State == OrderOpen {
		t.Fatal("the order opened although the transaction failed")
	}
}

func TestR7bAPanicInADeleteWorkerChildDoesNotKillTheProcess(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = r7bPanicGateway{}
	f.br.Now = func() time.Time { return time.Now() }
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-pan", "prov-1", "sbx-pan", "acc-1", "pr-1", "k-pan")); err != nil {
		t.Fatal(err)
	}
	if err := f.store.EnqueueProviderDelete(context.Background(), "ord-pan", "prov-1", "sbx-pan", []byte(`{}`), time.Now().Add(-time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatalf("a child panic escaped the delete pass: %v", err)
	}
}

func TestDeleteIsSavedBeforeItIsSentAndNothingIsBilledAfterIt(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-1", "prov-1", "sbx-1", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	asked := make(chan struct{})
	release := make(chan struct{})
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) {
		if c.method == http.MethodDelete {
			close(asked)
			<-release
			return 503, []byte(`{}`), nil
		}
		return 200, []byte(`{}`), nil
	}}
	f.br.ProviderGateway = gw
	clock := &clockBox{t: f.br.Now()}
	f.br.Now = clock.Now
	done := make(chan int, 1)
	go func() {
		code, _ := f.call(t, http.MethodDelete, "/api/sandbox/sbx-1", nil, nil)
		done <- code
	}()
	<-asked
	if o := d23OpenOrder(t, f.store, "ord-1"); o.State != OrderClosed {
		t.Fatalf("while the provider hangs the order is %s, want closed at once", o.State)
	}
	if rows := d23DeleteRows(t, f.store); len(rows) != 1 {
		t.Fatalf("while the provider hangs the delete is not queued: %+v", rows)
	}
	clock.advance(4 * time.Minute)
	raw, _ := json.Marshal(map[string]any{
		"window_start": 1800000180, "window_end": 1800000240,
		"items": []map[string]any{{
			"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1",
			"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false,
		}},
	})
	code, _, answers, billed, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil {
		t.Fatal(err)
	}
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	if answers["sbx-1"].Verdict != "stop" || answers["sbx-1"].Reason != "order_closed" {
		t.Fatalf("a closed order's sandbox is answered %+v, want stop/order_closed", answers["sbx-1"])
	}
	if len(billed) != 0 {
		t.Fatalf("the sandbox is billed after its delete was saved: %+v", billed)
	}
	close(release)
	if code := <-done; code != http.StatusAccepted {
		t.Fatalf("the delete was answered %d, want 202 deleting", code)
	}
}

func TestStopAndDeleteGoOnInEachState(t *testing.T) {
	for _, state := range []ListingState{ListingPending, ListingSuspended, ListingStopped} {
		t.Run(string(state), func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			gw := &b9Gateway{}
			f.br.ProviderGateway = gw
			e5SeedProvider(t, f, "prov-1", f.srv1.URL, ListingListed)
			code, body := f.createSandboxAt(t, "prov-1")
			if code != http.StatusOK {
				t.Fatalf("create before the state change: %d %s", code, body)
			}
			e5SeedProvider(t, f, "prov-1", f.srv1.URL, state)
			orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
			if len(orders) != 1 {
				t.Fatalf("%d open orders", len(orders))
			}
			sbx := orders[0].SandboxID
			stopCode, stopBody := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil)
			if stopCode != http.StatusOK {
				t.Fatalf("stop with the provider %s: %d %s", state, stopCode, stopBody)
			}
			startCode, _ := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, nil)
			if startCode != http.StatusOK {
				t.Fatalf("start again with the provider %s: %d", state, startCode)
			}
			delCode, delBody := f.call(t, http.MethodDelete, "/api/sandbox/"+sbx, nil, nil)
			if delCode != http.StatusOK && delCode != http.StatusAccepted {
				t.Fatalf("delete with the provider %s: %d %s", state, delCode, delBody)
			}
		})
	}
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
