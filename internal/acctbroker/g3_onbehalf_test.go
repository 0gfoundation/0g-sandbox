package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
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
