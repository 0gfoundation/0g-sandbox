package acctbroker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const w4Day = 86400

func TestW4AMinuteTakenAfterTheBackupGoesOutAgain(t *testing.T) {
	r := newResendFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	r.br.Now = clock.Now
	r.br.MaxItemAge = 7 * 86400
	base := clock.Now().Unix()
	backup := base + 30
	clock.advance(70 * time.Second)
	if items := r.reportMinute(t, base); len(items) != 3 {
		t.Fatalf("the minute carries %d items", len(items))
	}
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if chargedAt(t, r, base) != base+70 {
		t.Fatalf("the minute was taken at %d, want %d", chargedAt(t, r, base), base+70)
	}
	r.client.ForgetEverything()
	rec := r.adminResend(t, r.adminKey, []byte(fmt.Sprintf(`{"since":%d,"reason":"restored from the backup"}`, backup)))
	minutes, _ := r.minutesAnswer(t, rec)
	if minutes != 1 {
		t.Fatalf("the resend made %d minutes wait again, want the one whose charge was taken after the backup", minutes)
	}
	for range 3 {
		if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	if calls := len(r.client.Calls()); calls == 0 {
		t.Fatal("the minute went out again to nobody")
	}
}

func chargedAt(t *testing.T, r *resendFixture, ws int64) int64 {
	t.Helper()
	var takenAt int64
	if err := r.store.db.QueryRow(`SELECT taken_at FROM usage_windows
		WHERE provider_app_id='prov-1' AND sandbox_id='sbx-r3' AND window_start=?`, ws).Scan(&takenAt); err != nil {
		t.Fatal(err)
	}
	return takenAt
}

func TestW4AMinuteThatWaitedTwoDaysAndWasTakenAfterSinceGoesOut(t *testing.T) {
	r := newResendFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	r.br.Now = clock.Now
	r.br.MaxItemAge = 7 * 86400
	base := clock.Now().Unix()
	old := base - 2*w4Day
	if _, err := r.store.db.Exec(`UPDATE listings SET first_listed_at=?; UPDATE orders SET created_at=?, updated_at=?, opened_at=? WHERE id='ord-r3'`, old-3600, old-3600, old-3600, old-3600); err != nil {
		t.Fatal(err)
	}
	clock.advance(-time.Duration(2*w4Day) * time.Second)
	clock.advance(70 * time.Second)
	if items := r.reportMinute(t, old); len(items) != 3 {
		t.Fatalf("the minute carries %d items", len(items))
	}
	clock.advance(time.Duration(2*w4Day)*time.Second - 70*time.Second)
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	since := clock.Now().Unix() - 3600
	r.client.ForgetEverything()
	rec := r.adminResend(t, r.adminKey, []byte(fmt.Sprintf(`{"since":%d,"reason":"restored"}`, since)))
	minutes, _ := r.minutesAnswer(t, rec)
	if minutes != 1 {
		t.Fatalf("the resend made %d minutes wait again, want the one taken since, whenever it began", minutes)
	}
}

func TestW4AMinuteTakenLongBeforeSinceStays(t *testing.T) {
	r := newResendFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	r.br.Now = clock.Now
	r.br.MaxItemAge = 7 * 86400
	base := clock.Now().Unix()
	taken := base + 70
	clock.advance(70 * time.Second)
	r.reportMinute(t, base)
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	since := taken + 660
	clock.advance(700 * time.Second)
	r.client.ForgetEverything()
	rec := r.adminResend(t, r.adminKey, []byte(fmt.Sprintf(`{"since":%d,"reason":"restored"}`, since)))
	minutes, _ := r.minutesAnswer(t, rec)
	if minutes != 0 {
		t.Fatalf("the resend made %d minutes wait again, want none taken within ten minutes before since", minutes)
	}
	if calls := len(r.client.Calls()); calls != 0 {
		t.Fatalf("%d calls after a resend of nothing", calls)
	}
}

func TestW4APartlyWaitingMinuteSendsItsSettledItemsAgain(t *testing.T) {
	r := newResendFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	r.br.Now = clock.Now
	r.br.MaxItemAge = 7 * 86400
	base := clock.Now().Unix()
	clock.advance(70 * time.Second)
	items := r.reportMinute(t, base)
	var diskID string
	for _, it := range items {
		if it.SKU == "disk" {
			diskID = it.EventID
		}
	}
	r.client.mu.Lock()
	r.client.refused[diskID] = "unknown_sku"
	r.client.mu.Unlock()
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	since := clock.Now().Unix()
	rec := r.adminResend(t, r.adminKey, []byte(fmt.Sprintf(`{"since":%d,"reason":"restored"}`, since)))
	minutes, _ := r.minutesAnswer(t, rec)
	if minutes != 1 {
		t.Fatalf("the resend made %d minutes wait again, want the partly waiting one", minutes)
	}
	var kept int64
	if err := r.store.db.QueryRow(`SELECT json_array_length(items_json) FROM account_outbox
		WHERE provider_app_id='prov-1' AND sandbox_id='sbx-r3' AND window_start=?`, base).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != 3 {
		t.Fatalf("the resent minute keeps %d items, want its settled two beside the waiting disk", kept)
	}
	r.client.mu.Lock()
	delete(r.client.refused, diskID)
	r.client.mu.Unlock()
	clock.advance(10 * time.Minute)
	for range 3 {
		if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	if sentAt, never := r.outboxRow(t, base); sentAt == 0 || never != 0 {
		t.Fatalf("the minute never settled after the resend: sent=%d never=%d", sentAt, never)
	}
}

func TestW4TheResendChangesNoTotal(t *testing.T) {
	r := newResendFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	r.br.Now = clock.Now
	r.br.MaxItemAge = 7 * 86400
	base := clock.Now().Unix()
	clock.advance(190 * time.Second)
	for i := range 3 {
		r.reportMinute(t, base-int64(i+1)*60)
	}
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	spent := r.spentOfMonth(t)
	var charged int64
	r.store.db.QueryRow(`SELECT COUNT(*) FROM usage_windows WHERE charged=1`).Scan(&charged)
	if charged != 3 {
		t.Fatalf("%d of three minutes marked charged", charged)
	}
	r.client.ForgetEverything()
	rec := r.adminResend(t, r.adminKey, []byte(fmt.Sprintf(`{"since":%d,"reason":"restored"}`, base+60)))
	if minutes, _ := r.minutesAnswer(t, rec); minutes != 3 {
		t.Fatalf("the resend made %d minutes wait again, want the three", minutes)
	}
	for range 3 {
		if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.spentOfMonth(t); got != spent {
		t.Fatalf("the month's spend changed by the resend: %d, want %d", got, spent)
	}
	var chargedAfter int64
	r.store.db.QueryRow(`SELECT COUNT(*) FROM usage_windows WHERE charged=1`).Scan(&chargedAfter)
	if chargedAfter != charged {
		t.Fatalf("the resend marked %d windows charged, want %d", chargedAfter, charged)
	}
}

func TestW4TheResendReadsTheMinutesByTheirTakenTime(t *testing.T) {
	r := newResendFixture(t)
	steps := p2Plan(t, &usageFixture{store: r.store}, resendPickTaken, 0, -1, 500)
	if len(steps) == 0 {
		t.Fatal("no plan for the resend")
	}
	for _, step := range steps {
		if strings.HasPrefix(step, "SCAN") {
			t.Fatalf("the resend reads the whole table: %s", step)
		}
		if !strings.Contains(step, "usage_windows_taken_since") {
			continue
		}
	}
	if !slices.ContainsFunc(steps, func(step string) bool { return strings.Contains(step, "usage_windows_taken_since") }) {
		t.Fatalf("the resend does not seek by the time the charge was taken: %v", steps)
	}
}

func TestW4TheIndexOfTheDueRowsIsMadeOnce(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenSQLite(dir + "/once.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	store.QueryCountReset()
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	if n := store.QueryCount(); n != 0 {
		t.Fatalf("a second start makes %d statements, the indexes of the outbox must not be made again", n)
	}
	var indexes int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name IN ('account_outbox_waiting','account_outbox_due')`).Scan(&indexes); err != nil {
		t.Fatal(err)
	}
	if indexes != 1 {
		t.Fatalf("the outbox holds %d of the two indexes, want the one that carries the time of the next try", indexes)
	}
}
