package acctbroker

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"crypto/ecdsa"
	"github.com/ethereum/go-ethereum/crypto"
)

type p3Key struct {
	priv    *ecdsa.PrivateKey
	addr    string
	id      string
	account string
}

func p3AddKey(f *userFixture, account, payer, role string, scopes ...Scope) *p3Key {
	f.t.Helper()
	priv, err := crypto.GenerateKey()
	if err != nil {
		f.t.Fatal(err)
	}
	addr := strings.ToLower(crypto.PubkeyToAddress(priv.PublicKey).Hex())
	id := "key-of-" + addr
	f.accounts.keys[addr] = Key{AccountID: account, PrincipalID: "pr-3", KeyID: id, Products: []string{"sandbox"}, Role: role}
	f.accounts.verdicts[account+"/pr-3/"+id] = Verdict{Serve: true, AccountID: account, PrincipalID: "pr-3", KeyID: id, PayerID: payer, Scopes: scopes}
	return &p3Key{priv: priv, addr: addr, id: id, account: account}
}

func p3AccountView(f *userFixture, k *p3Key) (int, map[string]any) {
	f.t.Helper()
	hdr := f.signUserReq(f.t, http.MethodGet, "/v1/account", nil, k.priv)
	code, raw := f.call(f.t, http.MethodGet, "/v1/account", nil, hdr)
	var parsed map[string]any
	json.Unmarshal(raw, &parsed)
	return code, parsed
}

func p3CreateWith(f *userFixture, k *p3Key, name string) (int, map[string]any) {
	f.t.Helper()
	body, _ := json.Marshal(map[string]any{"snapshot": "agentdna-base", "name": name})
	hdr := f.signUserReq(f.t, http.MethodPost, "/api/sandbox", body, k.priv)
	code, raw := f.call(f.t, http.MethodPost, "/api/sandbox", body, hdr)
	var parsed map[string]any
	json.Unmarshal(raw, &parsed)
	return code, parsed
}

func TestP3TheAccountViewHidesAnotherAccountMoney(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	for i, tc := range []struct {
		role  string
		payer string
		want  any
	}{
		{"owner", "self", float64(3000)},
		{"owner", "acc-boss", float64(7000)},
		{"admin", "self", float64(7000)},
		{"member", "self", float64(7000)},
		{"", "self", float64(7000)},
	} {
		account := fmt.Sprintf("acc-view-%d", i)
		payer := account
		if tc.payer != "self" {
			payer = tc.payer
		}
		k := p3AddKey(f, account, payer, tc.role,
			Scope{Kind: "payer", ID: payer, LeftMicros: left(3000)},
			Scope{Kind: "account", ID: account, LeftMicros: left(7000)})
		code, parsed := p3AccountView(f, k)
		if code != http.StatusOK {
			t.Errorf("%s/%s: view: %d %v", tc.role, tc.payer, code, parsed)
			continue
		}
		if parsed["left_micros"] != tc.want {
			t.Errorf("role %q payer %q: left_micros = %v, want %v", tc.role, tc.payer, parsed["left_micros"], tc.want)
		}
	}
}

func TestP3TheAccountViewHasNoOtherRemainderForASponsoredMember(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	k := p3AddKey(f, "acc-member", "acc-boss", "member", Scope{Kind: "payer", ID: "acc-boss", LeftMicros: left(3000)})
	code, parsed := p3AccountView(f, k)
	if code != http.StatusOK {
		t.Fatalf("view: %d %v", code, parsed)
	}
	if _, has := parsed["left_micros"]; !has || parsed["left_micros"] != nil {
		t.Fatalf("a member's left_micros = %v, want null but present", parsed["left_micros"])
	}
}

