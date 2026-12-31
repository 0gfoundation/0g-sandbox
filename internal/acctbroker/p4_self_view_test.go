package acctbroker

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
)

func p4SetVerdict(f *userFixture, k *p3Key, serve bool, resetsAt int64, payerID string) {
	v := f.accounts.verdicts[k.account+"/pr-3/"+k.id]
	v.Serve = serve
	v.ResetsAt = resetsAt
	v.PayerID = payerID
	v.Scopes = []Scope{{Kind: "payer", ID: payerID, LeftMicros: left(1_000_000_000)}, {Kind: "account", ID: k.account, LeftMicros: left(1_000_000_000)}}
	f.accounts.verdicts[k.account+"/pr-3/"+k.id] = v
}

func TestP4TheAccountNamesItsWalletItsSponsorAndWhenItUnstops(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	k := p3AddKey(f, "acc-view", "acc-view", "owner")
	code, parsed := p3AccountView(f, k)
	if code != http.StatusOK {
		t.Fatalf("view: %d %v", code, parsed)
	}
	if parsed["key_address"] != k.addr {
		t.Fatalf("key_address = %v, want the wallet %s", parsed["key_address"], k.addr)
	}
	if parsed["sponsored"] != false {
		t.Fatalf("sponsored = %v, want false for an account that pays for itself", parsed["sponsored"])
	}
	if parsed["resets_at"] != float64(0) {
		t.Fatalf("resets_at = %v, want 0", parsed["resets_at"])
	}
	p4SetVerdict(f, k, true, 12345, "acc-boss")
	_, sponsored := p3AccountView(f, k)
	if sponsored["sponsored"] != true {
		t.Fatalf("sponsored = %v, want true under another account's payment", sponsored["sponsored"])
	}
	if sponsored["resets_at"] != float64(12345) {
		t.Fatalf("resets_at = %v, want 12345", sponsored["resets_at"])
	}
}

func p4CreateRefusal(f *userFixture, k *p3Key, resetsAt int64) map[string]any {
	f.t.Helper()
	p4SetVerdict(f, k, false, resetsAt, "acc-view")
	body, _ := json.Marshal(map[string]any{"snapshot": "agentdna-base", "name": "refused"})
	hdr := f.signUserReq(f.t, http.MethodPost, "/api/sandbox", body, k.priv)
	code, raw := f.call(f.t, http.MethodPost, "/api/sandbox", body, hdr)
	var parsed map[string]any
	json.Unmarshal(raw, &parsed)
	if code != http.StatusForbidden || parsed["error"] != "verdict" {
		f.t.Fatalf("a create against the verdict: %d %v", code, parsed)
	}
	return parsed
}

func TestP4AVerdictRefusalNamesWhenItEndsByItself(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	k := p3AddKey(f, "acc-view", "acc-view", "owner")
	withEnds := p4CreateRefusal(f, k, 777)
	if withEnds["resets_at"] != float64(777) {
		t.Fatalf("the create refusal of a verdict without resets_at: %v", withEnds)
	}
	withoutEnds := p4CreateRefusal(f, k, 0)
	if _, has := withoutEnds["resets_at"]; has {
		t.Fatalf("a verdict that does not end by itself told when it would: %v", withoutEnds)
	}
}

func TestP4AStartRefusalNamesWhenItEndsByItself(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := p2Cost10(f)
	k := p3AddKey(f, "acc-view", "acc-boss", "member",
		Scope{Kind: "payer", ID: "acc-boss", LeftMicros: left(100 * cost)},
		Scope{Kind: "account", ID: "acc-view", LeftMicros: left(100 * cost)})
	code, parsed := p3CreateWith(f, k, "to-start")
	if code != http.StatusOK {
		t.Fatalf("create: %d %v", code, parsed)
	}
	sbx, _ := parsed["id"].(string)
	hdrStop := f.signUserReq(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, k.priv)
	if sc, sb := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, hdrStop); sc != http.StatusOK {
		t.Fatalf("stop: %d %s", sc, sb)
	}
	p4SetVerdict(f, k, false, 888, "acc-boss")
	hdr := f.signUserReq(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, k.priv)
	startCode, raw := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, hdr)
	var started map[string]any
	json.Unmarshal(raw, &started)
	if startCode != http.StatusForbidden || started["error"] != "verdict" {
		t.Fatalf("start against the verdict: %d %v", startCode, started)
	}
	if started["resets_at"] != float64(888) {
		t.Fatalf("the start's refusal = %v, want resets_at 888", started)
	}
}

func TestP4AnAccountThatPaysForItselfAnswersAsBeforeAndTheFourFields(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	k := p3AddKey(f, "acc-view", "acc-view", "owner", Scope{Kind: "account", ID: "acc-view", LeftMicros: left(1_000_000_000)})
	hdr := f.signUserReq(t, http.MethodGet, "/v1/account", nil, k.priv)
	code, raw := f.call(t, http.MethodGet, "/v1/account", nil, hdr)
	if code != http.StatusOK {
		t.Fatalf("view: %d %s", code, raw)
	}
	before := map[string]any{
		"account_id":            "acc-view",
		"principal_id":          "pr-3",
		"key_id":                k.id,
		"key_expires_at":        float64(0),
		"serve":                 true,
		"reason":                "",
		"left_micros":           float64(1_000_000_000),
		"open_orders":           float64(0),
		"running_hourly_micros": float64(0),
		"spent":                 map[string]any{"today_micros": float64(0), "month_micros": float64(0)},
		"sandboxes":             []any{},
	}
	want := map[string]any{}
	for field, value := range before {
		want[field] = value
	}
	want["key_address"] = k.addr
	want["sponsored"] = false
	want["resets_at"] = float64(0)
	want["balance_micros"] = nil
	expected, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, expected) {
		t.Fatalf("an account that pays for itself changed its answer beyond the four new fields:\n%s\n%s", raw, expected)
	}
}
