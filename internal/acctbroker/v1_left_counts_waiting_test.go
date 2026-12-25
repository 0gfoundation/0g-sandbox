package acctbroker

import (
	"encoding/json"
	"net/http"
	"testing"
)

func v1WaitingRow(t *testing.T, f *userFixture, sandbox, account, principal, key string, micros int64) {
	t.Helper()
	if _, err := f.store.db.Exec(`INSERT INTO account_outbox
		(provider_app_id,sandbox_id,window_start,account_id,principal_id,key_id,micros,items_json,created_at)
		VALUES ('prov-1',?,1800000000-60,?,?,?,?,'[]',1800000000)`, sandbox, account, principal, key, micros); err != nil {
		t.Fatal(err)
	}
}

func TestV1TheAccountPageCountsWhatWaits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		account string
		role    string
		payer   string
		scopes  []Scope
		waits   int64
		want    int64
	}{
		{"own account", "acc-own", "owner", "self", []Scope{
			{Kind: "payer", ID: "acc-own", LeftMicros: left(1_000_000_000)},
			{Kind: "account", ID: "acc-own", LeftMicros: left(1_000_000_000)},
		}, 250_000, 999_750_000},
		{"a member with a budget of his own", "acc-mem", "member", "self", []Scope{
			{Kind: "payer", ID: "acc-mem", LeftMicros: left(3000)},
			{Kind: "principal", ID: "pr-3", LeftMicros: left(600_000)},
		}, 30_000, 570_000},
		{"a sponsored account keeps the payer's scope unseen", "acc-spon", "member", "acc-boss", []Scope{
			{Kind: "payer", ID: "acc-boss", LeftMicros: left(3000)},
			{Kind: "account", ID: "acc-spon", LeftMicros: left(500_000)},
		}, 25_000, 475_000},
		{"a payer scope without an id is the account itself", "acc-noid", "owner", "self", []Scope{
			{Kind: "payer", LeftMicros: left(700_000)},
		}, 40_000, 660_000},
		{"more waiting than left gives zero", "acc-over", "owner", "self", []Scope{
			{Kind: "payer", ID: "acc-over", LeftMicros: left(100_000)},
		}, 250_000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			account := tc.account
			payer := tc.payer
			if payer == "self" {
				payer = account
			}
			k := p3AddKey(f, account, payer, tc.role, tc.scopes...)
			v1WaitingRow(t, f, "sbx-wait", account, "pr-3", k.id, tc.waits)
			code, parsed := p3AccountView(f, k)
			if code != http.StatusOK {
				t.Fatalf("the page: %d %v", code, parsed)
			}
			if parsed["left_micros"] != float64(tc.want) {
				t.Fatalf("left_micros = %v, want %d with %d waiting", parsed["left_micros"], tc.want, tc.waits)
			}
		})
	}
}

func TestV1AKeysOwnLimitCountsOnlyWhatThatKeySpent(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	k := p3AddKey(f, "acc-key", "acc-key", "member")
	v := f.accounts.verdicts["acc-key/pr-3/"+k.id]
	v.Scopes = []Scope{{Kind: "key", ID: k.id, LeftMicros: left(500_000)}}
	f.accounts.verdicts["acc-key/pr-3/"+k.id] = v
	v1WaitingRow(t, f, "sbx-mine", "acc-key", "pr-3", k.id, 20_000)
	v1WaitingRow(t, f, "sbx-other", "acc-key", "pr-3", "another-key", 70_000)
	code, parsed := p3AccountView(f, k)
	if code != http.StatusOK || parsed["left_micros"] != float64(480_000) {
		t.Fatalf("the page: %d, left %v, want 480000: 20000 of this key wait and 70000 of another", code, parsed["left_micros"])
	}
}

func TestV1ThePagesNumberEqualsTheRefusedCreatesLeft(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	k := p3AddKey(f, "acc-par", "acc-par", "owner",
		Scope{Kind: "payer", ID: "acc-par", LeftMicros: left(630)})
	v1WaitingRow(t, f, "sbx-par", "acc-par", "pr-3", k.id, 600)
	code, parsed := p3AccountView(f, k)
	if code != http.StatusOK {
		t.Fatalf("the page: %d %v", code, parsed)
	}
	if parsed["left_micros"] != float64(30) {
		t.Fatalf("the page says %v, want 30", parsed["left_micros"])
	}
	code2, parsed2 := p3CreateWith(f, k, "refused")
	if code2 != http.StatusForbidden || parsed2["error"] != "insufficient_balance" {
		t.Fatalf("the create: %d %v", code2, parsed2)
	}
	if parsed2["left_micros"] != parsed["left_micros"] {
		t.Fatalf("the create goes by %v while the page says %v", parsed2["left_micros"], parsed["left_micros"])
	}
}

func TestV1ASumThatCannotBeReadAnswersInternalError(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	k := p3AddKey(f, "acc-x", "acc-x", "owner", Scope{Kind: "payer", ID: "acc-x", LeftMicros: left(1000)})
	f.br.Store = &w2FailingSumsStore{SQLiteStore: f.store}
	code, parsed := p3AccountView(f, k)
	if code != http.StatusInternalServerError || parsed["error"] != "internal_error" {
		t.Fatalf("the page: %d %v", code, parsed)
	}
}

func TestV1TheShortAnswerOfAnAppCountsWhatWaits(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "account")
	v := f.accounts.verdicts["acc-1/pr-1/"+f.addr]
	v.Scopes = []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(800_000)}}
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = v
	v1WaitingRow(t, f, "sbx-app", "acc-1", "pr-1", f.addr, 80_000)
	hdr := g2Sign(t, f, http.MethodGet, "/v1/account?on_behalf_of="+f.addr, nil, appKey, "", nil)
	code, raw := g2Call(t, f, http.MethodGet, "/v1/account?on_behalf_of="+f.addr, nil, hdr)
	if code != http.StatusOK {
		t.Fatalf("the short answer: %d %s", code, raw)
	}
	var parsed map[string]any
	json.Unmarshal(raw, &parsed)
	if parsed["left_micros"] != float64(720_000) {
		t.Fatalf("left_micros = %v, want 720000 with 80000 waiting", parsed["left_micros"])
	}
}

func TestV1ThePageReadsTheSumsOnceMoreAndNothingElse(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	k := p3AddKey(f, "acc-q", "acc-q", "owner", Scope{Kind: "account", ID: "acc-q"})
	code, _ := p3AccountView(f, k)
	if code != http.StatusOK {
		t.Fatalf("the page: %d", code)
	}
	f.store.QueryCountReset()
	p3AccountView(f, k)
	without := f.store.QueryCount()
	v := f.accounts.verdicts["acc-q/pr-3/"+k.id]
	v.Scopes = []Scope{{Kind: "account", ID: "acc-q", LeftMicros: left(1000)}}
	f.accounts.verdicts["acc-q/pr-3/"+k.id] = v
	f.store.QueryCountReset()
	p3AccountView(f, k)
	with := f.store.QueryCount()
	if with-without != 1 {
		t.Fatalf("a page with limits makes %d statements more than one without, want exactly the one that reads the sums", with-without)
	}
}
