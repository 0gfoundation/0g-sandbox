package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// A minute whose cpu and mem were taken while its disk still waits for a price.
func partlyWaitingMinute(t *testing.T) (r *resendFixture, clock *clockBox, ws int64, bySKU map[string]AccountItem) {
	t.Helper()
	r = newResendFixture(t)
	clock = &clockBox{t: time.Unix(1800000000, 0)}
	r.br.Now = clock.Now
	r.br.MaxItemAge = 7 * 86400
	ws = clock.Now().Unix()
	clock.advance(70 * time.Second)
	bySKU = map[string]AccountItem{}
	for _, it := range r.reportMinute(t, ws) {
		bySKU[it.SKU] = it
	}
	r.client.ForceRefusal(bySKU["disk"].EventID, "unknown_sku")
	r.drain(t)
	if got := r.waitingMicros(t); got != bySKU["disk"].AmountMicros {
		t.Fatalf("%d micros wait before the resend, want the disk's %d", got, bySKU["disk"].AmountMicros)
	}
	return r, clock, ws, bySKU
}

func (r *resendFixture) drain(t *testing.T) {
	t.Helper()
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
}

func (r *resendFixture) waitingMicros(t *testing.T) int64 {
	t.Helper()
	waiting, err := r.store.WaitingChargesByTriple(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var sum int64
	for _, w := range waiting {
		sum += w.Micros
	}
	return sum
}

func (r *resendFixture) resendSince(t *testing.T, since int64) int {
	t.Helper()
	rec := r.adminResend(t, r.adminKey, []byte(fmt.Sprintf(`{"since":%d,"reason":"restored"}`, since)))
	minutes, _ := r.minutesAnswer(t, rec)
	return minutes
}

func (r *resendFixture) windowOutcome(t *testing.T, ws int64) (charged bool, taken, refused []string) {
	t.Helper()
	var chargedInt int64
	var takenJSON, refusedJSON []byte
	if err := r.store.db.QueryRow(`SELECT charged, taken_items, refused_items FROM usage_windows
		WHERE provider_app_id='prov-1' AND sandbox_id='sbx-r3' AND window_start=?`, ws).Scan(&chargedInt, &takenJSON, &refusedJSON); err != nil {
		t.Fatal(err)
	}
	var items []takenItem
	if err := json.Unmarshal(takenJSON, &items); err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		taken = append(taken, it.E)
	}
	if err := json.Unmarshal(refusedJSON, &refused); err != nil {
		t.Fatal(err)
	}
	return chargedInt == 1, taken, refused
}

func TestAResendLeavesWhatWaitsWaiting(t *testing.T) {
	r, clock, ws, bySKU := partlyWaitingMinute(t)
	disk := bySKU["disk"].AmountMicros
	spent := r.spentOfMonth(t)
	since := clock.Now().Unix()
	clock.advance(time.Minute)
	r.client.ForgetEverything()
	if n := r.resendSince(t, since); n != 1 {
		t.Fatalf("the resend made %d minutes wait again, want the one", n)
	}
	if got := r.waitingMicros(t); got != disk {
		t.Fatalf("%d micros wait after the resend, want the disk's %d: it was never charged", got, disk)
	}
	if w, err := r.store.PendingOutboxWaiting(context.Background()); err != nil || w.Minutes != 1 {
		t.Fatalf("%d minutes count as waiting (%v), want the one whose disk waits", w.Minutes, err)
	}
	r.drain(t)
	calls := r.client.Calls()
	if len(calls) != 1 || len(calls[0]) != 3 {
		t.Fatalf("the first pass after the resend made %d calls, want one with all three items", len(calls))
	}
	if got := r.waitingMicros(t); got != disk {
		t.Fatalf("%d micros wait after the settled items went out again, want the disk's %d", got, disk)
	}
	r.client.mu.Lock()
	delete(r.client.refused, bySKU["disk"].EventID)
	r.client.mu.Unlock()
	clock.advance(11 * time.Minute)
	r.drain(t)
	if calls = r.client.Calls(); len(calls) != 2 || len(calls[1]) != 1 {
		t.Fatalf("%d calls in all, want a second one with the disk alone", len(calls))
	}
	if got := r.waitingMicros(t); got != 0 {
		t.Fatalf("%d micros still wait after the disk was taken", got)
	}
	charged, taken, refused := r.windowOutcome(t, ws)
	if !charged || len(taken) != 3 || len(refused) != 0 {
		t.Fatalf("the minute says charged=%v taken=%v refused=%v, want all three taken once", charged, taken, refused)
	}
	if got := r.spentOfMonth(t); got != spent {
		t.Fatalf("the month's spend is %d, want %d as before", got, spent)
	}
	r.wantDay(t, clock, spent)
}

