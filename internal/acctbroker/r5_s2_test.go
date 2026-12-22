package acctbroker

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
)

func TestR5StartRunsOnTheStarterKeysWithTheOrdersKeyStopped(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	sbx := orders[0].SandboxID
	keyB, _ := crypto.GenerateKey()
	addrB := strings.ToLower(crypto.PubkeyToAddress(keyB.PublicKey).Hex())
	f.accounts.keys[addrB] = Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: addrB, Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-1/pr-1/"+addrB] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: false, Reason: "over_budget", Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	hdrB := f.signUserReq(f.t, http.MethodPost, "/api/sandbox/"+sbx+"/start", []byte{}, keyB)
	code, body = f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", []byte{}, hdrB)
	if code != http.StatusOK {
		t.Fatalf("a serving key of the account could not start a sandbox whose order key is stopped: %d %s", code, body)
	}
	for _, o := range orders {
		if o.SandboxID == sbx {
			fresh, err := f.store.GetOrder(context.Background(), o.ID)
			if err != nil {
				t.Fatal(err)
			}
			if fresh.KeyID != addrB {
				t.Fatalf("the order still charges the stopped key %s, want the starter's %s", fresh.KeyID, addrB)
			}
		}
	}
	var serve int64
	if err := f.store.db.QueryRow(`SELECT serve FROM triple_verdicts WHERE account_id='acc-1' AND principal_id='pr-1' AND key_id=?`, addrB).Scan(&serve); err != nil {
		t.Fatalf("the starter's verdict was not stored at start: %v", err)
	}
	if serve != 1 {
		t.Fatalf("the start cached a stopped verdict for the serving starter: serve=%d", serve)
	}
	f.accounts.verdicts["acc-1/pr-1/"+addrB] = Verdict{Serve: false, Reason: "over_budget", Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	code, _ = f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", []byte{}, f.signUserReq(f.t, http.MethodPost, "/api/sandbox/"+sbx+"/start", []byte{}, keyB))
	if code != http.StatusForbidden {
		t.Fatalf("a stopped starter is refused although the order's old key serves: %d", code)
	}
}
