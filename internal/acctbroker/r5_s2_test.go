package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
)

func TestR5StartIsRefusedWithTheOrdersKeyVerdict(t *testing.T) {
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
	if code != http.StatusForbidden {
		t.Fatalf("a serving key started a sandbox whose order key is stopped: %d %s", code, body)
	}
	var resp map[string]any
	json.Unmarshal(body, &resp)
	if resp["reason"] != "over_budget" {
		t.Fatalf("refused with the wrong reason: %s", body)
	}
	var serve int64
	if err := f.store.db.QueryRow(`SELECT serve FROM triple_verdicts WHERE account_id='acc-1' AND principal_id='pr-1' AND key_id=?`, f.addr).Scan(&serve); err != nil {
		t.Fatalf("the order key's verdict was not stored at start: %v", err)
	}
	if serve != 0 {
		t.Fatalf("the start cached a serving verdict for the stopped order key: serve=%d", serve)
	}
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	code, body = f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", []byte{}, f.signUserReq(f.t, http.MethodPost, "/api/sandbox/"+sbx+"/start", []byte{}, keyB))
	if code != http.StatusOK {
		t.Fatalf("a start after the order key serves again: %d %s", code, body)
	}
}
