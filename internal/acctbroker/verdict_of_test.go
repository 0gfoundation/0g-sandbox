package acctbroker

import (
	"encoding/json"
	"net/http"
	"testing"
)

func p1KeyWithVerdict(f *userFixture) {
	v := Verdict{Serve: true, Scopes: []Scope{{Kind: "payer", ID: "acc-1", LeftMicros: left(1_000_000_000)}, {Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	k := f.accounts.keys[f.addr]
	k.Verdict = &v
	f.accounts.keys[f.addr] = k
}

func TestP1ALookupBringsTheVerdictACreateNeeds(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	p1KeyWithVerdict(f)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	if lookups, verdicts := f.accounts.lookups.Load(), f.accounts.verdictCalls.Load(); lookups != 1 || verdicts != 0 {
		t.Fatalf("create cost %d lookups and %d verdict calls, want 1 and 0", lookups, verdicts)
	}
}

func TestAStopThatCameWithTheLookupIsNotAskedForAgain(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	p1KeyWithVerdict(f)
	f.accounts.keys[f.addr].Verdict.Serve = false
	f.accounts.keys[f.addr].Verdict.Reason = "no_funds"
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusForbidden {
		t.Fatalf("create: %d %s, want 403", code, body)
	}
	if verdicts := f.accounts.verdictCalls.Load(); verdicts != 0 {
		t.Fatalf("a refused create cost %d verdict calls, want 0", verdicts)
	}
}

func TestP1BLookupBringsTheVerdictAnAccountViewNeeds(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	p1KeyWithVerdict(f)
	code, body := f.call(t, http.MethodGet, "/v1/account", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("account view: %d %s", code, body)
	}
	var parsed map[string]any
	json.Unmarshal(body, &parsed)
	if parsed["left_micros"] != float64(1_000_000_000) {
		t.Fatalf("left_micros = %v, want the verdict the lookup brought", parsed["left_micros"])
	}
	if lookups, verdicts := f.accounts.lookups.Load(), f.accounts.verdictCalls.Load(); lookups != 1 || verdicts != 0 {
		t.Fatalf("account view cost %d lookups and %d verdict calls, want 1 and 0", lookups, verdicts)
	}
}

func TestP1CAKeyWithoutAVerdictIsAskedAsToday(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	if verdicts := f.accounts.verdictCalls.Load(); verdicts != 1 {
		t.Fatalf("a key whose lookup brought no verdict cost %d verdict calls, want 1", verdicts)
	}
}
