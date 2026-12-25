package acctbroker

import (
	"context"
	"net/http"
	"testing"
)

// overtaken makes every lookup take four seconds. In the middle of it a newer
// answer about the same payer is stored; what the lookup brings is older.
func overtaken(t *testing.T, f *userFixture, clock *accClock, older Verdict, newer TripleVerdict) {
	t.Helper()
	own := f.accounts.keys[f.addr]
	f.accounts.lookupHook = func(string) (Key, error) {
		clock.to(clock.at.Load() + 2)
		newer.AccountID, newer.PrincipalID, newer.KeyID, newer.RefreshedAt = own.AccountID, own.PrincipalID, own.KeyID, clock.at.Load()
		newer.WrittenAt = newer.RefreshedAt
		if err := f.store.SetTripleVerdict(context.Background(), newer); err != nil {
			t.Error(err)
		}
		clock.to(clock.at.Load() + 2)
		key := own
		key.Verdict, key.Cursor = &older, older.Cursor
		return key, nil
	}
}

func (f *userFixture) storedVerdict(t *testing.T) TripleVerdict {
	t.Helper()
	all, err := f.store.TripleVerdicts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tv := range all {
		if tv.AccountID == "acc-1" {
			return tv
		}
	}
	t.Fatal("nothing is stored about the payer")
	return TripleVerdict{}
}

func TestACreateThatAskedEarlierDoesNotCoverANewerAnswer(t *testing.T) {
	f, _, clock := accFixture(t)
	overtaken(t, f, clock, Verdict{Reason: "no_funds", Cursor: 5}, TripleVerdict{Serve: true, Cursor: 7})
	if code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil); code != http.StatusForbidden {
		t.Fatalf("a create whose own answer is no: %d %s, want 403", code, body)
	}
	if tv := f.storedVerdict(t); !tv.Serve || tv.Cursor != 7 {
		t.Fatalf("stored %+v: the money that came in meanwhile is forgotten", tv)
	}
}

func TestAStartThatAskedEarlierDoesNotCoverANewerAnswer(t *testing.T) {
	f, _, clock := accFixture(t)
	id := f.accCreate(t)
	clock.to(accT0 + 60)
	f.press(t, "stop", id, http.StatusOK)
	clock.to(accT0 + 300)
	enough := Verdict{Serve: true, Cursor: 5, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	overtaken(t, f, clock, enough, TripleVerdict{Reason: "no_funds", Cursor: 7})
	f.press(t, "start", id, http.StatusOK)
	if tv := f.storedVerdict(t); tv.Serve || tv.Reason != "no_funds" || tv.Cursor != 7 {
		t.Fatalf("stored %+v: that the money has run out meanwhile is forgotten", tv)
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
	if err != nil || len(orders) != 1 {
		t.Fatalf("%d orders, %v", len(orders), err)
	}
	if got, want := orders[0].StartedAt, clock.at.Load(); got != want {
		t.Fatalf("started at %d, want %d: the start counts from when it was taken on, not from when the account was asked", got-accT0, want-accT0)
	}
}
