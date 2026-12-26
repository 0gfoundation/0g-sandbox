package acctbroker

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestASecondRestoreSendsTheWholeMinuteAgain(t *testing.T) {
	r := newResendFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	r.br.Now = clock.Now
	r.br.MaxItemAge = 7 * 86400
	ws := clock.Now().Unix()
	clock.advance(70 * time.Second)
	bySKU := map[string]AccountItem{}
	var total int64
	for _, it := range r.reportMinute(t, ws) {
		bySKU[it.SKU] = it
		total += it.AmountMicros
	}
	start := r.client.Balance("acc-1")
	r.drain(t)
	if got := start - r.client.Balance("acc-1"); got != total {
		t.Fatalf("%d micros charged at first, want %d", got, total)
	}
	spent := r.spentOfMonth(t)
	since := clock.Now().Unix()

	clock.advance(time.Minute)
	r.client.ForgetEverything()
	r.client.ForceRefusal(bySKU["disk"].EventID, "unknown_sku")
	if n := r.resendSince(t, since); n != 1 {
		t.Fatalf("the first resend made %d minutes wait again, want the one", n)
	}
	r.drain(t)
	if got := start - r.client.Balance("acc-1"); got != total-bySKU["disk"].AmountMicros {
		t.Fatalf("%d micros charged after the first resend, want all but the disk's", got)
	}

	clock.advance(time.Minute)
	r.client.ForgetEverything()
	if n := r.resendSince(t, since); n != 1 {
		t.Fatalf("the second resend made %d minutes wait again, want the one whose cpu and mem are lost once more", n)
	}
	r.drain(t)
	r.client.mu.Lock()
	delete(r.client.refused, bySKU["disk"].EventID)
	r.client.mu.Unlock()
	clock.advance(11 * time.Minute)
	r.drain(t)
	if got := start - r.client.Balance("acc-1"); got != total {
		t.Fatalf("%d micros charged after the second restore, want %d", got, total)
	}
	if got := r.waitingMicros(t); got != 0 {
		t.Fatalf("%d micros wait, want none: all of it was charged before the restores", got)
	}
	if got := r.spentOfMonth(t); got != spent {
		t.Fatalf("the month's spend is %d, want %d as before", got, spent)
	}
	r.wantDay(t, clock, spent)
}

func TestAResendTakesEveryMinuteOnceWhileThePassesGoOn(t *testing.T) {
	old := resendBatchRows
	resendBatchRows = 2
	t.Cleanup(func() { resendBatchRows = old })
	r := newResendFixture(t)
	clock := &clockBox{t: r.br.Now()}
	r.br.Now = clock.Now
	r.br.MaxItemAge = 7 * 86400
	since := clock.Now().Unix()
	for range 5 {
		clock.advance(time.Minute)
		r.reportMinute(t, clock.Now().Unix()-60)
	}
	r.drain(t)
	r.client.ForgetEverything()
	batches := 0
	r.store.cleanHook = func() error { // between any two batches
		if batches++; batches > 10 {
			return errK1Killed
		}
		clock.advance(time.Second)
		r.drain(t)
		return nil
	}
	n := r.resendSince(t, since)
	r.store.cleanHook = nil
	if n != 5 {
		t.Fatalf("the resend made %d minutes wait again, want each of the five once", n)
	}
	r.drain(t)
	sent := 0
	for _, call := range r.client.Calls() {
		sent += len(call)
	}
	if sent != 15 {
		t.Fatalf("%d items went out, want the 15 of the five minutes", sent)
	}
}

// The rest of a minute is taken by a call that began before the resend was asked for.
func TestAResendWaitsForThePassUnderWay(t *testing.T) {
	r, clock, ws, bySKU := partlyWaitingMinute(t)
	since := clock.Now().Unix()
	r.client.mu.Lock()
	delete(r.client.refused, bySKU["disk"].EventID)
	r.client.mu.Unlock()
	clock.advance(11 * time.Minute)
	began, letGo := make(chan struct{}), make(chan struct{})
	r.br.Accounts = &midCall{m3Accounts: r.client, during: func() { close(began); <-letGo }}
	drained, resent := make(chan error, 1), make(chan int64, 1)
	go func() { drained <- r.br.DrainOutbox(context.Background(), 100) }()
	<-began
	go func() {
		n, err := r.br.resendUsage(context.Background(), since)
		if err != nil {
			t.Error(err)
		}
		resent <- n
	}()
	for deadline := time.Now().Add(5 * time.Second); r.br.resending.TryRLock(); time.Sleep(time.Millisecond) {
		r.br.resending.RUnlock()
		if time.Now().After(deadline) {
			t.Error("nobody waits for the pass")
			break
		}
	}
	if mark := r.resendMark(t, ws); mark != 0 {
		t.Errorf("the minute was made to wait again (%d) while a pass was settling it", mark)
	}
	close(letGo)
	if err := <-drained; err != nil {
		t.Fatal(err)
	}
	if n := <-resent; n != 1 {
		t.Fatalf("the resend made %d minutes wait again, want the one", n)
	}
	r.client.ForgetEverything()
	r.drain(t)
	if calls := r.client.Calls(); len(calls) != 1 || len(calls[0]) != 3 {
		t.Fatalf("after the resend %d calls, want one with the whole minute", len(calls))
	}
}

