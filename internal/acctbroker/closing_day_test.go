package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"testing"
	"time"
)

// Ten minutes, the last of them the one that closed the sandbox. A hundred days later the day says
// ten minutes and their sum, and still says so after five more passes.
func TestTheClosingMinuteIsInItsDay(t *testing.T) {
	_, s := k1OpenStore(t)
	old := k1Now - 100*86400
	for i := range 10 {
		k1InsertWindow(t, s, "prov-1", "sbx-c", "acc-1", old+int64(i)*60, k1Settled, [][2]int64{{100, 80}}, i == 9)
	}
	k1AssertCharged(t, s, map[string]k1Totals{"acc-1": {10, 1000, 800}})
	if _, err := s.CleanOldRows(context.Background(), 30, k1Now); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := s.CleanOldRows(context.Background(), 30, k1Now); err != nil {
			t.Fatal(err)
		}
	}
	var minutes, micros int64
	if err := s.db.QueryRow(`SELECT minutes, account_micros FROM usage_days WHERE provider_app_id='prov-1' AND account_id='acc-1'`).Scan(&minutes, &micros); err != nil {
		t.Fatal(err)
	}
	if minutes != 10 || micros != 1000 {
		t.Fatalf("the day holds %d minutes and %d micros, want the ten that were charged, 1000", minutes, micros)
	}
	k1AssertCharged(t, s, map[string]k1Totals{"acc-1": {10, 1000, 800}})
	var rows, items int64
	if err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(item_closed),0) FROM usage_windows WHERE sandbox_id='sbx-c'`).Scan(&rows, &items); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || items != 1 {
		t.Fatalf("%d windows of the sandbox are left, %d of them closing, want the closing row itself", rows, items)
	}
	var kept string
	if err := s.db.QueryRow(`SELECT CAST(account_items AS TEXT) FROM usage_windows WHERE sandbox_id='sbx-c'`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != "[]" {
		t.Fatalf("the closing row keeps %s, want its items taken out once they are in the day", kept)
	}
}

// A closing row with a refused item adds the others.
func TestAClosingRowWithARefusedItemAddsTheOthers(t *testing.T) {
	_, s := k1OpenStore(t)
	old := k1Now - 100*86400
	k1InsertWindow(t, s, "prov-1", "sbx-r", "acc-1", old, k1Settled, [][2]int64{{100, 80}, {50, 40}}, true)
	refused := fmt.Sprintf("sbx-r-%d-%d", old, 50)
	if _, err := s.db.Exec(`UPDATE usage_windows SET refused_items=? WHERE sandbox_id='sbx-r'`, `["`+refused+`"]`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CleanOldRows(context.Background(), 30, k1Now); err != nil {
		t.Fatal(err)
	}
	var minutes, micros int64
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(minutes),0), COALESCE(SUM(account_micros),0) FROM usage_days WHERE account_id='acc-1'`).Scan(&minutes, &micros); err != nil {
		t.Fatal(err)
	}
	if minutes != 1 || micros != 100 {
		t.Fatalf("the day holds %d minutes and %d micros, want the taken item alone, 100", minutes, micros)
	}
	k1AssertCharged(t, s, map[string]k1Totals{"acc-1": {1, 100, 80}})
}

// A closing row whose item still waits is left alone.
func TestAClosingRowWhoseItemStillWaitsIsLeftAlone(t *testing.T) {
	_, s := k1OpenStore(t)
	old := k1Now - 100*86400
	k1InsertWindow(t, s, "prov-1", "sbx-w", "acc-1", old, k1Pending, [][2]int64{{100, 80}}, true)
	if _, err := s.CleanOldRows(context.Background(), 30, k1Now); err != nil {
		t.Fatal(err)
	}
	var minutes int64
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(minutes),0) FROM usage_days WHERE account_id='acc-1'`).Scan(&minutes); err != nil {
		t.Fatal(err)
	}
	if minutes != 0 {
		t.Fatalf("a closing row whose item still waits added %d minutes to its day", minutes)
	}
	var kept string
	if err := s.db.QueryRow(`SELECT CAST(account_items AS TEXT) FROM usage_windows WHERE sandbox_id='sbx-w'`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept == "[]" || kept == "" {
		t.Fatalf("a closing row whose item still waits lost its items: %q", kept)
	}
	var waiting int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM account_outbox WHERE sandbox_id='sbx-w' AND sent_at=0`).Scan(&waiting); err != nil || waiting != 1 {
		t.Fatalf("the waiting outbox row of the closing minute is gone: %d (%v)", waiting, err)
	}
}