// wantDay lets the minutes grow old and be cleaned: the day's total must hold what the month's spend said.
func (r *resendFixture) wantDay(t *testing.T, clock *clockBox, micros int64) {
	t.Helper()
	r.br.UsageKeepDays = 1
	clock.advance(9 * 24 * time.Hour)
	if _, err := r.store.db.Exec(`UPDATE orders SET state='closed', closed_at=1 WHERE id='ord-r3'`); err != nil {
		t.Fatal(err)
	}
	if err := r.br.CleanOldRows(context.Background()); err != nil {
		t.Fatal(err)
	}
	day := r.dayTotals(t)
	if day["prov-1/acc-1/micros"] != micros || day["prov-1/acc-1/minutes"] != 1 {
		t.Fatalf("the day's total is %v, want %d micros in one minute", day, micros)
	}
}

func TestAResendChangesNoTotalWhenTheServiceRefusesWhatItHadTaken(t *testing.T) {
	r, clock, ws, bySKU := partlyWaitingMinute(t)
	spent := r.spentOfMonth(t)
	since := clock.Now().Unix()
	clock.advance(time.Minute)
	r.client.ForgetEverything()
	r.client.ForceRefusal(bySKU["cpu"].EventID, "too_old")
	if n := r.resendSince(t, since); n != 1 {
		t.Fatalf("the resend made %d minutes wait again, want the one", n)
	}
	r.drain(t)
	if got := r.spentOfMonth(t); got != spent {
		t.Fatalf("the month's spend is %d after the resend, want %d: no total changes by it", got, spent)
	}
	if _, taken, refused := r.windowOutcome(t, ws); len(taken) != 2 || len(refused) != 0 {
		t.Fatalf("taken=%v refused=%v, want the two that were taken the first time and nothing refused", taken, refused)
	}
	r.client.mu.Lock()
	delete(r.client.refused, bySKU["disk"].EventID)
	r.client.mu.Unlock()
	clock.advance(11 * time.Minute)
	r.drain(t)
	if calls := r.client.Calls(); len(calls[len(calls)-1]) != 1 {
		t.Fatalf("the last call holds %d items, want the disk alone: the cpu was refused for good this time", len(calls[len(calls)-1]))
	}
	charged, taken, refused := r.windowOutcome(t, ws)
	if !charged || len(taken) != 3 || len(refused) != 0 {
		t.Fatalf("the minute says charged=%v taken=%v refused=%v, want all three taken", charged, taken, refused)
	}
	r.wantDay(t, clock, spent)
}

func TestAnItemThatWaitedThroughAResendCanStillBeRefused(t *testing.T) {
	r, clock, ws, bySKU := partlyWaitingMinute(t)
	spent := r.spentOfMonth(t)
	disk := bySKU["disk"]
	since := clock.Now().Unix()
	clock.advance(time.Minute)
	if n := r.resendSince(t, since); n != 1 {
		t.Fatalf("the resend made %d minutes wait again, want the one", n)
	}
	r.client.ForceRefusal(disk.EventID, "bad_item")
	r.drain(t)
	charged, taken, refused := r.windowOutcome(t, ws)
	if !charged || len(taken) != 2 || len(refused) != 1 || refused[0] != disk.EventID {
		t.Fatalf("the minute says charged=%v taken=%v refused=%v, want the disk refused beside the two taken", charged, taken, refused)
	}
	if got := r.spentOfMonth(t); got != spent-disk.AmountMicros {
		t.Fatalf("the month's spend is %d, want %d without the refused disk", got, spent-disk.AmountMicros)
	}
	if got := r.waitingMicros(t); got != 0 {
		t.Fatalf("%d micros wait after the last item was refused", got)
	}
	r.wantDay(t, clock, spent-disk.AmountMicros)
}

