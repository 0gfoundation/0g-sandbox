package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"net/http"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
)

func g4GranteeCreate(t *testing.T, f *userFixture, appKey *ecdsa.PrivateKey) string {
	t.Helper()
	path := "/api/sandbox?on_behalf_of=" + f.addr
	body := createBody(f, nil)
	hdr := g2Sign(t, f, http.MethodPost, path, body, appKey, "", nil)
	code, resp := g2Call(t, f, http.MethodPost, path, body, hdr)
	if code != http.StatusOK {
		t.Fatalf("the grantee's create: %d %s", code, resp)
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil || len(orders) == 0 {
		t.Fatalf("orders: %v %v", orders, err)
	}
	return orders[len(orders)-1].SandboxID
}

func TestG4GranteeStopsDeletesAndGetsWithoutTheAccountService(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create", "start", "stop", "delete")
	sbx := g4GranteeCreate(t, f, appKey)
	f.accounts.failFor.Store(1)
	get := "/api/sandbox/" + sbx
	hdrGet := g2Sign(t, f, http.MethodGet, get, nil, appKey, "", nil)
	code, body := g2Call(t, f, http.MethodGet, get, nil, hdrGet)
	if code != http.StatusOK {
		t.Fatalf("the grantee's get while the account service is down: %d %s", code, body)
	}
	hdrStop := g2Sign(t, f, http.MethodPost, get+"/stop", nil, appKey, "", nil)
	code2, body2 := g2Call(t, f, http.MethodPost, get+"/stop", nil, hdrStop)
	if code2 != http.StatusOK {
		t.Fatalf("the grantee's stop while the account service is down: %d %s", code2, body2)
	}
	f.prov1.failMode = "delete_503"
	hdrDel := g2Sign(t, f, http.MethodDelete, get, nil, appKey, "", nil)
	code3, body3 := g2Call(t, f, http.MethodDelete, get, nil, hdrDel)
	if code3 != http.StatusAccepted || !strings.Contains(string(body3), "deleting") {
		t.Fatalf("the grantee's delete while the account service is down: %d %s", code3, body3)
	}
	hdrDel2 := g2Sign(t, f, http.MethodDelete, get, nil, appKey, "", nil)
	code4, body4 := g2Call(t, f, http.MethodDelete, get, nil, hdrDel2)
	if code4 != http.StatusAccepted || !strings.Contains(string(body4), "deleting") {
		t.Fatalf("a repeated delete must be answered 202 while under way: %d %s", code4, body4)
	}
}

func TestG4GranteeGets404NotUnknownKeyForWhatIsNotItsOwn(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create")
	g3GrantSetupNoApp(t, f, strings.ToLower(crypto.PubkeyToAddress(appKey.PublicKey).Hex()), "start")
	code0, body0 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code0 != http.StatusOK {
		t.Fatalf("the key's own create: %d %s", code0, body0)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	own := orders[len(orders)-1].SandboxID
	hdrStrange := g2Sign(t, f, http.MethodGet, "/api/sandbox/never-made", nil, appKey, "", nil)
	code, body := g2Call(t, f, http.MethodGet, "/api/sandbox/never-made", nil, hdrStrange)
	if code != http.StatusNotFound || !strings.Contains(string(body), "not_found") {
		t.Fatalf("a sandbox that is gone must be not_found for a grantee: %d %s", code, body)
	}
	hdrOwn := g2Sign(t, f, http.MethodGet, "/api/sandbox/"+own, nil, appKey, "", nil)
	code2, body2 := g2Call(t, f, http.MethodGet, "/api/sandbox/"+own, nil, hdrOwn)
	if code2 == http.StatusForbidden && strings.Contains(string(body2), "unknown_key") {
		t.Fatalf("what somebody else created must not answer unknown_key: %d %s", code2, body2)
	}
	if code2 != http.StatusNotFound {
		t.Fatalf("what somebody else created must be not_found for a grantee: %d %s", code2, body2)
	}
}

func g3GrantSetupNoApp(t *testing.T, f *userFixture, appAddr string, actions ...string) {
	t.Helper()
	if err := f.store.PutGrant(context.Background(), Grant{
		Owner: f.addr, Grantee: appAddr, AppID: "attestor",
		Actions: actions, ValidUntil: g2Future(), CreatedAt: 1800000000,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestG4GranteeStartNeedsItsGrantAndTheSameAccount(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create")
	sbx := g4GranteeCreate(t, f, appKey)
	f.accounts.failFor.Store(0)
	hdrStart := g2Sign(t, f, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, appKey, "", nil)
	code, body := g2Call(t, f, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, hdrStart)
	if code != http.StatusForbidden || !strings.Contains(string(body), "no_grant") || !strings.Contains(string(body), "start") {
		t.Fatalf("a start without the start grant: %d %s", code, body)
	}
	g3GrantSetupNoApp(t, f, strings.ToLower(crypto.PubkeyToAddress(appKey.PublicKey).Hex()), "start")
	code2, body2 := g2Call(t, f, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, g2Sign(t, f, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, appKey, "", nil))
	if code2 != http.StatusOK {
		t.Fatalf("a start with the grant: %d %s", code2, body2)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	o := orders[len(orders)-1]
	if o.PrincipalID != "pr-1" || o.KeyID != f.addr {
		t.Fatalf("the start must move the order to the paying key: %+v", o)
	}
	f.accounts.keys[f.addr] = Key{AccountID: "acc-2", PrincipalID: "pr-2", KeyID: f.addr, Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-2/pr-2/"+f.addr] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-2", LeftMicros: left(1_000_000_000)}}}
	code3, body3 := g2Call(t, f, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, g2Sign(t, f, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, appKey, "", nil))
	if code3 != http.StatusForbidden || !strings.Contains(string(body3), "no_grant") {
		t.Fatalf("a start of a key that left the order's account: %d %s", code3, body3)
	}
}

func TestG4GranteeStartAndStopPayloadNameTheOrdersOwnTriple(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create", "start")
	sbx := g4GranteeCreate(t, f, appKey)
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	o := orders[len(orders)-1]
	o.State = OrderOpen
	var payloads []string
	f.br.ProviderGateway = forwardFunc(func(ctx context.Context, l *Listing, method, path string, _, payload []byte) (int, []byte, error) {
		payloads = append(payloads, method+" "+path+" "+string(payload))
		if method == http.MethodDelete {
			return http.StatusOK, []byte(`{}`), nil
		}
		return http.StatusOK, []byte(`{"id":"` + sbx + `","state":"started"}`), nil
	})
	startPath := "/api/sandbox/" + sbx + "/start"
	hdrStart := g2Sign(t, f, http.MethodPost, startPath, nil, appKey, "", nil)
	code, body := g2Call(t, f, http.MethodPost, startPath, nil, hdrStart)
	if code != http.StatusOK {
		t.Fatalf("grantee start: %d %s", code, body)
	}
	if len(payloads) != 1 || !strings.Contains(payloads[0], `"account_id":"acc-1"`) || !strings.Contains(payloads[0], `"key_id":"`+f.addr+`"`) {
		t.Fatalf("the start payload = %s", payloads)
	}
	delPath := "/api/sandbox/" + sbx
	hdrDel := g2Sign(t, f, http.MethodDelete, delPath, nil, appKey, "", nil)
	code2, body2 := g2Call(t, f, http.MethodDelete, delPath, nil, hdrDel)
	if code2 != http.StatusOK {
		t.Fatalf("grantee delete: %d %s", code2, body2)
	}
	if len(payloads) != 2 || !strings.Contains(payloads[1], "DELETE /api/sandbox/"+sbx) ||
		!strings.Contains(payloads[1], `"account_id":"acc-1"`) || !strings.Contains(payloads[1], `"key_id":"`+f.addr+`"`) {
		t.Fatalf("the delete payload = %s", payloads)
	}
}
