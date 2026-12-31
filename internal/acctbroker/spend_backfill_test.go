package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

type refusesAll struct{ *stubAccount }

func (refusesAll) ReportUsage(_ context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	out := make([]ItemOutcome, 0, len(items))
	for _, it := range items {
		out = append(out, ItemOutcome{EventID: it.EventID, Outcome: "rejected", Reason: "no"})
	}
	return out, nil, nil
}

func sumsFromScratch(t *testing.T, store *SQLiteStore) int64 {
	t.Helper()
	if _, err := store.db.Exec(`DROP TABLE account_spend`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	return ar5Total(ar5SpendRows(t, store))
}

func TestTheFirstSumsLeaveOutWhatTheAccountRefused(t *testing.T) {
	for name, c := range map[string]struct {
		account AccountClient
		refused bool
	}{
		"refused": {refusesAll{&stubAccount{}}, true},
		"charged": {&stubAccount{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUsageFixture(t)
			f.br.Accounts = c.account
			if _, _, code, _ := f.report(t, nil); code != 200 {
				t.Fatalf("report: %d", code)
			}
			if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
				t.Fatal(err)
			}
			running := ar5Total(ar5SpendRows(t, f.store))
			if c.refused != (running == 0) {
				t.Fatalf("the running sum is %d", running)
			}
			if first := sumsFromScratch(t, f.store); first != running {
				t.Fatalf("counted from the stored minutes %d were spent, the running sum says %d", first, running)
			}
		})
	}
}

func TestTheFirstSumsOfManyAccounts(t *testing.T) {
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0)
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	const accounts, days = 400, 28
	for a := range accounts {
		for d := range days {
			account := fmt.Sprintf("acc-%d", a)
			items, _ := json.Marshal([]AccountItem{{EventID: fmt.Sprintf("e-%d-%d", a, d), AccountID: account, AmountMicros: 1}})
			if _, err := tx.Exec(`INSERT INTO usage_windows (provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at,charged)
				VALUES ('p',?,?,'{}','{}',?,1,1)`, "sbx-"+account, first.AddDate(0, 0, d).Unix(), items); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := sumsFromScratch(t, store); got != accounts*days {
		t.Fatalf("%d accounts on %d days: the sum is %d", accounts, days, got)
	}
	for account, spent := range ar5SpendRows(t, store) {
		if len(spent) != days {
			t.Fatalf("%s has sums of %d days", account, len(spent))
		}
	}
}
