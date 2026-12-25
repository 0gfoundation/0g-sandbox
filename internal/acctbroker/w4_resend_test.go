package acctbroker

import (
	"context"
	"fmt"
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
	if _, err := r.store.db.Exec(`UPDATE listings SET first_listed_at=?`, old-3600); err != nil {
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
	days, spent := r.dayTotals(t), r.spentOfMonth(t)
	var charged int64
	r.store.db.QueryRow(`SELECT COUNT(*) FROM usage_windows WHERE charged=1`).Scan(&charged)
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
	if days["prov-1/acc-1/minutes"] == 0 {
		t.Fatal("no day totals before the resend")
	}
	if got := r.dayTotals(t); got["prov-1/acc-1/minutes"] != days["prov-1/acc-1/minutes"] || got["prov-1/acc-1/micros"] != days["prov-1/acc-1/micros"] {
		t.Fatalf("the day totals changed by the resend: %v want %v", got, days)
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
