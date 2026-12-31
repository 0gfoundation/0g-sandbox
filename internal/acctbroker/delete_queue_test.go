package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"net/http"
	"path/filepath"
	"sync/atomic"
)

func TestDeleteAQueuedRowIsFinishedWhenAnotherOpenOrderHoldsTheSandbox(t *testing.T) {
	f := newUsageFixture(t)
	b10AbandonedOrder(t, f, "ord-dead", "acc-1", "pr-1", "key-1")
	if _, err := f.store.db.Exec(`INSERT INTO provider_deletes
		(order_id,provider_app_id,sandbox_id,payload,attempts,created_at,next_try_at)
		VALUES ('ord-dead','prov-1','sbx-live',?,0,1800000000,1800000000)`, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	live := openOrder("ord-live", "prov-1", "sbx-live", "acc-2", "pr-2", "key-2")
	if err := f.store.CreateOrder(context.Background(), live); err != nil {
		t.Fatal(err)
	}
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) { return 200, []byte(`{}`), nil }}
	f.br.ProviderGateway = gw
	rec := &d10Alerter{}
	f.br.SetAlerter(rec)
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := gw.deletesTo("prov-1"); got != 0 {
		t.Fatalf("the queued row was sent despite an open order holding the sandbox: %d calls", got)
	}
	held, err := f.store.GetOrder(context.Background(), "ord-live")
	if err != nil {
		t.Fatal(err)
	}
	if held.State != OrderOpen || held.SandboxID != "sbx-live" {
		t.Fatalf("the live order was touched: %+v", held)
	}
	rows, _ := f.store.DueProviderDeletes(context.Background(), farFuture)
	if len(rows) != 0 {
		t.Fatalf("the row of a sandbox an open order holds is still due: %+v", rows)
	}
	alerts := rec.ofKind(alert.Kind("queued_delete_hits_open_order"))
	if len(alerts) != 1 {
		t.Fatalf("alerts naming both orders: %d, want 1", len(alerts))
	}
	if alerts[0].Details["order"] != "ord-dead" || alerts[0].Details["open_order"] != "ord-live" {
		t.Fatalf("alert details = %v, want both orders named", alerts[0].Details)
	}
}

