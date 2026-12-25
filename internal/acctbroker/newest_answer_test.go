package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

func n1Triple(t *testing.T, f *usageFixture) (serve bool, begun int64, written int64, cursor int64) {
	t.Helper()
	var sv int64
	if err := f.store.db.QueryRow(`SELECT serve, refreshed_at, written_at, cursor FROM triple_verdicts
		WHERE account_id='acc-1' AND principal_id='pr-1' AND key_id='key-1'`).Scan(&sv, &begun, &written, &cursor); err != nil {
		t.Fatal(err)
	}
	return sv != 0, begun, written, cursor
}

func n1Key(t *testing.T, f *usageFixture) (usable bool, begun int64, written int64, cursor int64, marked int64, ok bool) {
	t.Helper()
	var u int64
	err := f.store.db.QueryRow(`SELECT usable, refreshed_at, written_at, cursor, marked_at FROM key_states WHERE key_id='key-1'`).
		Scan(&u, &begun, &written, &cursor, &marked)
	if errors.Is(err, errNoRow) {
		return false, 0, 0, 0, 0, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return u != 0, begun, written, cursor, marked, true
}

var errNoRow = errors.New("no row")

func verdictSeed(begun, written int64, cursor int64) TripleVerdict {
	return TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		Serve: true, Reason: "serve", RefreshedAt: begun, WrittenAt: written, Cursor: cursor}
}

func seedKey(t *testing.T, f *usageFixture, cursor int64) {
	t.Helper()
	if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: "key-1", Usable: true,
		BegunAt: 1000, WrittenAt: 1010, Cursor: cursor}); err != nil {
		t.Fatal(err)
	}
}

func TestNewestVerdictAnswerIsKept(t *testing.T) {
	cases := []struct {
		name   string
		seed   TripleVerdict
		begun  int64
		cursor int64
		keep   bool
	}{
		{"begun after the stored was written replaces", verdictSeed(1000, 1010, 5), 1011, 0, false},
		{"begun after the stored was written replaces a smaller cursor too", verdictSeed(1000, 1010, 5), 1011, 4, false},
		{"a larger cursor replaces", verdictSeed(1000, 1010, 5), 999, 6, false},
		{"an equal cursor begun later replaces", verdictSeed(1000, 1010, 5), 1001, 5, false},
		{"an equal cursor in the same second replaces by arrival", verdictSeed(1000, 1010, 5), 1000, 5, false},
		{"a smaller cursor is thrown away", verdictSeed(1000, 1010, 5), 999, 4, true},
		{"begun in the same second as the writing does not replace", verdictSeed(1000, 1010, 5), 1010, 4, true},
		{"an equal cursor begun earlier is thrown away", verdictSeed(1000, 1010, 5), 999, 5, true},
		{"no cursor on either side, begun the same second, replaces by arrival", verdictSeed(1000, 1010, 0), 1000, 0, false},
		{"no cursor on either side, begun earlier, is thrown away", verdictSeed(1000, 1010, 0), 999, 0, true},
		{"after a restore a begun later replaces a bigger cursor", TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
			Serve: true, RefreshedAt: 1000, WrittenAt: 1010, Cursor: 500}, 1011, 3, false},
		{"no cursor on a stored answer with one, under way together, is thrown away", TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
			Serve: true, RefreshedAt: 1000, WrittenAt: 1010, Cursor: 100}, 999, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := p1Fixture(t)
			if err := f.store.SetTripleVerdict(context.Background(), tc.seed); err != nil {
				t.Fatal(err)
			}
			late := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
				Serve: false, Reason: "no_funds", RefreshedAt: tc.begun, WrittenAt: tc.begun + 1, Cursor: tc.cursor}
			if err := f.store.SetTripleVerdict(context.Background(), late); err != nil {
				t.Fatal(err)
			}
			serve, _, _, cursor := n1Triple(t, f)
			if tc.keep {
				if !serve || cursor != tc.seed.Cursor {
					t.Fatalf("the stored answer was replaced by an old one: serve=%v cursor=%d", serve, cursor)
				}
			} else if serve || cursor != tc.cursor {
				t.Fatalf("the newer answer did not replace: serve=%v cursor=%d", serve, cursor)
			}
		})
	}
}

