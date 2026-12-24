package acctbroker

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func r5SeedStop(t *testing.T, f *usageFixture, now int64) {
	t.Helper()
	stop := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: false, Reason: "over_budget", RefreshedAt: now}
	if err := f.store.SetTripleVerdict(context.Background(), stop); err != nil {
		t.Fatal(err)
	}
}

func r5ReportWindow(t *testing.T, b *Broker, windowStart int64, orderID, accountID string, runSecs int64, cpu int64) []AccountItem {
	t.Helper()
	b.Now = func() time.Time { return time.Unix(windowStart+65, 0) }
	body := map[string]any{
		"window_start": windowStart,
		"window_end":   windowStart + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": orderID, "account_id": accountID, "cpu": cpu, "mem_gb": 4, "disk_gb": 10,
				"run_secs": runSecs, "present": true, "closed": false},
		},
	}
	raw, _ := json.Marshal(body)
	code, _, _, items, err := b.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	return items
}

func r5CpuWindows(items []AccountItem) int64 {
	n := int64(0)
	for _, it := range items {
		if it.SKU == "sandbox.cpu" {
			n++
		}
	}
	return n
}

func TestR5BogusOrderIdEverySixthMinuteDoesNotResetTheStopCap(t *testing.T) {
	f := r4P4Fixture(t)
	base := int64(1799996400)
	r5SeedStop(t, f, f.br.Now().Unix())
	billed := int64(0)
	for i := 0; i < 60; i++ {
		w := base + 60*int64(i)
		order := "ord-1"
		if w%360 == 300 {
			order = "ord-not-mine"
		}
		billed += r5CpuWindows(r5ReportWindow(t, f.br, w, order, "acc-1", 60, 2))
	}
	// The two that had begun when it was told, three, a bogus one that counts, one more.
	if billed != 6 {
		t.Fatalf("an hour of alternating bogus windows billed %d windows of run time, want 6", billed)
	}
}

func TestR5FirstStopWindowAfterMissingWindowsIsBilled(t *testing.T) {
	f := r4P4Fixture(t)
	base := int64(1799996400)
	r5ReportWindow(t, f.br, base, "ord-1", "acc-1", 60, 2)
	r5SeedStop(t, f, f.br.Now().Unix())
	items := r5ReportWindow(t, f.br, base+360, "ord-1", "acc-1", 60, 2)
	if r5CpuWindows(items) != 1 {
		t.Fatalf("the first stop window after five missing windows was capped: %+v", items)
	}
}

func TestR5ZeroRunSecsStopWindowsDoNotCountTowardTheCap(t *testing.T) {
	f := r4P4Fixture(t)
	base := int64(1799996400)
	r5SeedStop(t, f, f.br.Now().Unix())
	for i := 0; i < 5; i++ {
		r5ReportWindow(t, f.br, base+60*int64(i), "ord-1", "acc-1", 0, 2)
	}
	billed := int64(0)
	for i := 5; i < 13; i++ {
		billed += r5CpuWindows(r5ReportWindow(t, f.br, base+60*int64(i), "ord-1", "acc-1", 60, 2))
	}
	if billed != 2+5 {
		t.Fatalf("run_secs 0 stop windows consumed the cap: %d of 7 windows billed", billed)
	}
}

func TestR5RefusedWindowsNeverResetTheStopCap(t *testing.T) {
	f := r4P4Fixture(t)
	base := int64(1799996400)
	r5SeedStop(t, f, f.br.Now().Unix())
	billed := int64(0)
	for i := 0; i < 6; i++ {
		billed += r5CpuWindows(r5ReportWindow(t, f.br, base+60*int64(i), "ord-1", "acc-1", 60, 2))
	}
	billed += r5CpuWindows(r5ReportWindow(t, f.br, base+360, "ord-not-mine", "acc-1", 60, 2))
	billed += r5CpuWindows(r5ReportWindow(t, f.br, base+420, "ord-1", "acc-1", 60, 4))
	billed += r5CpuWindows(r5ReportWindow(t, f.br, base+480, "ord-1", "acc-1", 60, 2))
	if billed != 6 {
		t.Fatalf("refused windows let a capped window be billed: %d billed, want 6", billed)
	}
}
