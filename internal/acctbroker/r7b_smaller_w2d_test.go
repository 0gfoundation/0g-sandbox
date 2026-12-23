package acctbroker

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestR7bCreateAcceptsMaxHourlyMicros(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["max_hourly_micros"] = 1_000_000_000_000
	}), nil)
	if code != http.StatusOK {
		t.Fatalf("create with max_hourly_micros: code %d body %s", code, resp)
	}
}

func TestR7bCreateRefusesANameContainingADot(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	before := f.prov1.creates.Load() + f.prov2.creates.Load()
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "name": "agent.7"})
	if code != http.StatusBadRequest {
		t.Fatalf("create with a dotted name: code %d body %v, want 400", code, parsed)
	}
	if f.prov1.creates.Load()+f.prov2.creates.Load() != before {
		t.Fatal("a dotted name reached a provider")
	}
	orders, _ := f.store.ListOrdersByAccount(t.Context(), "acc-1")
	if len(orders) != 0 {
		t.Fatalf("a dotted name created an order that the provider then refused: %+v", orders)
	}
}

func TestR7bActionAnswersOverlayTheOrderValues(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatal("no sandbox to act on")
	}
	orders, _ := f.store.ListOrdersByAccount(t.Context(), "acc-1")
	sbx := orders[0].SandboxID
	check := func(method, path string) map[string]any {
		t.Helper()
		c, body := f.call(t, method, path, nil, nil)
		if c != http.StatusOK {
			t.Fatalf("%s %s: code %d body %s", method, path, c, body)
		}
		var got map[string]any
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if got["id"] != sbx || got["cpu"] != float64(2) || got["memory"] != float64(4) || got["disk"] != float64(10) {
			t.Fatalf("%s %s: answer = %v, want the order's id and size", method, path, got)
		}
		return got
	}
	check(http.MethodGet, "/api/sandbox/"+sbx)
	check(http.MethodPost, "/api/sandbox/"+sbx+"/start")
	check(http.MethodPost, "/api/sandbox/"+sbx+"/stop")
}