func TestDeleteAQueuedRowCannotHitASandboxAnotherOrderOpensLater(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	clock := &clockBox{t: f.br.Now()}
	f.br.Now = clock.Now
	size := `"cpu":1,"memory":1,"disk":1`
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) {
		if c.method == http.MethodPost {
			return 200, []byte(`{"id":"sbx-x",` + size + `}`), nil
		}
		return 503, []byte(`{}`), nil
	}}
	f.br.ProviderGateway = gw
	mk := func() (int, []byte) {
		return f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) { b["provider_app_id"] = "prov-1" }), nil)
	}
	if code, body := mk(); code != http.StatusConflict {
		t.Fatalf("first create: %d %s, want 409 size_mismatch", code, body)
	}
	size = `"cpu":2,"memory":4,"disk":10`
	code, body := mk()
	if code != http.StatusBadGateway || !strings.Contains(string(body), "create_failed") {
		t.Fatalf("second create with a used id: %d %s, want 502 create_failed", code, body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	for _, o := range orders {
		if o.State == OrderOpen {
			t.Fatalf("an order opened a sandbox id from an abandoned order: %+v", o)
		}
	}
	gw.script = func(c b9Call) (int, []byte, error) {
		if c.method == http.MethodPost {
			return 200, []byte(`{"id":"sbx-y","cpu":2,"memory":4,"disk":10}`), nil
		}
		return 200, []byte(`{}`), nil
	}
	clock.advance(2 * time.Minute)
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := d22DeletesOf(gw, "sbx-x"); got == 0 {
		t.Fatal("the queued delete of the first create's sandbox was never sent")
	}
}

func TestDeleteStoreFailureAnswers500AndNothingIsSent(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-1", "prov-1", "sbx-1", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) { return 200, []byte(`{}`), nil }}
	f.br.ProviderGateway = gw
	f.br.Store = d23FailClose{f.store}
	code, body := f.call(t, http.MethodDelete, "/api/sandbox/sbx-1", nil, nil)
	if code != http.StatusInternalServerError || !strings.Contains(string(body), "internal_error") {
		t.Fatalf("delete: %d %s, want 500 internal_error", code, body)
	}
	if got := gw.callCount(); got != 0 {
		t.Fatalf("the provider was called %d times although nothing was saved", got)
	}
	f.br.Store = f.store
	if o := d23OpenOrder(t, f.store, "ord-1"); o.State != OrderOpen {
		t.Fatalf("order after the failed delete: %s, want open", o.State)
	}
	if rows := d23DeleteRows(t, f.store); len(rows) != 0 {
		t.Fatalf("rows after the failed delete: %+v", rows)
	}
}

func TestDeleteIsSentAtOnceAndTheRowIsItsReceipt(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-1", "prov-1", "sbx-1", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) {
		if c.method == http.MethodDelete {
			return 200, []byte(`{"id":"sbx-1","state":"deleted"}`), nil
		}
		return 200, []byte(`{}`), nil
	}}
	f.br.ProviderGateway = gw
	code, body := f.call(t, http.MethodDelete, "/api/sandbox/sbx-1", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("delete: %d %s, want 200 with the provider's body", code, body)
	}
	if !strings.Contains(string(body), "deleted") {
		t.Fatalf("body = %s, want the provider's body", body)
	}
	var doneRows int
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM provider_deletes WHERE done=1`).Scan(&doneRows); err != nil {
		t.Fatal(err)
	}
	if doneRows != 1 {
		t.Fatalf("the confirmed delete left %d finished rows, want 1", doneRows)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := gw.deletesTo("prov-1"); got != 1 {
		t.Fatalf("the queue sent the row again: %d deletes", got)
	}
}

func TestDeleteTwoAtOnceMakeOneCall(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-1", "prov-1", "sbx-1", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	asked := make(chan struct{})
	release := make(chan struct{})
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) {
		if c.method == http.MethodDelete {
			once.Do(func() { close(asked) })
			<-release
			return 200, []byte(`{"id":"sbx-1"}`), nil
		}
		return 200, []byte(`{}`), nil
	}}
	f.br.ProviderGateway = gw
	first := make(chan int, 1)
	go func() {
		code, _ := f.call(t, http.MethodDelete, "/api/sandbox/sbx-1", nil, nil)
		first <- code
	}()
	<-asked
	second := make(chan int, 1)
	go func() {
		code, _ := f.call(t, http.MethodDelete, "/api/sandbox/sbx-1", nil, nil)
		second <- code
	}()
	select {
	case code := <-second:
		if code != http.StatusAccepted {
			t.Fatalf("the twin delete answered %d, want 202 deleting", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the twin delete never returned")
	}
	close(release)
	if code := <-first; code != http.StatusOK {
		t.Fatalf("the user's delete was answered %d, want 200", code)
	}
	if got := gw.deletesTo("prov-1"); got != 1 {
		t.Fatalf("two deletes at once made %d provider calls, want 1", got)
	}
}

func TestDeleteASecondDeleteAnswersDeletingUntilConfirmed(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-1", "prov-1", "sbx-1", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) {
		if c.method == http.MethodDelete {
			return 503, []byte(`{}`), nil
		}
		return 200, []byte(`{}`), nil
	}}
	f.br.ProviderGateway = gw
	if code, body := f.call(t, http.MethodDelete, "/api/sandbox/sbx-1", nil, nil); code != http.StatusAccepted {
		t.Fatalf("first delete: %d %s, want 202", code, body)
	}
	code, body := f.call(t, http.MethodDelete, "/api/sandbox/sbx-1", nil, nil)
	if code != http.StatusAccepted || !strings.Contains(string(body), `"deleting"`) {
		t.Fatalf("second delete while queued: %d %s, want 202 deleting", code, body)
	}
	gw.script = func(c b9Call) (int, []byte, error) {
		if c.method == http.MethodDelete {
			return 200, []byte(`{}`), nil
		}
		return 200, []byte(`{}`), nil
	}
	clock := &clockBox{t: f.br.Now()}
	f.br.Now = clock.Now
	clock.advance(2 * time.Minute)
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, _ := f.call(t, http.MethodDelete, "/api/sandbox/sbx-1", nil, nil); code != http.StatusNotFound {
		t.Fatalf("third delete after the delete was confirmed: %d, want 404", code)
	}
}

func TestDeleteTheQueuePassDoesNotResendARowUnderWay(t *testing.T) {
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
			return 200, []byte(`{}`), nil
		}
		return 200, []byte(`{}`), nil
	}}
	f.br.ProviderGateway = gw
	done := make(chan int, 1)
	go func() {
		code, _ := f.call(t, http.MethodDelete, "/api/sandbox/sbx-1", nil, nil)
		done <- code
	}()
	<-asked
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(release)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("the user's delete was answered %d, want 200", code)
	}
	if got := gw.deletesTo("prov-1"); got != 1 {
		t.Fatalf("the queue pass sent the row under way: %d deletes", got)
	}
}

func (d23FailClose) CloseOrderWithDelete(ctx context.Context, orderID, providerAppID, sandboxID string, payload []byte, now int64) (int64, int64, error) {
	return 0, 0, errors.New("disk full")
}

func TestDeleteAWriteWithoutACallIsSentByTheNextPass(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-1", "prov-1", "sbx-1", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) { return 200, []byte(`{}`), nil }}
	f.br.ProviderGateway = gw
	if _, _, err := f.store.CloseOrderWithDelete(context.Background(), "ord-1", "prov-1", "sbx-1", []byte(`{}`), f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if got := gw.deletesTo("prov-1"); got != 0 {
		t.Fatalf("nothing but a write happened, yet %d calls went out", got)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := gw.deletesTo("prov-1"); got != 1 {
		t.Fatalf("the next pass did not send the saved delete: %d calls", got)
	}
}

func TestDeleteOneHangingProviderStarvesNoOtherProvider(t *testing.T) {
	f := newUserFixture(t)
	now := d24Providers(t, f, 200)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if err := f.store.EnqueueProviderDelete(ctx, fmt.Sprintf("ord-h-%d", i), "prov-000", fmt.Sprintf("sbx-h-%d", i), []byte(`{}`), now.Unix()-100); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i < 200; i++ {
		prov := fmt.Sprintf("prov-%03d", i)
		if err := f.store.EnqueueProviderDelete(ctx, "ord-"+prov, prov, "sbx-"+prov, []byte(`{}`), now.Unix()-10); err != nil {
			t.Fatal(err)
		}
	}
	var served atomic.Int64
	release := make(chan struct{})
	var hangCount atomic.Int64
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) {
		if c.listing.AppID == "prov-000" {
			hangCount.Add(1)
			<-release
			return 0, nil, fmt.Errorf("timeout")
		}
		served.Add(1)
		return 200, []byte(`{}`), nil
	}}
	f.br.ProviderGateway = gw
	f.br.PassDeadline = 10 * time.Second
	passDone := make(chan error, 1)
	start := time.Now()
	go func() { passDone <- f.br.ProcessProviderDeletes(ctx) }()
	deadline := time.After(5 * time.Second)
	for {
		if got := served.Load(); got == 199 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("only %d of 199 other providers' deletes were sent within 5s (hanging rows: %d)", served.Load(), hangCount.Load())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if d := time.Since(start); d >= 5*time.Second {
		t.Fatalf("the other providers' deletes took %s", d)
	}
	close(release)
	<-passDone
}

func TestDeleteARowsWrittenByThePreviousVersionStillMigrateAndWork(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "old.db")
	old, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Migrate(); err != nil {
		t.Fatal(err)
	}
	now := int64(1800000000 - 60)
	if err := old.UpsertListing(context.Background(), &Listing{AppID: "prov-1",
		URL:           "https://prov-1.example",
		Owner:         "0x1234567890123456789012345678901234567890",
		State:         ListingListed,
		Rate:          appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000},
		BrokerAppID:   "broker-1",
		FirstListedAt: now - 3600,
		CreatedAt:     now,
		UpdatedAt:     now}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO orders (id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at,closed_at,stop_count)
		VALUES ('ord-live','prov-1','sbx-live','acc-1','pr-1','key-1',2,4,10,0,0,0,'open',1799992800,1799992800,1799992800,0,0)`,
		`INSERT INTO orders (id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at,closed_at,stop_count)
		VALUES ('ord-dead','prov-1','','acc-1','pr-1','key-1',2,4,10,0,0,0,'abandoned',1799992800,1799992800,0,1799992800,0)`,
		`INSERT INTO provider_deletes (order_id,provider_app_id,sandbox_id,payload,attempts,created_at,next_try_at,done,alerted)
		VALUES ('ord-dead','prov-1','sbx-live',X'7B7D',0,1799999200,1799999200,0,0)`,
	} {
		if _, err := old.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	fresh, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fresh.Close() })
	if err := fresh.Migrate(); err != nil {
		t.Fatalf("a database written by the previous version does not open and migrate: %v", err)
	}
	br := &Broker{Store: fresh,
		AppID:      "broker-1",
		MaxItemAge: 3600,
		Now:        func() time.Time { return time.Unix(1800000000, 0) }}
	rec := &d10Alerter{}
	br.SetAlerter(rec)
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) { return 200, []byte(`{}`), nil }}
	br.ProviderGateway = gw
	if err := br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := gw.deletesTo("prov-1"); got != 0 {
		t.Fatalf("a row queued by the previous version deleted a live sandbox: %d calls", got)
	}
	live, err := fresh.GetOrder(context.Background(), "ord-live")
	if err != nil {
		t.Fatal(err)
	}
	if live.State != OrderOpen || live.SandboxID != "sbx-live" {
		t.Fatalf("the live order was touched: %+v", live)
	}
	var done int
	if err := fresh.db.QueryRow(`SELECT COUNT(*) FROM provider_deletes WHERE done=1`).Scan(&done); err != nil {
		t.Fatal(err)
	}
	if done != 1 {
		t.Fatalf("the old row was not finished: %d", done)
	}
	if alerts := len(rec.ofKind(alert.Kind("queued_delete_hits_open_order"))); alerts != 1 {
		t.Fatalf("alerts naming both orders: %d, want 1", alerts)
	}
}

