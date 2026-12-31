package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
)

func TestAKeyCannotStartAnAppOrderedSandbox(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create", "start")
	sbx := g4GranteeCreate(t, f, appKey)
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
	if err != nil || len(orders) != 1 {
		t.Fatal(orders, err)
	}
	order := orders[0]
	before, err := f.store.GetOrder(context.Background(), order.ID)
	if err != nil {
		t.Fatal(err)
	}
	start := "/api/sandbox/" + sbx + "/start"
	other, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := strings.ToLower(crypto.PubkeyToAddress(other.PublicKey).Hex())
	f.accounts.keys[addr] = Key{AccountID: "acc-1", PrincipalID: "pr-2", KeyID: addr, Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-1/pr-2/"+addr] = Verdict{Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	verdictsBefore := f.accounts.verdictCalls.Load()
	for _, keyCase := range []struct {
		name string
		key  *ecdsa.PrivateKey
	}{{name: "the key that pays", key: f.key}, {name: "another key of the account", key: other}} {
		code, body := g2Call(t, f, http.MethodPost, start, nil, g2Sign(t, f, http.MethodPost, start, nil, keyCase.key, "", nil))
		if code != http.StatusConflict {
			t.Fatalf("%s start: %d %s", keyCase.name, code, body)
		}
		var resp map[string]any
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatal(err)
		}
		if resp["error"] != "ordered_by_app" {
			t.Fatalf("%s start answer = %s", keyCase.name, body)
		}
		after, err := f.store.GetOrder(context.Background(), order.ID)
		if err != nil {
			t.Fatal(err)
		}
		if after.StartedAt != before.StartedAt || after.KeyID != before.KeyID || after.PrincipalID != before.PrincipalID {
			t.Fatalf("%s start changed the order: %+v -> %+v", keyCase.name, before, after)
		}
	}
	if f.prov1.starts.Load() != 0 {
		t.Fatalf("the provider was asked to start %d times", f.prov1.starts.Load())
	}
	if got := f.accounts.verdictCalls.Load(); got != verdictsBefore {
		t.Fatalf("the start asked the account service %d more times", got-verdictsBefore)
	}
	code, body := g2Call(t, f, http.MethodPost, start, nil, g2Sign(t, f, http.MethodPost, start, nil, appKey, "", nil))
	if code != http.StatusOK {
		t.Fatalf("the app's own start: %d %s", code, body)
	}
	stop := "/api/sandbox/" + sbx + "/stop"
	if code, body := g2Call(t, f, http.MethodPost, stop, nil, g2Sign(t, f, http.MethodPost, stop, nil, f.key, "", nil)); code != http.StatusOK {
		t.Fatalf("a key of the account can still stop: %d %s", code, body)
	}
	if code, body := g2Call(t, f, http.MethodGet, "/api/sandbox/"+sbx, nil, g2Sign(t, f, http.MethodGet, "/api/sandbox/"+sbx, nil, f.key, "", nil)); code != http.StatusOK {
		t.Fatalf("a key of the account can still read: %d %s", code, body)
	}
}
