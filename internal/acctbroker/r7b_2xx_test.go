package acctbroker

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestR7bCreateTakesA201AnswerAsCreated(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.oneShotStatus = http.StatusCreated
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("create against a 201 answer: code %d body %v", code, parsed)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderOpen || orders[0].SandboxID == "" {
		t.Fatalf("orders after a 201 create = %+v", orders)
	}
}

func TestR7bCreateTakesA202AnswerAsCreated(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.oneShotStatus = http.StatusAccepted
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("create against a 202 answer: code %d body %v", code, parsed)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderOpen || orders[0].SandboxID == "" {
		t.Fatalf("orders after a 202 create = %+v", orders)
	}
}

func TestR7bCreateWithoutIdOnA2xxStaysPlacingForTheReaper(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.oneShotStatus = http.StatusNoContent
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusBadGateway {
		t.Fatalf("create against a 204 answer: code %d, want 502", code)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderPlacing {
		t.Fatalf("orders after a 204 create = %+v, want placing", orders)
	}
	c := &clockBox{t: f.br.Now()}
	f.br.Now = c.Now
	c.advance(200 * time.Second)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	orders, _ = f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderAbandoned {
		t.Fatalf("orders after the reaper = %+v, want abandoned", orders)
	}
	if f.prov1.creates.Load() != 2 {
		t.Fatalf("the reaper did not repeat the create: %d creates", f.prov1.creates.Load())
	}
	rows, err := f.store.DueProviderDeletes(context.Background(), f.br.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SandboxID == "" {
		t.Fatalf("queued deletes = %+v", rows)
	}
}
