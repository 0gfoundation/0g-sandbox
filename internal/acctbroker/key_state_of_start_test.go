package acctbroker

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAKeyThatEndsIsKnownFromItsFirstStart(t *testing.T) {
	f := newKnownOutage(t)
	f.accounts.keys[f.userAddr] = Key{AccountID: "acc-1", PrincipalID: "pr-2", KeyID: "key-new",
		Products: []string{"sandbox"}, ExpiresAt: f.br.Now().Add(2 * time.Hour).Unix()}
	f.accounts.verdicts["acc-1/pr-2/key-new"] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	if code, raw := f.userCall(t, http.MethodPost, "/api/sandbox/sbx-1/start", nil); code != http.StatusOK {
		t.Fatalf("a start by another key of the account: %d %s", code, raw)
	}
	order, err := f.store.GetOrder(context.Background(), "ord-1")
	if err != nil || order.KeyID != "key-new" {
		t.Fatalf("the order is %+v (%v), want it with the key that started it", order, err)
	}
	f.accounts.failFor.Store(1)
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(3 * time.Hour)})
	f.clk.Set(f.br.Now().Add(2*time.Hour + time.Minute))
	status, answer := f.postUsageFor("ord-1", "sbx-1", f.br.Now().Unix()/60*60-60)
	if status != http.StatusOK {
		t.Fatalf("the report at two hours and a minute: %d", status)
	}
	sandboxes, _ := answer["sandboxes"].(map[string]any)
	one, _ := sandboxes["sbx-1"].(map[string]any)
	if one["verdict"] != "stop" || one["reason"] != "key_unusable" {
		t.Fatalf("the answer at two hours and a minute: %v, want stop key_unusable", one)
	}
}

func TestAStartRefusesAKeyThatANewerAnswerSaysMayNotBeUsed(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	ctx := context.Background()
	if err := f.store.CreateOrder(ctx, openOrder("ord-k", "prov-1", "sbx-k", "acc-1", "pr-old", "key-old")); err != nil {
		t.Fatal(err)
	}
	f.br.Store = &l3Store{SQLiteStore: f.store, onStartOrder: func(string) {
		at := f.br.Now().Unix()
		if err := f.store.SetKeyState(ctx, KeyState{KeyID: f.addr, BegunAt: at + 1, WrittenAt: at + 1, Cursor: 1}); err != nil {
			t.Error(err)
		}
	}}
	gw := &l3Gateway{}
	f.br.ProviderGateway = gw
	code, body := f.call(t, http.MethodPost, "/api/sandbox/sbx-k/start", []byte(`{}`), nil)
	if code != http.StatusForbidden || !strings.Contains(string(body), "key_unusable") {
		t.Fatalf("a start whose key a newer answer refuses: %d %s, want 403 key_unusable", code, body)
	}
	if got := gw.matching(http.MethodPost, "/api/sandbox/sbx-k/start"); got != 0 {
		t.Fatalf("the refused start reached the provider %d times", got)
	}
	order, err := f.store.GetOrder(ctx, "ord-k")
	if err != nil || order.KeyID != "key-old" || order.PrincipalID != "pr-old" {
		t.Fatalf("the order is %+v (%v), want it with the key it had", order, err)
	}
}