func TestP3TheCreateRefusalOfAHiddenPayerHasTheNeedAlone(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := p2Cost10(f)
	member := p3AddKey(f, "acc-member", "acc-boss", "member",
		Scope{Kind: "payer", ID: "acc-boss", LeftMicros: left(cost - 1)},
		Scope{Kind: "account", ID: "acc-member", LeftMicros: left(100 * cost)})
	code, parsed := p3CreateWith(f, member, "member-box")
	if code != http.StatusForbidden || parsed["error"] != "insufficient_balance" {
		t.Fatalf("member create: %d %v", code, parsed)
	}
	if parsed["needed_micros"] != float64(cost) {
		t.Fatalf("the need = %v, want %d", parsed["needed_micros"], cost)
	}
	if _, has := parsed["left_micros"]; has {
		t.Fatalf("a refusal because of the payer's money told the member's answer left_micros %v", parsed["left_micros"])
	}
	owner := p3AddKey(f, "acc-1", "acc-1", "owner",
		Scope{Kind: "payer", ID: "acc-1", LeftMicros: left(cost - 1)},
		Scope{Kind: "account", ID: "acc-1", LeftMicros: left(100 * cost)})
	code, parsed = p3CreateWith(f, owner, "own-box")
	if code != http.StatusForbidden || parsed["error"] != "insufficient_balance" {
		t.Fatalf("owner create: %d %v", code, parsed)
	}
	if parsed["left_micros"] != float64(cost-1) {
		t.Fatalf("an owner that pays for itself was not told what is left: %v", parsed["left_micros"])
	}
}

func TestP3TheStartRefusalOfAHiddenPayerHasTheNeedAlone(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := p2Cost10(f)
	member := p3AddKey(f, "acc-member", "acc-boss", "member",
		Scope{Kind: "payer", ID: "acc-boss", LeftMicros: left(100 * cost)},
		Scope{Kind: "account", ID: "acc-member", LeftMicros: left(100 * cost)})
	code, parsed := p3CreateWith(f, member, "member-box")
	if code != http.StatusOK {
		t.Fatalf("member create: %d %v", code, parsed)
	}
	sbx, _ := parsed["id"].(string)
	v := f.accounts.verdicts["acc-member/pr-3/"+member.id]
	v.Scopes[0].LeftMicros = left(cost - 1)
	f.accounts.verdicts["acc-member/pr-3/"+member.id] = v
	hdrStop := f.signUserReq(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, member.priv)
	stopCode, stopBody := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, hdrStop)
	if stopCode != http.StatusOK {
		t.Fatalf("stop: %d %s", stopCode, stopBody)
	}
	hdr := f.signUserReq(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, member.priv)
	startCode, raw := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, hdr)
	var started map[string]any
	json.Unmarshal(raw, &started)
	if startCode != http.StatusForbidden || started["error"] != "insufficient_balance" {
		t.Fatalf("member start: %d %v", startCode, started)
	}
	if started["needed_micros"] != float64(cost) {
		t.Fatalf("the start's need = %v, want %d", started["needed_micros"], cost)
	}
	if _, has := started["left_micros"]; has {
		t.Fatalf("a start refusal because of the payer's money told the member left_micros %v", started["left_micros"])
	}
}

func TestP3TheAppViewHidesWhatItsKeyMayNotSee(t *testing.T) {
	f, appKey, _ := g2GranteeFixture(t)
	g3GrantSetup(t, f, strings.ToLower(crypto.PubkeyToAddress(appKey.PublicKey).Hex()), "account")
	cost := p2Cost10(f)
	_ = cost
	key := f.accounts.keys[f.addr]
	key.Role = "member"
	f.accounts.keys[f.addr] = key
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true, AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr, PayerID: "acc-boss",
		Scopes: []Scope{{Kind: "payer", ID: "acc-boss", LeftMicros: left(3000)}, {Kind: "account", ID: "acc-1", LeftMicros: left(7000)}}}
	hdr := g2Sign(t, f, http.MethodGet, "/v1/account?on_behalf_of="+f.addr, nil, appKey, "", nil)
	code, raw := g2Call(t, f, http.MethodGet, "/v1/account?on_behalf_of="+f.addr, nil, hdr)
	if code != http.StatusOK {
		t.Fatalf("app view: %d %s", code, raw)
	}
	var parsed map[string]any
	json.Unmarshal(raw, &parsed)
	if parsed["left_micros"] != float64(7000) {
		t.Fatalf("an app of a member's key learns left_micros = %v, want the account budget alone", parsed["left_micros"])
	}
	if parsed["serve"] != true || parsed["reason"] != "" {
		t.Fatalf("the app view = %v", parsed)
	}
	fields := map[string]bool{}
	for name := range parsed {
		fields[name] = true
	}
	if len(fields) != 3 || !fields["serve"] || !fields["reason"] || !fields["left_micros"] {
		t.Fatalf("the app view is more than serve, reason and left_micros: %v", parsed)
	}
}
