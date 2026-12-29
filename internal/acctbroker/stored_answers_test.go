package acctbroker

import (
	"context"
	"reflect"
	"testing"
)

func leftOf(micros int64) *int64 { return &micros }

func storedVerdict(t *testing.T, f *usageFixture, account string) TripleVerdict {
	t.Helper()
	all, err := f.store.TripleVerdicts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tv := range all {
		if tv.AccountID == account {
			return tv
		}
	}
	t.Fatalf("nothing is stored about %s", account)
	return TripleVerdict{}
}

// Whatever way an answer comes in, what each bound has left and when the answer was stored is kept with it, and a report sees it.
func TestWhatAnAnswerSaysAboutTheMoneyIsKept(t *testing.T) {
	scopes := []Scope{{Kind: "payer", ID: "acc-9", LeftMicros: leftOf(700)}, {Kind: "account", ID: "acc-1"}, {Kind: "key", ID: "key-1", LeftMicros: leftOf(0)}}
	verdict := Verdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, PayerID: "acc-9", Scopes: scopes, Cursor: 9}
	for name, comes := range map[string]func(f *usageFixture, c *p1Client) error{
		"a lookup": func(f *usageFixture, c *p1Client) error {
			c.keys["0xwallet-a"] = Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Products: []string{"sandbox"}, Verdict: &verdict, Cursor: 9}
			return f.br.readPayer(context.Background(), payer{account: "acc-1", principal: "pr-1", key: "key-1", address: "0xwallet-a"})
		},
		"a lookup without a verdict": func(f *usageFixture, c *p1Client) error {
			c.keys["0xwallet-a"] = Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Products: []string{"sandbox"}, Cursor: 9}
			c.verdicts["acc-1/pr-1/key-1"] = verdict
			return f.br.readPayer(context.Background(), payer{account: "acc-1", principal: "pr-1", key: "key-1", address: "0xwallet-a"})
		},
		"a usage report": func(f *usageFixture, c *p1Client) error {
			now := f.br.Now().Unix()
			return f.store.MarkOutboxOutcomes(context.Background(), nil,
				f.br.verdictsOfAnswer([]Verdict{verdict}, []TripleVerdict{{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1"}}, now), now)
		},
		"a create": func(f *usageFixture, c *p1Client) error {
			f.br.seedTripleVerdict(context.Background(), Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1"}, verdict, f.br.Now().Unix())
			return nil
		},
		"a start": func(f *usageFixture, c *p1Client) error {
			now := f.br.Now().Unix()
			_, err := f.store.StartOrder(context.Background(), "ord-1", TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true,
				PayerID: "acc-9", Scopes: scopes, RefreshedAt: now, WrittenAt: now, Cursor: 9}, KeyState{}, "0xwallet-a", "", 0, now)
			return err
		},
	} {
		f, c := p1Fixture(t)
		if err := comes(f, c); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		tv := storedVerdict(t, f, "acc-1")
		if !reflect.DeepEqual(tv.Scopes, scopes) || tv.PayerID != "acc-9" || tv.WrittenAt != f.br.Now().Unix() {
			t.Errorf("%s: stored %+v", name, tv)
		}
		snap, err := f.store.UsageSnapshot(context.Background(), "prov-1", f.br.Now().Unix(), []string{"ord-1"}, []string{"sbx-1"})
		if err != nil {
			t.Fatal(err)
		}
		if st := snap.triples[[3]string{"acc-1", "pr-1", "key-1"}]; !reflect.DeepEqual(st.scopes, scopes) || st.payerID != "acc-9" {
			t.Errorf("%s: a report sees %+v", name, st)
		}
	}
}

func TestWhenAKeyEndsIsKept(t *testing.T) {
	f, c := p1Fixture(t)
	now := f.br.Now().Unix()
	for name, key := range map[string]Key{
		"with an end": {AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Products: []string{"sandbox"}, ExpiresAt: now + 90},
		"without one": {AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Products: []string{"sandbox"}},
	} {
		c.keys["0xwallet-a"] = key
		if err := f.br.readPayer(context.Background(), payer{account: "acc-1", principal: "pr-1", key: "key-1", address: "0xwallet-a"}); err != nil {
			t.Fatal(err)
		}
		snap, err := f.store.UsageSnapshot(context.Background(), "prov-1", now, []string{"ord-1"}, []string{"sbx-1"})
		if err != nil {
			t.Fatal(err)
		}
		if got := snap.keys["key-1"]; got != (storedKey{usable: true, expiresAt: key.ExpiresAt, readAt: now}) {
			t.Errorf("%s: a report sees %+v", name, got)
		}
	}
}
