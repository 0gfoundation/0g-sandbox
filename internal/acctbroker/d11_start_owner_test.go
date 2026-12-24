package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

func d11SecondKey(t *testing.T, f *userFixture, serve bool) (*d11Caller, string) {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := strings.ToLower(crypto.PubkeyToAddress(k.PublicKey).Hex())
	f.accounts.keys[addr] = Key{AccountID: "acc-1", PrincipalID: "pr-1b", KeyID: addr, Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-1/pr-1b/"+addr] = Verdict{Serve: serve,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	return &d11Caller{f: f, key: k, addr: addr}, addr
}

type d11Caller struct {
	f    *userFixture
	key  *ecdsa.PrivateKey
	addr string
}

func (c *d11Caller) do(t *testing.T, method, path string, body []byte) (int, []byte) {
	t.Helper()
	hdr := c.f.signUserReq(t, method, path, body, c.key)
	return c.f.call(t, method, path, body, hdr)
}

func d11Create(t *testing.T, f *userFixture) Order {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = "prov-1"
	}), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range orders {
		if o.SandboxID != "" {
			return o
		}
	}
	t.Fatal("no open order with a sandbox id")
	return Order{}
}

func d11Report(t *testing.T, f *userFixture, order Order, windowStart int64) ([]AccountItem, map[string]ItemAnswer) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": []map[string]any{{
		"sandbox_id": order.SandboxID, "order_id": order.ID, "account_id": order.AccountID,
		"cpu": order.CPU, "mem_gb": order.MemGB, "disk_gb": order.DiskGB,
		"run_secs": 45, "present": true, "closed": false}}})
	code, _, answers, items, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != http.StatusOK {
		t.Fatalf("report at %d: code %d err %v", windowStart, code, err)
	}
	return items, answers
}

func TestD11StartByAnotherUsableKeyOfTheAccountMovesTheOrder(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	order := d11Create(t, f)
	if err := f.store.SetKeyUsable(context.Background(), order.KeyID, false, f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	caller, addr := d11SecondKey(t, f, true)
	code, body := caller.do(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/start", nil)
	if code != http.StatusOK {
		t.Fatalf("start by another key of the account: code %d body %s, want 200", code, body)
	}
	fresh, err := f.store.GetOrder(context.Background(), order.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.PrincipalID != "pr-1b" || fresh.KeyID != addr {
		t.Fatalf("order not moved to the starter: principal %s key %s", fresh.PrincipalID, fresh.KeyID)
	}
	ordered := f.br.Now()
	f.br.Now = func() time.Time { return ordered.Add(time.Minute) }
	items, answers := d11Report(t, f, order, ordered.Unix())
	if len(items) != 3 {
		t.Fatalf("billed %d items, want 3", len(items))
	}
	for _, it := range items {
		if it.PrincipalID != "pr-1b" || it.KeyID != addr {
			t.Fatalf("billed principal %s key %s, want the starter's", it.PrincipalID, it.KeyID)
		}
	}
	if answers[order.SandboxID].Verdict != "continue" {
		t.Fatalf("answer = %+v, want continue", answers[order.SandboxID])
	}
}

func TestD11StartWithStopVerdictRefusedAndMovesNothing(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	order := d11Create(t, f)
	caller, _ := d11SecondKey(t, f, false)
	code, _ := caller.do(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/start", nil)
	if code != http.StatusForbidden {
		t.Fatalf("start with a stop verdict: code %d, want 403", code)
	}
	fresh, err := f.store.GetOrder(context.Background(), order.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.PrincipalID != order.PrincipalID || fresh.KeyID != order.KeyID {
		t.Fatalf("a refused start moved the order: principal %s key %s", fresh.PrincipalID, fresh.KeyID)
	}
}

func TestD11OtherActionsByAnotherKeyMoveNothing(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	order := d11Create(t, f)
	caller, _ := d11SecondKey(t, f, true)
	paths := []struct {
		method string
		path   string
	}{{
		method: http.MethodPost, path: "/api/sandbox/" + order.SandboxID + "/stop",
	}, {
		method: http.MethodPost, path: "/api/sandbox/" + order.SandboxID + "/archive",
	}, {
		method: http.MethodGet, path: "/api/sandbox/" + order.SandboxID,
	}}
	for _, tc := range paths {
		code, _ := caller.do(t, tc.method, tc.path, nil)
		if code < 200 || code >= 300 {
			t.Fatalf("%s %s: code %d", tc.method, tc.path, code)
		}
		fresh, err := f.store.GetOrder(context.Background(), order.ID)
		if err != nil {
			t.Fatal(err)
		}
		if fresh.PrincipalID != order.PrincipalID || fresh.KeyID != order.KeyID {
			t.Fatalf("%s moved the order: principal %s key %s", tc.method, fresh.PrincipalID, fresh.KeyID)
		}
	}
	code, _ := caller.do(t, http.MethodDelete, "/api/sandbox/"+order.SandboxID, nil)
	if code < 200 || code >= 300 {
		t.Fatalf("delete: code %d", code)
	}
	fresh, err := f.store.GetOrder(context.Background(), order.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.PrincipalID != order.PrincipalID || fresh.KeyID != order.KeyID {
		t.Fatalf("delete moved the order: principal %s key %s", fresh.PrincipalID, fresh.KeyID)
	}
}

func TestD11ReportDuringAStartIsChargedOnceToOneOfTheTwo(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	order := d11Create(t, f)
	ordered := f.br.Now()
	f.br.Now = func() time.Time { return ordered.Add(time.Minute) }
	caller, addr := d11SecondKey(t, f, true)
	gate := make(chan struct{})
	f.prov1.actionGate.Store(gate)
	startDone := make(chan struct{})
	go func() {
		defer close(startDone)
		code, _ := caller.do(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/start", nil)
		if code != http.StatusOK {
			t.Errorf("start: code %d", code)
		}
	}()
	for i := 0; i < 5000 && f.prov1.gateWaiting.Load() == 0; i++ {
		time.Sleep(2 * time.Millisecond)
	}
	if f.prov1.gateWaiting.Load() == 0 {
		t.Fatal("the start never reached the provider")
	}
	items, _ := d11Report(t, f, order, f.br.Now().Unix()-60)
	close(gate)
	<-startDone
	after := f.br.Now().Add(120 * time.Second)
	f.br.Now = func() time.Time { return after }
	fresh, err := f.store.GetOrder(context.Background(), order.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.PrincipalID != "pr-1b" || fresh.KeyID != addr {
		t.Fatalf("order not moved to the starter: %s %s", fresh.PrincipalID, fresh.KeyID)
	}
	var principals []string
	for _, it := range items {
		principals = append(principals, it.PrincipalID)
	}
	if len(items) != 3 {
		t.Fatalf("the window was charged %d items, want 3 (one per sku), principals %v", len(items), principals)
	}
	for _, it := range items {
		if it.PrincipalID != items[0].PrincipalID {
			t.Fatalf("the concurrent window was charged to %s, want exactly one principal", it.PrincipalID)
		}
	}
	nextItems, answers := d11Report(t, f, order, after.Unix()-60)
	if len(nextItems) != 3 {
		t.Fatalf("the next window billed %d items, want 3", len(nextItems))
	}
	for _, it := range nextItems {
		if it.PrincipalID != "pr-1b" || it.KeyID != addr {
			t.Fatalf("after the move the report bills %s/%s, want the starter's", it.PrincipalID, it.KeyID)
		}
	}
	if answers[order.SandboxID].Verdict != "continue" {
		t.Fatalf("after the move, answer = %+v", answers[order.SandboxID])
	}
}