func TestK6HangingProviderDoesNotStallTheReaperPass(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	cl := &clockBox{t: time.Unix(1800000000, 0)}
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
		sentAt := now - 400
		if spec[0] == "ord-h2" {
			sentAt = now - 360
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

func TestR4DoneDeleteIsNeverSentAgain(t *testing.T) {
	f, cl := r4P2Fixture(t)
	if err := f.br.Store.EnqueueProviderDelete(context.Background(), "ord-r4a", "prov-1", "sbx-r4a", []byte(`{}`), cl.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.prov1.deletes.Load(); got != 1 {
		t.Fatalf("delete sent %d times, want 1", got)
	}
	for i := 0; i < 3; i++ {
		cl.advance(90 * time.Second)
		if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.prov1.deletes.Load(); got != 1 {
		t.Fatalf("a finished delete was sent again: %d sends, want 1", got)
	}
}

func TestR4EnqueueDeleteNoOpOnceARowExists(t *testing.T) {
	f, cl := r4P2Fixture(t)
	now := cl.Now().Unix()
	if err := f.br.Store.EnqueueProviderDelete(context.Background(), "ord-r4b", "prov-1", "sbx-r4b", []byte(`{}`), now); err != nil {
		t.Fatal(err)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.Store.EnqueueProviderDelete(context.Background(), "ord-r4b", "prov-1", "sbx-r4b", []byte(`{}`), now+60); err != nil {
		t.Fatal(err)
	}
	var rows int64
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM provider_deletes`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("provider_deletes rows = %d for one order, want 1", rows)
	}
}

func TestR4HangingDeleteDoesNotHoldThePassOrOtherLoops(t *testing.T) {
	f, cl := r4P2Fixture(t)
	f.br.PassDeadline = 300 * time.Millisecond
	gate := &r4BlockingGateway{release: make(chan struct{})}
	f.br.ProviderGateway = gate
	defer close(gate.release)
	if err := f.br.Store.EnqueueProviderDelete(context.Background(), "ord-r4c", "prov-1", "sbx-r4c", []byte(`{}`), cl.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- f.br.ProcessProviderDeletes(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("a hanging provider delete held the delete pass past its deadline")
	}
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		_ = f.br.PollFeed(context.Background())
	}()
	select {
	case <-pollDone:
	case <-time.After(3 * time.Second):
		t.Fatal("a hanging provider delete delayed a feed poll")
	}
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		_ = f.br.DrainOutbox(context.Background(), 100)
	}()
	select {
	case <-drainDone:
	case <-time.After(3 * time.Second):
		t.Fatal("a hanging provider delete delayed an outbox drain")
	}
}

func TestR4ReaperAbandonsBeforeItQueuesTheDelete(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	cl := &clockBox{t: f.br.Now()}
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