func TestAResendOfAPartlyWaitingMinuteThatNobodyAnswersKeepsWhatWaits(t *testing.T) {
	r, clock, ws, bySKU := partlyWaitingMinute(t)
	disk := bySKU["disk"].AmountMicros
	since := clock.Now().Unix()
	clock.advance(time.Minute)
	for range 2 {
		if n := r.resendSince(t, since); n > 1 {
			t.Fatalf("the resend made %d minutes wait again, want the one", n)
		}
		r.client.mu.Lock()
		r.client.failing = true
		r.client.mu.Unlock()
		_ = r.br.DrainOutbox(context.Background(), 100)
		r.client.mu.Lock()
		r.client.failing = false
		r.client.mu.Unlock()
		if got := r.waitingMicros(t); got != disk {
			t.Fatalf("%d micros wait while nobody answers, want the disk's %d", got, disk)
		}
	}
	clock.advance(11 * time.Minute)
	r.drain(t)
	if got := r.waitingMicros(t); got != disk {
		t.Fatalf("%d micros wait, want the disk's %d", got, disk)
	}
	if _, taken, _ := r.windowOutcome(t, ws); len(taken) != 2 {
		t.Fatalf("taken=%v, want each of the two once", taken)
	}
}

func TestASecondStartChangesNothingInTheDatabasesShape(t *testing.T) {
	path := t.TempDir() + "/again.db"
	shape := func() int64 {
		store, err := OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		if err := store.Migrate(); err != nil {
			t.Fatal(err)
		}
		var version int64
		if err := store.db.QueryRow(`PRAGMA schema_version`).Scan(&version); err != nil {
			t.Fatal(err)
		}
		return version
	}
	first := shape()
	if second := shape(); second != first {
		t.Fatalf("a second start made %d changes to tables and indexes: they are built again at every start", second-first)
	}
}

func TestAStartThatEndedBeforeTheResendsIndexIsMadeUpFor(t *testing.T) {
	r := newResendFixture(t)
	if _, err := r.store.db.Exec(`DROP INDEX usage_windows_taken_since`); err != nil {
		t.Fatal(err)
	}
	if err := r.store.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.ResendUsage(context.Background(), r.br.Now().Unix()-60); err != nil {
		t.Fatalf("the resend after a start that was cut off: %v", err)
	}
}

// midCall runs something while the account service is working on a usage call.
type midCall struct {
	*m3Accounts
	during func()
}

func (a *midCall) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	if during := a.during; during != nil {
		a.during = nil
		during()
	}
	return a.m3Accounts.ReportUsage(ctx, items)
}

func TestAResendDuringTheCallThatSettlesTheRestIsNotForgotten(t *testing.T) {
	r, clock, ws, bySKU := partlyWaitingMinute(t)
	since := clock.Now().Unix()
	r.client.mu.Lock()
	delete(r.client.refused, bySKU["disk"].EventID)
	r.client.mu.Unlock()
	clock.advance(11 * time.Minute)
	r.br.Accounts = &midCall{m3Accounts: r.client, during: func() {
		r.client.ForgetEverything()
		if n, err := r.store.ResendUsage(context.Background(), since); err != nil || n != 1 {
			t.Errorf("the resend during the call made %d minutes wait again (%v), want the one", n, err)
		}
	}}
	r.drain(t)
	if sentAt, _ := r.outboxRow(t, ws); sentAt != 0 {
		t.Fatal("the minute is settled although its cpu and mem were asked for again during the call")
	}
	if got := r.waitingMicros(t); got != 0 {
		t.Fatalf("%d micros wait, want none: the disk was taken and the others had been", got)
	}
	r.drain(t)
	calls := r.client.Calls()
	if len(calls) != 2 || len(calls[1]) != 2 {
		t.Fatalf("%d calls, want a second one with cpu and mem", len(calls))
	}
	if sentAt, _ := r.outboxRow(t, ws); sentAt == 0 {
		t.Fatal("the minute still waits after everything was taken")
	}
	if charged, taken, refused := r.windowOutcome(t, ws); !charged || len(taken) != 3 || len(refused) != 0 {
		t.Fatalf("the minute says charged=%v taken=%v refused=%v, want all three taken once", charged, taken, refused)
	}
}

func TestAMinuteTakenAgainIsThereForTheNextRestoreToo(t *testing.T) {
	r := newResendFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	r.br.Now = clock.Now
	r.br.MaxItemAge = 7 * 86400
	ws := clock.Now().Unix()
	clock.advance(70 * time.Second)
	r.reportMinute(t, ws)
	r.drain(t)
	since := clock.Now().Unix()
	clock.advance(6 * time.Hour)
	r.client.ForgetEverything()
	if n := r.resendSince(t, since); n != 1 {
		t.Fatalf("the first resend made %d minutes wait again, want the one", n)
	}
	second := clock.Now().Unix()
	clock.advance(time.Minute)
	r.drain(t)
	clock.advance(time.Hour)
	r.client.ForgetEverything()
	if n := r.resendSince(t, second); n != 1 {
		t.Fatalf("the second resend made %d minutes wait again, want the one: it was taken after that backup", n)
	}
}