func TestAMinuteTakenInPartsGoesOutAgainForItsLastPart(t *testing.T) {
	r, clock, ws, bySKU := partlyWaitingMinute(t)
	clock.advance(3 * time.Hour)
	r.client.mu.Lock()
	delete(r.client.refused, bySKU["disk"].EventID)
	r.client.mu.Unlock()
	backup := clock.Now().Unix() - 1800
	r.drain(t)
	if charged, taken, _ := r.windowOutcome(t, ws); !charged || len(taken) != 3 {
		t.Fatalf("the minute says charged=%v taken=%v, want all three taken", charged, taken)
	}
	r.client.ForgetEverything()
	if n := r.resendSince(t, backup); n != 1 {
		t.Fatalf("the resend made %d minutes wait again, want the one whose disk was taken after the backup", n)
	}
}

func TestAStartThatDiesWhileTheSumsAreMadeIsMadeUpFor(t *testing.T) {
	r := newResendFixture(t)
	store := r.store
	forgetWaitingSums(t, store)
	r.reportMinute(t, r.br.Now().Unix()-120)
	if _, err := store.db.Exec(`CREATE TRIGGER account_outbox_waits_change AFTER DELETE ON listings BEGIN SELECT 1; END`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(); err == nil {
		t.Fatal("the start did not notice that the last trigger could not be made")
	}
	var made int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master
		WHERE name IN ('waiting_sums','account_outbox_waiting_first','account_outbox_waits_more','account_outbox_waits_less')`).Scan(&made); err != nil || made != 0 {
		t.Fatalf("%d parts of the sums stayed behind (%v), want none", made, err)
	}
	if _, err := store.db.Exec(`DROP TRIGGER account_outbox_waits_change`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	wantKeptSums(t, store, "the start after the one that died")
	r.reportMinute(t, r.br.Now().Unix()-60)
	wantKeptSums(t, store, "a minute after that")
}

func TestMinutesTakenByTheReleaseBeforeCanBeSentAgain(t *testing.T) {
	r := newResendFixture(t)
	now := r.br.Now().Unix()
	charged, waits := now-240, now-120
	r.reportMinute(t, charged)
	r.drain(t)
	r.reportMinute(t, waits)
	for _, m := range []string{
		`DROP INDEX usage_windows_taken_since`,
		`ALTER TABLE usage_windows DROP COLUMN taken_items`,
		`ALTER TABLE usage_windows DROP COLUMN taken_at`,
	} {
		if _, err := r.store.db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.store.Migrate(); err != nil {
		t.Fatal(err)
	}
	if a, b := chargedAt(t, r, charged), chargedAt(t, r, waits); a != charged+60 || b != 0 {
		t.Fatalf("taken at %d and %d, want the end of the charged minute (%d) and 0 for the one that waits", a, b, charged+60)
	}
	r.client.ForgetEverything()
	if n := r.resendSince(t, charged); n != 1 {
		t.Fatalf("the resend made %d minutes wait again, want the charged one", n)
	}
}

func TestAChargeUnderAnOlderNameGoesOutUnderTodays(t *testing.T) {
	r := newResendFixture(t)
	ws := r.br.Now().Unix() - 120
	want := map[string]string{}
	for _, it := range r.reportMinute(t, ws) {
		want[it.EventID] = it.SKU
	}
	for _, m := range []string{
		`UPDATE account_outbox SET items_json=CAST(REPLACE(items_json,'"sku":"','"sku":"sandbox.') AS BLOB)`,
		`UPDATE usage_windows SET account_items=CAST(REPLACE(account_items,'"sku":"','"sku":"sandbox.') AS BLOB)`,
	} {
		if _, err := r.store.db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
	var old string
	if err := r.store.db.QueryRow(`SELECT items_json FROM account_outbox`).Scan(&old); err != nil || !strings.Contains(old, `"sku":"sandbox.cpu"`) {
		t.Fatalf("the row does not look like one of the older release (%v): %s", err, old)
	}
	for _, step := range []string{"the minute that waited", "the same minute, asked for again"} {
		if step != "the minute that waited" {
			r.client.ForgetEverything()
			if n, err := r.store.ResendUsage(context.Background(), ws); err != nil || n != 1 {
				t.Fatalf("%s: %d minutes (%v), want the one", step, n, err)
			}
		}
		before := len(r.client.Calls())
		r.drain(t)
		calls := r.client.Calls()
		if len(calls) != before+1 || len(calls[before]) != 3 {
			t.Fatalf("%s: %d calls, want one more with three items", step, len(calls)-before)
		}
		for _, it := range calls[before] {
			if want[it.EventID] == "" || it.SKU != want[it.EventID] {
				t.Fatalf("%s: %s goes out as %q, want %q", step, it.EventID, it.SKU, want[it.EventID])
			}
		}
		if sentAt, never := r.outboxRow(t, ws); sentAt == 0 || never != 0 {
			t.Fatalf("%s is not settled (sent_at=%d never_resend=%d)", step, sentAt, never)
		}
	}
}
