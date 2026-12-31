package acctbroker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"net/http"
	"net/http/httptest"
)

func g2SignWithProvider(t *testing.T, f *userFixture, method, path string, body []byte, key *ecdsa.PrivateKey, resourceID string, payload any, provider string) map[string]string {
	t.Helper()
	hdr := g2Sign(t, f, method, path, body, key, resourceID, payload)
	var msg map[string]json.RawMessage
	decoded, _ := base64.StdEncoding.DecodeString(hdr["X-Signed-Message"])
	json.Unmarshal(decoded, &msg)
	msg["provider"] = json.RawMessage(`"` + provider + `"`)
	raw, _ := json.Marshal(msg)
	sig, err := crypto.Sign(appauth.HashMessage(raw), key)
	if err != nil {
		t.Fatal(err)
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	hdr["X-Signed-Message"] = base64.StdEncoding.EncodeToString(raw)
	hdr["X-Wallet-Signature"] = hex.EncodeToString(sig)
	return hdr
}

func gMatrixGranteeWithSandbox(t *testing.T, actions ...string) (*userFixture, *ecdsa.PrivateKey, string) {
	f, appKey, _ := g3GranteeFixture(t, actions...)
	sbx := g4GranteeCreate(t, f, appKey)
	return f, appKey, sbx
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

type g2AppResolver struct {
	appauth.Resolver
	app    string
	signer string
}

func (r g2AppResolver) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	if appID == r.app {
		return common.HexToAddress(r.signer), nil, time.Now().Add(time.Hour), nil
	}
	return r.Resolver.Resolve(ctx, appID)
}

type g2BrokenResolver struct {
	appauth.Resolver
	app string
}

func (r g2BrokenResolver) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	if appID == r.app {
		return common.Address{}, nil, time.Time{}, errors.New("registry did not answer")
	}
	return r.Resolver.Resolve(ctx, appID)
}

type g2MultiResolver struct {
	appauth.Resolver
	apps map[string]string
}

func (r g2MultiResolver) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	if addr, ok := r.apps[appID]; ok {
		return common.HexToAddress(addr), nil, time.Now().Add(time.Hour), nil
	}
	return r.Resolver.Resolve(ctx, appID)
}

func g2SignedResourceMessage(t *testing.T, f *userFixture, method, path, resourceID string) string {
	t.Helper()
	hdr := g2Sign(t, f, method, path, nil, f.key, resourceID, nil)
	return hdr["X-Signed-Message"]
}

func TestG1GrantsTableAndOrderColumns(t *testing.T) {
	s := openTestStore(t)
	if !g1StoreHasTable(t, s, "grants") {
		t.Fatal("the store has no grants table")
	}
	cols := g1Columns(t, s, "grants")
	for _, c := range []string{"owner", "grantee", "app_id", "actions", "valid_until", "created_at"} {
		if !cols[c] {
			t.Fatalf("grants table lacks column %s", c)
		}
	}
	oc := g1Columns(t, s, "orders")
	for _, c := range []string{"ordered_by", "ordered_by_app", "for_key"} {
		if !oc[c] {
			t.Fatalf("orders table lacks column %s", c)
		}
	}
}

