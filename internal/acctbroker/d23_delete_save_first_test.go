package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type d23FailClose struct{ Store }

func (d23FailClose) CloseOrderWithDelete(ctx context.Context, orderID, providerAppID, sandboxID string, payload []byte, now int64) (int64, int64, error) {
	return 0, 0, errors.New("disk full")
}

func d23OpenOrder(t *testing.T, s Store, id string) *Order {
	t.Helper()
	o, err := s.GetOrder(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func d23DeleteRows(t *testing.T, s Store) []ProviderDelete {
	t.Helper()
	rows, err := s.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	return rows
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
