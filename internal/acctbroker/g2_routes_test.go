package acctbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"errors"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

func g2GrantBody(actions []string, validUntil int64) []byte {
	raw, _ := json.Marshal(map[string]any{"actions": actions, "valid_until": validUntil})
	return raw
}

func g2Future() int64 {
	return time.Unix(1800000000, 0).Add(24 * time.Hour).Unix()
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

func g2ErrorText(body []byte) string {
	var parsed map[string]any
	json.Unmarshal(body, &parsed)
	text, _ := parsed["error"].(string)
	return text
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