func TestG1CleanOldRowsRemovesEndedGrantsAfterThirtyDays(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Now().Unix()
	if _, err := s.db.Exec(`INSERT INTO grants (owner,grantee,app_id,actions,valid_until,created_at) VALUES
		('0xowner','0xapp-a','app-a','["create","start"]',?,?),
		('0xowner2','0xapp-b','app-b','["stop"]',?,?),
		('0xowner3','0xapp-c','app-c','["delete"]',?,?)`,
		now-31*86400, now-40*86400,
		now-29*86400, now-40*86400,
		now-29*86400-86400*0-1, now-40*86400); err != nil {
		t.Fatalf("inserting grants: %v", err)
	}
	var rows int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM grants`).Scan(&rows); err != nil || rows != 3 {
		t.Fatalf("grants rows = %d err %v", rows, err)
	}
	if _, err := s.CleanOldRows(ctx, 30, now); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM grants WHERE valid_until < ?`, now-30*86400).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("ended grants older than 30 days remain: %d err %v", rows, err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM grants WHERE valid_until >= ?`, now-30*86400).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("grants still within their keep were removed: %d err %v", rows, err)
	}
}

func TestG2GrantLookupUnknownIs404NoGrant(t *testing.T) {
	f := newUserFixture(t)
	owner := f.addr
	path := "/api/grants/" + owner + "/0x" + strings.Repeat("cd", 20)
	hdr := g2Sign(t, f, http.MethodGet, path, nil, f.key, "", nil)
	code, resp := g2Call(t, f, http.MethodGet, path, nil, hdr)
	if code != http.StatusNotFound || g2ErrorText(resp) != "no grant" {
		t.Fatalf("lookup of a grant that is not there: %d %s", code, resp)
	}
}

func TestG2InfoNamesGranteeApps(t *testing.T) {
	f := newUserFixture(t)
	code, resp := f.call(t, http.MethodGet, "/api/info", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("info: %d", code)
	}
	var info map[string]any
	json.Unmarshal(resp, &info)
	if _, has := info["grantee_apps"]; !has {
		t.Fatalf("/api/info tells no grantee apps: %s", resp)
	}
}

func TestG2GrantLifecycleStoreAndAnswers(t *testing.T) {
	f, appKey, appAddr := g2GranteeFixture(t)
	_ = appKey
	body := g2GrantBody([]string{"create", "start"}, g2Future())
	hdr := g2Sign(t, f, http.MethodPost, "/api/grants", body, f.key, appAddr, json.RawMessage(body))
	code, resp := g2Call(t, f, http.MethodPost, "/api/grants", body, hdr)
	if code != http.StatusOK {
		t.Fatalf("create grant: %d %s", code, resp)
	}
	var grant Grant
	json.Unmarshal(resp, &grant)
	if grant.AppID != "attestor" || grant.Owner != f.addr || grant.Grantee != appAddr {
		t.Fatalf("grant answer = %+v", grant)
	}
	hdrList := g2Sign(t, f, http.MethodGet, "/api/grants", nil, f.key, "", nil)
	_, resp2 := g2Call(t, f, http.MethodGet, "/api/grants", nil, hdrList)
	var listed struct {
		Grants []Grant `json:"grants"`
	}
	json.Unmarshal(resp2, &listed)
	if len(listed.Grants) != 1 || listed.Grants[0].AppID != "attestor" {
		t.Fatalf("listed = %s", resp2)
	}
	replacement := g2GrantBody([]string{"create", "start", "stop"}, g2Future()+3600)
	hdrRep := g2Sign(t, f, http.MethodPost, "/api/grants", replacement, f.key, appAddr, json.RawMessage(replacement))
	code3, resp3 := g2Call(t, f, http.MethodPost, "/api/grants", replacement, hdrRep)
	if code3 != http.StatusOK {
		t.Fatalf("replace grant: %d %s", code3, resp3)
	}
	hdrList2 := g2Sign(t, f, http.MethodGet, "/api/grants", nil, f.key, "", nil)
	_, resp4 := g2Call(t, f, http.MethodGet, "/api/grants", nil, hdrList2)
	json.Unmarshal(resp4, &listed)
	if len(listed.Grants) != 1 || listed.Grants[0].ValidUntil != g2Future()+3600 || len(listed.Grants[0].Actions) != 3 {
		t.Fatalf("the replaced grant = %s", resp4)
	}
	lookupPath := "/api/grants/" + f.addr + "/" + appAddr
	hdrOwner := g2Sign(t, f, http.MethodGet, lookupPath, nil, f.key, "", nil)
	code5, resp5 := g2Call(t, f, http.MethodGet, lookupPath, nil, hdrOwner)
	if code5 != http.StatusOK {
		t.Fatalf("lookup by the owner: %d %s", code5, resp5)
	}
	hdrGrantee := g2Sign(t, f, http.MethodGet, lookupPath, nil, appKey, "", nil)
	code6, resp6 := g2Call(t, f, http.MethodGet, lookupPath, nil, hdrGrantee)
	if code6 != http.StatusOK {
		t.Fatalf("lookup by the grantee: %d %s", code6, resp6)
	}
	hdrRevoke := g2Sign(t, f, http.MethodDelete, "/api/grants/"+appAddr, nil, f.key, appAddr, nil)
	code7, resp7 := g2Call(t, f, http.MethodDelete, "/api/grants/"+appAddr, nil, hdrRevoke)
	if code7 != http.StatusOK || !strings.Contains(string(resp7), `"revoked":true`) {
		t.Fatalf("revoke: %d %s", code7, resp7)
	}
	hdrRevoke2 := g2Sign(t, f, http.MethodDelete, "/api/grants/"+appAddr, nil, f.key, appAddr, nil)
	code8, resp8 := g2Call(t, f, http.MethodDelete, "/api/grants/"+appAddr, nil, hdrRevoke2)
	if code8 != http.StatusOK || !strings.Contains(string(resp8), `"revoked":false`) {
		t.Fatalf("second revoke: %d %s", code8, resp8)
	}
	hdrOwner2 := g2Sign(t, f, http.MethodGet, lookupPath, nil, f.key, "", nil)
	code9, _ := g2Call(t, f, http.MethodGet, lookupPath, nil, hdrOwner2)
	if code9 != http.StatusNotFound {
		t.Fatalf("lookup of a revoked grant: %d", code9)
	}
}

func TestG2GrantRoutesAnswerTheirErrors(t *testing.T) {
	f := newUserFixture(t)
	body := g2GrantBody([]string{"create", "start"}, g2Future())
	hdr := g2Sign(t, f, http.MethodPost, "/api/grants", body, f.key, strings.ToLower(f.ownerAddr.Hex()), json.RawMessage(body))
	code, resp := g2Call(t, f, http.MethodPost, "/api/grants", body, hdr)
	if code == http.StatusForbidden && g2ErrorText(resp) == "not_offered" {
		t.Fatalf("POST /api/grants is not served: %d %s", code, resp)
	}
	if code != http.StatusForbidden || g2ErrorText(resp) != "grantee_not_allowed" {
		t.Fatalf("a grant to an app outside the list must be refused as grantee_not_allowed: %d %s", code, resp)
	}

	hdrList := g2Sign(t, f, http.MethodGet, "/api/grants", nil, f.key, "", nil)
	code2, resp2 := g2Call(t, f, http.MethodGet, "/api/grants", nil, hdrList)
	if code2 != http.StatusOK {
		t.Fatalf("GET /api/grants: %d %s", code2, resp2)
	}
	var listed map[string]any
	json.Unmarshal(resp2, &listed)
	if _, has := listed["grants"]; !has {
		t.Fatalf("GET /api/grants answers no grants array: %s", resp2)
	}

	hdrRevoke := g2Sign(t, f, http.MethodDelete, "/api/grants/0x"+strings.Repeat("ab", 20), nil, f.key, "0x"+strings.Repeat("ab", 20), nil)
	code3, resp3 := g2Call(t, f, http.MethodDelete, "/api/grants/0x"+strings.Repeat("ab", 20), nil, hdrRevoke)
	if code3 != http.StatusOK {
		t.Fatalf("DELETE /api/grants/:grantee: %d %s", code3, resp3)
	}
	var revoked map[string]any
	json.Unmarshal(resp3, &revoked)
	if revoked["revoked"] != false {
		t.Fatalf("revoking what is not there must say false: %s", resp3)
	}
}

func TestG2GrantCreateRefusesBodiesThatFailTheirOwnTest(t *testing.T) {
	f := newUserFixture(t)
	grantee := strings.ToLower(f.ownerAddr.Hex())
	future := fmt.Sprint(g2Future())
	cases := []struct {
		name    string
		body    string
		payload string
		want    string
	}{
		{"unknown field", `{"actions":["start"],"valid_until":1,"extra":1}`, `{"actions":["start"],"valid_until":1,"extra":1}`, ""},
		{"second value after the object", `{"actions":["start"],"valid_until":1} {}`, `{"actions":["start"],"valid_until":1}`, ""},
		{"duplicate action", `{"actions":["start","start"],"valid_until":` + future + `}`, `{"actions":["start"],"valid_until":` + future + `}`, "duplicate action"},
		{"empty list", `{"actions":[],"valid_until":` + future + `}`, `{"actions":[],"valid_until":` + future + `}`, "actions must not be empty"},
		{"action outside the set", `{"actions":["fly"],"valid_until":` + future + `}`, `{"actions":["fly"],"valid_until":` + future + `}`, "unknown action"},
		{"valid_until missing", `{"actions":["start"]}`, `{"actions":["start"]}`, "valid_until"},
		{"valid_until in the past", `{"actions":["start"],"valid_until":1700000000}`, `{"actions":["start"],"valid_until":1700000000}`, "valid_until"},
		{"valid_until too far ahead", `{"actions":["start"],"valid_until":` + fmt.Sprint(g2Future()+367*86400) + `}`, `{"actions":["start"],"valid_until":` + fmt.Sprint(g2Future()+367*86400) + `}`, "valid_until"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			var payload any
			if tc.payload != "" {
				payload = json.RawMessage(tc.payload)
			}
			hdr := g2Sign(t, f, http.MethodPost, "/api/grants", body, f.key, grantee, payload)
			code, resp := g2Call(t, f, http.MethodPost, "/api/grants", body, hdr)
			if code != http.StatusBadRequest {
				t.Fatalf("%s: code %d body %s", tc.name, code, resp)
			}
			if tc.want != "" && !strings.Contains(string(resp), tc.want) {
				t.Fatalf("%s: body %s wants %q", tc.name, resp, tc.want)
			}
		})
	}
}

func TestG2GrantCreateRefusesPayloadThatDiffersFromTheBody(t *testing.T) {
	f := newUserFixture(t)
	grantee := strings.ToLower(f.ownerAddr.Hex())
	body := g2GrantBody([]string{"create", "start"}, g2Future())
	less, _ := json.Marshal(map[string]any{"actions": []string{"create"}, "valid_until": g2Future()})
	more, _ := json.Marshal(map[string]any{"actions": []string{"create", "start", "stop"}, "valid_until": g2Future()})
	for name, payload := range map[string]json.RawMessage{"less": less, "more": more} {
		hdr := g2Sign(t, f, http.MethodPost, "/api/grants", body, f.key, grantee, payload)
		code, resp := g2Call(t, f, http.MethodPost, "/api/grants", body, hdr)
		if code != http.StatusBadRequest || !strings.Contains(string(resp), "payload") {
			t.Fatalf("payload %s than the body was accepted: %d %s", name, code, resp)
		}
	}
}

func TestG2GranteeRefused(t *testing.T) {
	f, _, appAddr := g2GranteeFixture(t)
	zero := "0x" + strings.Repeat("00", 20)
	body := g2GrantBody([]string{"create"}, g2Future())
	hdrZero := g2Sign(t, f, http.MethodPost, "/api/grants", body, f.key, zero, json.RawMessage(body))
	code, resp := g2Call(t, f, http.MethodPost, "/api/grants", body, hdrZero)
	if code != http.StatusBadRequest || !strings.Contains(string(resp), "zero address") {
		t.Fatalf("the zero address as grantee: %d %s", code, resp)
	}
	hdrSelf := g2Sign(t, f, http.MethodPost, "/api/grants", body, f.key, f.addr, json.RawMessage(body))
	code2, resp2 := g2Call(t, f, http.MethodPost, "/api/grants", body, hdrSelf)
	if code2 != http.StatusBadRequest || !strings.Contains(string(resp2), "the signer") {
		t.Fatalf("the signer itself as grantee: %d %s", code2, resp2)
	}
	hdrWrongRevokePath := g2Sign(t, f, http.MethodDelete, "/api/grants/"+appAddr, nil, f.key, appAddr, nil)
	hdrWrongRevokePath["X-Signed-Message"] = g2SignedResourceMessage(t, f, http.MethodDelete, "/api/grants/"+appAddr, f.addr)
	code3, _ := g2Call(t, f, http.MethodDelete, "/api/grants/"+appAddr, nil, hdrWrongRevokePath)
	if code3 != http.StatusUnauthorized {
		t.Fatalf("a revoke whose resource_id differs from the path: %d", code3)
	}
}

func TestG2EndedGrantLeavesTheListAndRevocationNeedsNoAccount(t *testing.T) {
	f, _, appAddr := g2GranteeFixture(t)
	body := g2GrantBody([]string{"create"}, g2Future())
	hdr := g2Sign(t, f, http.MethodPost, "/api/grants", body, f.key, appAddr, json.RawMessage(body))
	if code, resp := g2Call(t, f, http.MethodPost, "/api/grants", body, hdr); code != http.StatusOK {
		t.Fatalf("grant: %d %s", code, resp)
	}
	g, err := f.store.GetGrant(context.Background(), f.addr, appAddr)
	if err != nil || g == nil {
		t.Fatalf("stored grant: %v %v", g, err)
	}
	g.ValidUntil = 1799999999
	if err := f.store.PutGrant(context.Background(), *g); err != nil {
		t.Fatal(err)
	}
	hdrList := g2Sign(t, f, http.MethodGet, "/api/grants", nil, f.key, "", nil)
	_, resp2 := g2Call(t, f, http.MethodGet, "/api/grants", nil, hdrList)
	if !strings.Contains(string(resp2), `"grants":[]`) {
		t.Fatalf("an ended grant is still listed: %s", resp2)
	}
	k := f.accounts.keys[f.addr]
	k.Suspended = true
	f.accounts.keys[f.addr] = k
	f.accounts.failFor.Store(1)
	hdrListSuspended := g2Sign(t, f, http.MethodGet, "/api/grants", nil, f.key, "", nil)
	_, resp3 := g2Call(t, f, http.MethodGet, "/api/grants", nil, hdrListSuspended)
	if !strings.Contains(string(resp3), `"grants":[]`) {
		t.Fatalf("a suspended key must still list: %s", resp3)
	}
	hdrRevoke := g2Sign(t, f, http.MethodDelete, "/api/grants/"+appAddr, nil, f.key, appAddr, nil)
	code4, resp4 := g2Call(t, f, http.MethodDelete, "/api/grants/"+appAddr, nil, hdrRevoke)
	if code4 != http.StatusOK || !strings.Contains(string(resp4), `"revoked":true`) {
		t.Fatalf("revocation while the account service is down: %d %s", code4, resp4)
	}
}

func TestG2RegistryDownRefusesOnlyTheGrant(t *testing.T) {
	f, _, appAddr := g2GranteeFixture(t)
	f.br.Resolver = g2BrokenResolver{Resolver: f.br.Resolver, app: "attestor"}
	body := g2GrantBody([]string{"create"}, g2Future())
	hdr := g2Sign(t, f, http.MethodPost, "/api/grants", body, f.key, appAddr, json.RawMessage(body))
	code, resp := g2Call(t, f, http.MethodPost, "/api/grants", body, hdr)
	if code != http.StatusServiceUnavailable || g2ErrorText(resp) != "registry_unavailable" {
		t.Fatalf("a broker whose scan does not answer: %d %s", code, resp)
	}
	otherKey, _ := crypto.GenerateKey()
	otherAddr := strings.ToLower(crypto.PubkeyToAddress(otherKey.PublicKey).Hex())
	f.br.Resolver = g2MultiResolver{Resolver: f.br.Resolver, apps: map[string]string{"attestor-2": otherAddr}}
	f.br.SetGranteeApps([]string{"attestor", "attestor-2"})
	through := g2GrantBody([]string{"create"}, g2Future())
	hdrThrough := g2Sign(t, f, http.MethodPost, "/api/grants", through, f.key, otherAddr, json.RawMessage(through))
	code2, resp2 := g2Call(t, f, http.MethodPost, "/api/grants", through, hdrThrough)
	if code2 != http.StatusOK {
		t.Fatalf("a grant to an app that resolved while another did not answer: %d %s", code2, resp2)
	}
	hdrList := g2Sign(t, f, http.MethodGet, "/api/grants", nil, f.key, "", nil)
	code3, _ := g2Call(t, f, http.MethodGet, "/api/grants", nil, hdrList)
	if code3 != http.StatusOK {
		t.Fatalf("listing while the scan is down: %d", code3)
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

func g2Sign(t *testing.T, f *userFixture, method, path string, body []byte, key *ecdsa.PrivateKey, resourceID string, payload any) map[string]string {
	t.Helper()
	if body == nil {
		body = []byte{}
	}
	msg := map[string]any{
		"action":      method + ":" + path,
		"body_sha256": appauth.BodySum(body),
		"expires_at":  f.br.Now().Add(5 * time.Minute).Unix(),
		"nonce":       fmt.Sprintf("%064d", userNonceSeq.Add(1)),
		"provider":    strings.ToLower(f.br.SignerAddress.Hex()),
		"resource_id": resourceID,
	}
	if payload != nil {
		msg["payload"] = payload
	} else {
		msg["payload"] = map[string]any{}
	}
	rawMsg, _ := json.Marshal(msg)
	sig, err := crypto.Sign(appauth.HashMessage(rawMsg), key)
	if err != nil {
		t.Fatal(err)
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	return map[string]string{
		"X-Wallet-Address":   strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex()),
		"X-Signed-Message":   base64.StdEncoding.EncodeToString(rawMsg),
		"X-Wallet-Signature": hex.EncodeToString(sig),
	}
}

func g2Call(t *testing.T, f *userFixture, method, path string, body []byte, hdr map[string]string) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://broker"+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func g2GranteeFixture(t *testing.T) (*userFixture, *ecdsa.PrivateKey, string) {
	f := newUserFixture(t)
	f.addListings()
	appKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	appAddr := strings.ToLower(crypto.PubkeyToAddress(appKey.PublicKey).Hex())
	f.br.Resolver = g2AppResolver{Resolver: f.br.Resolver, app: "attestor", signer: appAddr}
	f.br.SetGranteeApps([]string{"attestor"})
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	return f, appKey, appAddr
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
