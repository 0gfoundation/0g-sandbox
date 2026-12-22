package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

func d22CreateSizeMismatchWithHeldID(gw *b9Gateway, id string) {
	gw.script = func(c b9Call) (int, []byte, error) {
		if c.method == http.MethodPost {
			raw, _ := json.Marshal(map[string]any{"id": id, "cpu": 1, "memory": 1, "disk": 1})
			return 200, raw, nil
		}
		return 200, []byte(`{}`), nil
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

func TestDeleteALeftoverItemNeverTargetsALiveSandbox(t *testing.T) {
	f := newUsageFixture(t)
	b10AbandonedOrder(t, f, "ord-dead", "acc-1", "pr-1", "key-1")
	live := openOrder("ord-live", "prov-1", "sbx-live", "acc-2", "pr-2", "key-2")
	if err := f.store.CreateOrder(context.Background(), live); err != nil {
		t.Fatal(err)
	}
	_, _, code, answers := b10Report(t, f, []map[string]any{b10LeftoverItem("sbx-live", "ord-dead", "acc-1")})
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	if answers["sbx-live"].Verdict != "stop" || answers["sbx-live"].Reason != "unknown_order" {
		t.Fatalf("answer %+v, want stop/unknown_order", answers["sbx-live"])
	}
	if rows := b10DeleteRows(t, f); len(rows) != 0 {
		t.Fatalf("a delete of a live sandbox is queued: %+v", rows)
	}
}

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

func d22DeletesOf(g *b9Gateway, sandbox string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if c.method == http.MethodDelete && strings.Contains(c.path, sandbox) {
			n++
		}
	}
	return n
}
