package acctbroker

import (
	"context"
	"fmt"
	"testing"
)

func TestAMinuteWithMoreSandboxesThanABatchIsSentAgainWhole(t *testing.T) {
	old := resendBatchRows
	resendBatchRows = 3
	t.Cleanup(func() { resendBatchRows = old })
	s := newResendScaleStore(t, 0, 2*resendSandboxes)
	n, err := s.ResendUsage(context.Background(), 1750000000)
	if err != nil || n != 2*resendSandboxes {
		t.Fatalf("%d minutes wait again (%v), want %d", n, err, 2*resendSandboxes)
	}
	var waiting int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM account_outbox WHERE sent_at=0 AND resend=1`).Scan(&waiting); err != nil || waiting != 2*resendSandboxes {
		t.Fatalf("%d rows wait (%v), want %d", waiting, err, 2*resendSandboxes)
	}
}

func TestAMinuteIsKeptAsLongAsItMayBeAskedForAgain(t *testing.T) {
	const age = 100_000
	r := newResendFixture(t)
	r.br.MaxItemAge, r.br.UsageKeepDays = age, 1
	now := r.br.Now().Unix()
	ws := (now-age-80_000)/60*60 + 60
	items := fmt.Sprintf(oneItemJSON, "sbx-old", ws, ws, ws+60, "sbx-old")
	if _, err := r.store.db.Exec(`INSERT INTO usage_windows
		(provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at,run_secs,charged,refused_items)
		VALUES ('prov-1','sbx-old',?,'{}','{}',?,1,60,1,'[]')`, ws, items); err != nil {
		t.Fatal(err)
	}
	if err := r.br.CleanOldRows(context.Background()); err != nil {
		t.Fatal(err)
	}
	var kept int
	if err := r.store.db.QueryRow(`SELECT COUNT(*) FROM usage_windows WHERE sandbox_id='sbx-old'`).Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("%d of 1 minutes are left (%v), %d s after it began; the item age is %d s and a day is on top", kept, err, now-ws, int64(age))
	}
}

func TestAMinuteThatWasNeverChargedIsNoResend(t *testing.T) {
	r := newResendFixture(t)
	ws := r.br.Now().Unix() - 120
	items := fmt.Sprintf(oneItemJSON, "sbx-new", ws, ws, ws+60, "sbx-new")
	if _, err := r.store.db.Exec(`INSERT INTO usage_windows
		(provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at,run_secs,charged,refused_items)
		VALUES ('prov-1','sbx-new',?,'{}','{}',?,1,60,0,'[]')`, ws, items); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.db.Exec(`INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,items_json,created_at,never_resend)
		VALUES ('prov-1','sbx-new',?,'acc-1',?,?,1)`, ws, items, ws); err != nil {
		t.Fatal(err)
	}
	n, err := r.store.ResendUsage(context.Background(), ws-600)
	if err != nil || n != 0 {
		t.Fatalf("%d minutes wait again (%v); the service refused the whole of this one, it was never charged", n, err)
	}
}

func TestARefusalOfAResentMinuteLeavesTheFirstRefusalAsItWas(t *testing.T) {
	r := newResendFixture(t)
	ws := r.br.Now().Unix() - 180
	ids := map[string]string{}
	for _, it := range r.reportMinute(t, ws) {
		ids[it.SKU] = it.EventID
	}
	r.client.ForceRefusal(ids["disk"], "bad_item")
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	days, spent := r.dayTotals(t), r.spentOfMonth(t)
	r.client.ForgetEverything()
	r.client.ForceRefusal(ids["mem"], "too_old")
	for round := 1; round <= 2; round++ {
		if n, err := r.store.ResendUsage(context.Background(), ws); err != nil || n != 1 {
			t.Fatalf("resend %d: %d minutes, %v", round, n, err)
		}
		if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
		var refused string
		if err := r.store.db.QueryRow(`SELECT refused_items FROM usage_windows WHERE sandbox_id='sbx-r3' AND window_start=?`, ws).Scan(&refused); err != nil {
			t.Fatal(err)
		}
		if refused != `["`+ids["disk"]+`"]` {
			t.Fatalf("after resend %d the window's refused items are %s; the disk was refused the first time and its money taken out", round, refused)
		}
	}
	for _, call := range r.client.Calls() {
		for _, it := range call {
			if it.EventID == ids["disk"] {
				t.Fatal("the item refused the first time went out again")
			}
		}
	}
	if got := r.dayTotals(t); got["prov-1/acc-1/micros"] != days["prov-1/acc-1/micros"] || r.spentOfMonth(t) != spent {
		t.Fatalf("the totals changed: %v, %d; before %v, %d", got, r.spentOfMonth(t), days, spent)
	}
}