func TestNewestKeyAnswerIsKept(t *testing.T) {
	seedCursor := func(cursor int64) KeyState {
		return KeyState{KeyID: "key-1", Usable: true, BegunAt: 1000, WrittenAt: 1010, Cursor: cursor}
	}
	cases := []struct {
		name   string
		seed   KeyState
		begun  int64
		cursor int64
		keep   bool
	}{
		{"begun after the stored was written replaces", seedCursor(5), 1011, 0, false},
		{"begun after the stored was written replaces a smaller cursor too", seedCursor(5), 1011, 4, false},
		{"a larger cursor replaces", seedCursor(5), 999, 6, false},
		{"an equal cursor begun later replaces", seedCursor(5), 1001, 5, false},
		{"an equal cursor in the same second replaces by arrival", seedCursor(5), 1000, 5, false},
		{"a smaller cursor is thrown away", seedCursor(5), 999, 4, true},
		{"begun in the same second as the writing does not replace", seedCursor(5), 1010, 4, true},
		{"an equal cursor begun earlier is thrown away", seedCursor(5), 999, 5, true},
		{"no cursor on either side, begun the same second, replaces by arrival", seedCursor(0), 1000, 0, false},
		{"no cursor on either side, begun earlier, is thrown away", seedCursor(0), 999, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := p1Fixture(t)
			if err := f.store.SetKeyState(context.Background(), tc.seed); err != nil {
				t.Fatal(err)
			}
			if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: "key-1", Usable: false,
				BegunAt: tc.begun, WrittenAt: tc.begun + 1, Cursor: tc.cursor}); err != nil {
				t.Fatal(err)
			}
			usable, _, _, cursor, _, _ := n1Key(t, f)
			if tc.keep && (!usable || cursor != tc.seed.Cursor) {
				t.Fatalf("the stored key answer was replaced by an old one: usable=%v cursor=%d", usable, cursor)
			}
			if !tc.keep && (usable || cursor != tc.cursor) {
				t.Fatalf("the newer key answer did not replace: usable=%v cursor=%d", usable, cursor)
			}
		})
	}
}

func TestAnAnswerThrownAwayForItsCursorMarksTheKey(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stored, new int64
	}{
		{"a 404 against a stored answer with a cursor", 5, 0},
		{"a stored 404 against an answer with a cursor", 0, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := p1Fixture(t)
			if err := f.store.SetTripleVerdict(context.Background(), verdictSeed(1000, 1010, tc.stored)); err != nil {
				t.Fatal(err)
			}
			seedKey(t, f, 5)
			late := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
				Serve: false, Reason: "no_funds", RefreshedAt: 999, WrittenAt: 1012, Cursor: tc.new}
			if err := f.store.SetTripleVerdict(context.Background(), late); err != nil {
				t.Fatal(err)
			}
			if serve, _, _, cursor := n1Triple(t, f); !serve || cursor != tc.stored {
				t.Fatalf("the verdict was replaced although the two were under way together: serve=%v cursor=%d", serve, cursor)
			}
			_, _, _, _, marked, ok := n1Key(t, f)
			if !ok || marked != 1012 {
				t.Fatalf("a thrown-away answer left the key marked_at=%d ok=%v, want 1012", marked, ok)
			}
			if err := f.store.SetTripleVerdict(context.Background(), late); err != nil {
				t.Fatal(err)
			}
			if _, _, _, _, marked, _ := n1Key(t, f); marked != 1012 {
				t.Fatalf("the mark was moved later: marked_at=%d", marked)
			}
		})
	}
}

func TestAThrownAwayKeyAnswerMarksTheKey(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stored int64
		late   KeyState
	}{
		{"a 404 against a stored answer with a cursor", 5, KeyState{KeyID: "key-1", Usable: false, BegunAt: 999, WrittenAt: 1012, Cursor: 0}},
		{"an answer with a cursor against a stored 404", 0, KeyState{KeyID: "key-1", Usable: false, BegunAt: 999, WrittenAt: 1012, Cursor: 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := p1Fixture(t)
			seedKey(t, f, tc.stored)
			if err := f.store.SetKeyState(context.Background(), tc.late); err != nil {
				t.Fatal(err)
			}
			usable, _, _, cursor, marked, _ := n1Key(t, f)
			if !usable || cursor != tc.stored {
				t.Fatalf("the key was replaced although the two were under way together: usable=%v cursor=%d", usable, cursor)
			}
			if marked != 1012 {
				t.Fatalf("a thrown-away answer left the key marked_at=%d, want 1012", marked)
			}
		})
	}
}

