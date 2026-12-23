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

func g3GrantSetup(t *testing.T, f *userFixture, appAddr string, actions ...string) {
	t.Helper()
	if err := f.store.PutGrant(context.Background(), Grant{
		Owner: f.addr, Grantee: appAddr, AppID: "attestor",
		Actions: actions, ValidUntil: g2Future(), CreatedAt: 1800000000,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestG3OnBehalfOfRefusedForTheCallerItselfTwiceAndElsewhere(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	g3GrantSetup(t, f, "0x"+strings.Repeat("11", 20), "create")
	self := "/api/sandbox?on_behalf_of=" + f.addr
	hdr := f.signUserReq(t, http.MethodPost, self, createBody(f, nil), f.key)
	code, body := f.call(t, http.MethodPost, self, createBody(f, nil), hdr)
	if code != http.StatusBadRequest || !strings.Contains(string(body), "on_behalf_of") {
		t.Fatalf("the caller's own key as on_behalf_of: %d %s", code, body)
	}
	twice := "/api/sandbox?on_behalf_of=" + f.addr + "&on_behalf_of=" + f.addr
	hdr2 := f.signUserReq(t, http.MethodPost, twice, createBody(f, nil), f.key)
	code2, body2 := f.call(t, http.MethodPost, twice, createBody(f, nil), hdr2)
	if code2 != http.StatusBadRequest || !strings.Contains(string(body2), "on_behalf_of") {
		t.Fatalf("on_behalf_of twice: %d %s", code2, body2)
	}
	empty := "/api/sandbox?on_behalf_of="
	hdr3 := f.signUserReq(t, http.MethodPost, empty, createBody(f, nil), f.key)
	code3, body3 := f.call(t, http.MethodPost, empty, createBody(f, nil), hdr3)
	if code3 != http.StatusBadRequest || !strings.Contains(string(body3), "on_behalf_of") {
		t.Fatalf("on_behalf_of with no address: %d %s", code3, body3)
	}
	code4, body4 := f.call(t, http.MethodGet, "/api/sandbox?on_behalf_of="+f.addr, nil, nil)
	if code4 != http.StatusBadRequest || !strings.Contains(string(body4), "on_behalf_of") {
		t.Fatalf("on_behalf_of of the caller itself on the list: %d %s", code4, body4)
	}
	code5, body5 := f.call(t, http.MethodGet, "/v1/account?on_behalf_of="+f.addr, nil, nil)
	if code5 != http.StatusBadRequest || !strings.Contains(string(body5), "on_behalf_of") {
		t.Fatalf("on_behalf_of of the caller itself on the account: %d %s", code5, body5)
	}
	code6, body6 := f.call(t, http.MethodPost, "/api/sandbox/sbx-1/start?on_behalf_of="+f.addr, nil, nil)
	if code6 != http.StatusBadRequest || !strings.Contains(string(body6), "on_behalf_of") {
		t.Fatalf("on_behalf_of on the route of one sandbox: %d %s", code6, body6)
	}
	code7, body7 := f.call(t, http.MethodPost, "/api/sandbox/sbx-1/start?on_behalf_of="+f.addr+";", nil, nil)
	if code7 != http.StatusBadRequest || !strings.Contains(string(body7), "on_behalf_of") {
		t.Fatalf("a query that cannot be read on the route of one sandbox: %d %s", code7, body7)
	}
}

func TestG3GranteeListWithoutAGrantIsNotUnknownKey(t *testing.T) {
	f, appKey, appAddr := g2GranteeFixture(t)
	_ = appAddr
	code0, body0 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code0 != http.StatusOK {
		t.Fatalf("the key's own create: %d %s", code0, body0)
	}
	path := "/api/sandbox?on_behalf_of=" + f.addr
	hdr := g2Sign(t, f, http.MethodGet, path, nil, appKey, "", nil)
	code, body := g2Call(t, f, http.MethodGet, path, nil, hdr)
	if code != http.StatusOK {
		t.Fatalf("a grantee's list must not say unknown_key: %d %s", code, body)
	}
	var got []map[string]any
	json.Unmarshal(body, &got)
	if len(got) != 0 {
		t.Fatalf("a grantee with no orders lists %s", body)
	}
}

func g3GranteeFixture(t *testing.T, actions ...string) (*userFixture, *ecdsa.PrivateKey, string) {
	f, appKey, appAddr := g2GranteeFixture(t)
	g3GrantSetup(t, f, appAddr, actions...)
	return f, appKey, appAddr
}

func g3GranteeCreate(t *testing.T, f *userFixture, appKey *ecdsa.PrivateKey, body []byte) (int, []byte, string) {
	t.Helper()
	path := "/api/sandbox?on_behalf_of=" + f.addr
	if body == nil {
		body = createBody(f, nil)
	}
	hdr := g2Sign(t, f, http.MethodPost, path, body, appKey, "", nil)
	code, resp := g2Call(t, f, http.MethodPost, path, body, hdr)
	return code, resp, path
}

func TestG3GranteeCreateOrdersForThePayingKey(t *testing.T) {
	f, appKey, appAddr := g3GranteeFixture(t, "create", "start")
	creates0 := f.prov1.creates.Load()
	code, resp, _ := g3GranteeCreate(t, f, appKey, nil)
	if code != http.StatusOK {
		t.Fatalf("grantee create: %d %s", code, resp)
	}
	if f.prov1.creates.Load() != creates0+1 {
		t.Fatalf("no create reached a provider")
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil || len(orders) == 0 {
		t.Fatalf("orders: %v %v", orders, err)
	}
	o := orders[len(orders)-1]
	if o.KeyID != f.addr || o.AccountID != "acc-1" || o.PrincipalID != "pr-1" {
		t.Fatalf("the order pays with %+v", o)
	}
	if o.OrderedBy != appAddr || o.OrderedByApp != "attestor" || o.ForKey != f.addr {
		t.Fatalf("the order's orderer = %+v", o)
	}
	path := "/api/sandbox?on_behalf_of=" + f.addr
	hdrList := g2Sign(t, f, http.MethodGet, path, nil, appKey, "", nil)
	code2, resp2 := g2Call(t, f, http.MethodGet, path, nil, hdrList)
	if code2 != http.StatusOK {
		t.Fatalf("grantee list: %d %s", code2, resp2)
	}
	var got []map[string]any
	json.Unmarshal(resp2, &got)
	if len(got) != 1 || got[0]["id"] != o.SandboxID || got[0]["ordered_by"] != "attestor" {
		t.Fatalf("the grantee's list = %s", resp2)
	}
	if o.CreatedAt <= 0 || got[0]["ordered_at"] != float64(o.CreatedAt) {
		t.Fatalf("the order of %d is listed as %s", o.CreatedAt, resp2)
	}
	hdrAccount := g2Sign(t, f, http.MethodGet, "/v1/account?on_behalf_of="+f.addr, nil, appKey, "", nil)
	code3, resp3 := g2Call(t, f, http.MethodGet, "/v1/account?on_behalf_of="+f.addr, nil, hdrAccount)
	if code3 != http.StatusOK {
		t.Fatalf("grantee account view: %d %s", code3, resp3)
	}
	var view map[string]any
	json.Unmarshal(resp3, &view)
	if view["serve"] != true || view["left_micros"] == nil {
		t.Fatalf("account view = %s", resp3)
	}
	for _, banned := range []string{"account_id", "principal_id", "key_id", "spent", "sandboxes", "open_orders"} {
		if _, has := view[banned]; has {
			t.Fatalf("the grantee's account view names %s: %s", banned, resp3)
		}
	}
}

func TestG3GranteeCreateRefusedWithoutTheRightGrant(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "stop", "delete")
	wantNoGrant := func(code int, body []byte, action string) {
		t.Helper()
		if code != http.StatusForbidden || !strings.Contains(string(body), "no_grant") || !strings.Contains(string(body), action) {
			t.Fatalf("code %d body %s", code, body)
		}
	}
	code, resp, _ := g3GranteeCreate(t, f, appKey, nil)
	wantNoGrant(code, resp, "create")
	g3GrantSetup(t, f, strings.ToLower(crypto.PubkeyToAddress(appKey.PublicKey).Hex()), "create")
	g, _ := f.store.GetGrant(context.Background(), f.addr, strings.ToLower(crypto.PubkeyToAddress(appKey.PublicKey).Hex()))
	g.ValidUntil = 1799999999
	f.store.PutGrant(context.Background(), *g)
	code2, resp2, _ := g3GranteeCreate(t, f, appKey, nil)
	wantNoGrant(code2, resp2, "create")
	f.store.DeleteGrant(context.Background(), f.addr, strings.ToLower(crypto.PubkeyToAddress(appKey.PublicKey).Hex()))
	code3, resp3, _ := g3GranteeCreate(t, f, appKey, nil)
	wantNoGrant(code3, resp3, "create")
}

func TestG3GranteeCreateRefusedWhenThePayingKeyFails(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create")
	f.accounts.lookupHook = func(string) (Key, error) { return Key{}, ErrKeyUnknown }
	code, resp, _ := g3GranteeCreate(t, f, appKey, nil)
	if code != http.StatusForbidden || !strings.Contains(string(resp), "unknown_key") {
		t.Fatalf("unknown paying key: %d %s", code, resp)
	}
	f.accounts.lookupHook = func(string) (Key, error) {
		return Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr, Products: []string{"other"}}, nil
	}
	code2, resp2, _ := g3GranteeCreate(t, f, appKey, nil)
	if code2 != http.StatusForbidden || !strings.Contains(string(resp2), "key_not_usable") {
		t.Fatalf("unusable paying key: %d %s", code2, resp2)
	}
	f.accounts.lookupHook = nil
	f.accounts.failFor.Store(1)
	code3, resp3, _ := g3GranteeCreate(t, f, appKey, nil)
	if code3 != http.StatusServiceUnavailable || !strings.Contains(string(resp3), "account_unavailable") {
		t.Fatalf("account service down: %d %s", code3, resp3)
	}
	if f.prov1.creates.Load() != 0 {
		t.Fatal("a refused create reached a provider")
	}
}

func TestG3AppTakenOffTheListCreatesNothing(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create")
	f.br.SetGranteeApps(nil)
	code, resp, _ := g3GranteeCreate(t, f, appKey, nil)
	if code != http.StatusForbidden || g2ErrorText(resp) != "grantee_not_allowed" {
		t.Fatalf("an app off the list must not create: %d %s", code, resp)
	}
	path := "/api/sandbox?on_behalf_of=" + f.addr
	hdrList := g2Sign(t, f, http.MethodGet, path, nil, appKey, "", nil)
	code2, resp2 := g2Call(t, f, http.MethodGet, path, nil, hdrList)
	if code2 != http.StatusOK || strings.Contains(string(resp2), "error") {
		t.Fatalf("an app off the list that has ordered nothing has an empty list: %d %s", code2, resp2)
	}
}

func TestG3GranteeListGroupsByProviderAndAccountOfTheOrders(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create")
	code, _, _ := g3GranteeCreate(t, f, appKey, nil)
	if code != http.StatusOK {
		t.Fatalf("grantee create: %d", code)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	o := orders[len(orders)-1]
	f.accounts.keys[f.addr] = Key{AccountID: "acc-2", PrincipalID: "pr-2", KeyID: f.addr, Products: []string{"sandbox"}}
	var payloads []string
	f.br.ProviderGateway = forwardFunc(func(ctx context.Context, l *Listing, method, p string, _, payload []byte) (int, []byte, error) {
		payloads = append(payloads, string(payload))
		return http.StatusOK, []byte(`[{"id":"` + o.SandboxID + `","state":"stopped"}]`), nil
	})
	path := "/api/sandbox?on_behalf_of=" + f.addr
	hdrList := g2Sign(t, f, http.MethodGet, path, nil, appKey, "", nil)
	code2, resp2 := g2Call(t, f, http.MethodGet, path, nil, hdrList)
	if code2 != http.StatusOK {
		t.Fatalf("grantee list after the key moved: %d %s", code2, resp2)
	}
	if len(payloads) != 1 || !strings.Contains(payloads[0], `"account_id":"acc-1"`) || !strings.Contains(payloads[0], `"key_id":"`+f.addr) {
		t.Fatalf("the provider was asked about the key's new account: %s", payloads)
	}
	var got []map[string]any
	json.Unmarshal(resp2, &got)
	if len(got) != 1 || got[0]["state"] != "stopped" {
		t.Fatalf("the grantee's list after the key moved = %s", resp2)
	}
}

func g3GranteeCreateCall(t *testing.T, f *userFixture, appKey *ecdsa.PrivateKey) (int, []byte, string) {
	return g3GranteeCreate(t, f, appKey, nil)
}