// A report that closes the sandbox again is answered as today, also after the day has taken the
// items of the closing row.
func TestASecondClosingReportIsAnsweredAsTodayAfterTheDayTookItsItems(t *testing.T) {
	f := newUsageFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = clock.Now
	f.br.MaxItemAge = 7 * 86400
	f.br.Accounts = newCapAccounts(1<<40, 1<<40)
	f.br.SetAlerter(&recordingAlerter{})
	report := func(ws int64, closed bool) (int, map[string]ItemAnswer) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"window_start": ws, "window_end": ws + 60, "items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": closed}}})
		code, _, answers, items, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
		if err != nil || code != 200 {
			t.Fatalf("the closing report of %d: %d %v", ws, code, err)
		}
		if len(items) != 0 && !closed {
			t.Fatalf("the report of %d was billed: %+v", ws, items)
		}
		return code, answers
	}
	ws := clock.Now().Unix() - 120
	code, answers := report(ws, true)
	if code != 200 || answers["sbx-1"].Verdict != "continue" {
		t.Fatalf("the closing report was answered %+v", answers["sbx-1"])
	}
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	clock.advance(40 * 24 * time.Hour)
	f.br.UsageKeepDays = 30
	if err := f.br.CleanOldRows(context.Background()); err != nil {
		t.Fatal(err)
	}
	var kept string
	if err := f.store.db.QueryRow(`SELECT CAST(account_items AS TEXT) FROM usage_windows WHERE sandbox_id='sbx-1'`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != "[]" {
		t.Fatalf("the closing row still holds its items after the pass: %s", kept)
	}
	code2, answers2 := report(clock.Now().Unix()-60, true)
	if code2 != 200 {
		t.Fatalf("the second closing report: %d", code2)
	}
	if answers2["sbx-1"] != (ItemAnswer{Verdict: "stop", Reason: "order_closed"}) {
		t.Fatalf("the second closing report answered %+v, want stop order_closed as today", answers2["sbx-1"])
	}
	var rows int64
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM account_outbox WHERE window_start=?`, clock.Now().Unix()-60).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("the second closing report left %d outbox rows, want none", rows)
	}
}

// The pass that takes a closing row into its day is one transaction: killed between any two of its
// statements, the day either has the minute with its amounts or the row still has its items, never
// both and never neither.
func TestTheClosingMinuteSurvivesAKillBetweenEveryStatement(t *testing.T) {
	const keepDays = 30
	oldBatch := cleanBatchRows
	cleanBatchRows = 5
	t.Cleanup(func() { cleanBatchRows = oldBatch })
	fill := func(t *testing.T) (*SQLiteStore, map[string]k1Totals) {
		_, s := k1OpenStore(t)
		rng := rand.New(rand.NewSource(47))
		charged := map[string]k1Totals{}
		for i := 0; i < 30; i++ {
			acc := fmt.Sprintf("acc-%d", i%3)
			ws := k1Now - int64(rng.Intn(60*24*60))*60
			amt := [][2]int64{{int64(rng.Intn(5000)) + 1, int64(rng.Intn(4000))}}
			status := []k1Status{k1Pending, k1Settled, k1Settled, k1Settled}[rng.Intn(4)]
			closing := rng.Intn(3) == 0
			k1InsertWindow(t, s, "prov-1", fmt.Sprintf("sbx-k-%02d", i), acc, ws, status, amt, closing)
			if status == k1Settled {
				tt := charged[acc]
				charged[acc] = k1Totals{tt.minutes + 1, tt.accountMicros + amt[0][0], tt.providerMicros + amt[0][1]}
			}
		}
		return s, charged
	}
	steps, seenLeft := 0, map[string]bool{}
	for k := 1; ; k++ {
		s, charged := fill(t)
		at := 0
		s.cleanHook = func() error {
			if at++; at == k {
				return errK1Killed
			}
			return nil
		}
		_, err := s.CleanOldRows(context.Background(), keepDays, k1Now)
		k1AssertCharged(t, s, charged)
		var withItems int64
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM usage_windows WHERE item_closed=1 AND length(account_items)>2
			AND window_start<? AND NOT EXISTS (SELECT 1 FROM account_outbox o WHERE o.provider_app_id=usage_windows.provider_app_id
				AND o.sandbox_id=usage_windows.sandbox_id AND o.window_start=usage_windows.window_start AND o.sent_at=0 AND o.never_resend=0)`,
			k1Now-keepDays*86400).Scan(&withItems); err != nil {
			t.Fatal(err)
		}
		seenLeft[fmt.Sprintf("%d", withItems)] = true
		if err == nil {
			steps = k - 1
			break
		}
		if !errors.Is(err, errK1Killed) {
			t.Fatalf("killed at step %d: %v", k, err)
		}
		s.cleanHook = nil
		if _, err := s.CleanOldRows(context.Background(), keepDays, k1Now); err != nil {
			t.Fatal(err)
		}
		k1AssertCharged(t, s, charged)
	}
	if steps < 20 || len(seenLeft) < 2 || !seenLeft["0"] {
		t.Fatalf("the pass was killed at %d steps and left the closing rows as %v: the kill does not reach its later steps, or no pass ended with every closing row of age in its day", steps, seenLeft)
	}
}