func TestA404InTheSameSecondIsThrownAwayAndTheKeyIsMarked(t *testing.T) {
	f, _ := p1Fixture(t)
	seedKey(t, f, 5)
	clock := &clockBox{t: time.Unix(1010, 0)}
	f.br.Now = clock.Now
	p := payer{account: "acc-1", principal: "pr-1", key: "key-1", address: "0xwallet-gone"}
	if err := f.br.readPayer(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	usable, _, _, cursor, marked, _ := n1Key(t, f)
	if !usable || cursor != 5 {
		t.Fatalf("the 404 replaced the stored answer: usable=%v cursor=%d", usable, cursor)
	}
	if marked != 1010 {
		t.Fatalf("the 404 left the key marked_at=%d, want 1010", marked)
	}
}

func TestAMarkIsNotSetByASmallerCursor(t *testing.T) {
	f, _ := p1Fixture(t)
	seedKey(t, f, 5)
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1",
		KeyID: "key-1", Serve: true, RefreshedAt: 999, WrittenAt: 1020, Cursor: 4}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, marked, _ := n1Key(t, f); marked != 0 {
		t.Fatalf("a same-time answer with a smaller cursor marked the key: %d", marked)
	}
}

type n1Hooks struct {
	lookup func(address string) (Key, error)
	report func(items []UsageItemReport) ([]ItemOutcome, []Verdict, error)
}

func (a *n1Hooks) LookupKey(ctx context.Context, address string) (Key, error) {
	return a.lookup(address)
}
func (a *n1Hooks) Verdict(ctx context.Context, _, _, _ string) (Verdict, error) {
	return Verdict{}, errors.New("not asked here")
}
func (a *n1Hooks) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return nil, errors.New("not asked here")
}
func (a *n1Hooks) ReportUsage(_ context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return a.report(items)
}
func (a *n1Hooks) Feed(_ context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, cursor, nil
}
func (a *n1Hooks) ReclaimCheck(context.Context, string) (bool, error) { return false, nil }

func TestTwoAnswersThatCrossKeepTheNewerOne(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		newServe, oldServe   bool
		newReason, oldReason string
	}{
		{"the customer has just paid", true, false, "", "no_funds"},
		{"the customer has just run out", false, true, "no_funds", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := p1Fixture(t)
			clock := &clockBox{t: time.Unix(1800000000, 0)}
			f.br.Now = clock.Now
			p1Wallet(t, f, "ord-1", "0xwallet-a")
			if _, err := f.store.db.Exec(`DELETE FROM orders WHERE id='ord-2'`); err != nil {
				t.Fatal(err)
			}
			reportIn, reportGo := make(chan bool), make(chan bool)
			lookupIn, lookupGo := make(chan bool), make(chan bool)
			c := &n1Hooks{
				report: func(items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
					reportIn <- true
					<-reportGo
					var out []ItemOutcome
					for _, it := range items {
						out = append(out, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
					}
					return out, []Verdict{{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", PayerID: "acc-1",
						Serve: tc.newServe, Reason: tc.newReason, Cursor: 105}}, nil
				},
				lookup: func(string) (Key, error) {
					lookupIn <- true
					<-lookupGo
					return Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Products: []string{"sandbox"},
						Cursor: 101, Verdict: &Verdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
							Serve: tc.oldServe, Reason: tc.oldReason, Cursor: 101}}, nil
				},
			}
			f.br.Accounts = c
			m2Report(t, f.br, 1800000000-60, 60)
			var wg sync.WaitGroup
			clock.advance(10 * time.Second)
			wg.Add(1)
			go func() { defer wg.Done(); f.br.DrainOutbox(context.Background(), 1000) }()
			<-reportIn
			clock.advance(time.Second)
			lookupDone := make(chan bool)
			go func() { f.br.RefreshOpenOrderTriples(context.Background()); close(lookupDone) }()
			<-lookupIn
			clock.advance(4 * time.Second)
			reportGo <- true
			wg.Wait()
			if serve, begun, _, cursor := n1Triple(t, f); serve != tc.newServe || cursor != 105 || begun != 1800000010 {
				t.Fatalf("after the report's answer: serve=%v begun=%d cursor=%d, want the report's (begun :10)", serve, begun, cursor)
			}
			clock.advance(time.Second)
			lookupGo <- true
			<-lookupDone
			serve, begun, _, cursor := n1Triple(t, f)
			if serve != tc.newServe || begun != 1800000010 || cursor != 105 {
				t.Fatalf("the older lookup answer won over the newer report: serve=%v begun=%d cursor=%d", serve, begun, cursor)
			}
			clock.advance(44 * time.Second)
			raw, _ := json.Marshal(map[string]any{"window_start": 1800000000, "window_end": 1800000060,
				"items": []map[string]any{
					{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
						"run_secs": 1, "present": true, "closed": false}}})
			_, _, answers, _, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
			if err != nil {
				t.Fatal(err)
			}
			want := "stop"
			if tc.newServe {
				want = "continue"
			}
			if got := answers["sbx-1"].Verdict; got != want {
				t.Fatalf("the provider is told %q, want %q", got, want)
			}
		})
	}
}
