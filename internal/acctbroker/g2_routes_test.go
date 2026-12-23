package acctbroker

import (
	"bytes"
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

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

func g2GrantBody(actions []string, validUntil int64) []byte {
	raw, _ := json.Marshal(map[string]any{"actions": actions, "valid_until": validUntil})
	return raw
}

func g2Future() int64 {
	return time.Unix(1800000000, 0).Add(24 * 3600).Unix()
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
	cases := []struct {
		name string
		body string
		want string
	}{
		{"unknown field", `{"actions":["start"],"valid_until":1,"extra":1}`, ""},
		{"second value after the object", `{"actions":["start"],"valid_until":1} {}`, ""},
		{"duplicate action", `{"actions":["start","start"],"valid_until":` + fmt.Sprint(g2Future()) + `}`, "duplicate action"},
		{"empty list", `{"actions":[],"valid_until":` + fmt.Sprint(g2Future()) + `}`, "actions must not be empty"},
		{"action outside the set", `{"actions":["fly"],"valid_until":` + fmt.Sprint(g2Future()) + `}`, "unknown action"},
		{"valid_until missing", `{"actions":["start"]}`, "valid_until"},
		{"valid_until in the past", `{"actions":["start"],"valid_until":1700000000}`, "valid_until"},
		{"valid_until too far ahead", `{"actions":["start"],"valid_until":` + fmt.Sprint(g2Future()+367*86400) + `}`, "valid_until"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			hdr := g2Sign(t, f, http.MethodPost, "/api/grants", body, f.key, grantee, json.RawMessage(body))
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
