package acctbroker

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

func k7Report(t *testing.T, b *Broker, windowStart int64) ([]AccountItem, ItemAnswer) {
	t.Helper()
	body := map[string]any{
		"window_start": windowStart,
		"window_end":   windowStart + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": false},
		},
	}
	raw, _ := json.Marshal(body)
	code, _, answers, items, err := b.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	return items, answers["sbx-1"]
}

func countSKU(items []AccountItem, sku string) int {
	n := 0
	for _, it := range items {
		if it.SKU == sku {
			n++
		}
	}
	return n
}

func TestK7ProviderPaidAtMostFiveMinutesPastAStop(t *testing.T) {
	f := newUsageFixture(t)
	now := f.br.Now().Unix()
	stop := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: false, Reason: "over_budget", RefreshedAt: now}
	if err := f.store.SetTripleVerdict(context.Background(), stop); err != nil {
		t.Fatal(err)
	}
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	base := int64(1800000000/60*60) - 60*16
	fullRunWindows := 0
	diskOnlyWindows := 0
	for i := 0; i < 8; i++ {
		items, answer := k7Report(t, f.br, base+60*int64(i))
		if answer.Verdict != "stop" {
			t.Fatalf("window %d answered %s, want stop", i, answer.Verdict)
		}
		cpu := countSKU(items, "sandbox.cpu")
		disk := countSKU(items, "sandbox.disk")
		if disk != 1 {
			t.Fatalf("window %d: disk not billed: %+v", i, items)
		}
		if cpu > 0 {
			fullRunWindows++
		} else {
			diskOnlyWindows++
		}
	}
	if fullRunWindows != 5 {
		t.Fatalf("run windows billed in full = %d, want 5", fullRunWindows)
	}
	if diskOnlyWindows != 3 {
		t.Fatalf("disk-only windows = %d, want 3", diskOnlyWindows)
	}
	if n := len(rec.ofKind(alert.KindProviderIgnoresStop)); n != 1 {
		t.Fatalf("alerts for a provider ignoring stop = %d, want 1", n)
	}
	serve := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: f.br.Now().Unix()}
	if err := f.store.SetTripleVerdict(context.Background(), serve); err != nil {
		t.Fatal(err)
	}
	items, answer := k7Report(t, f.br, base+60*8)
	if answer.Verdict != "continue" {
		t.Fatalf("after the top-up the answer = %+v", answer)
	}
	if countSKU(items, "sandbox.cpu") != 1 {
		t.Fatalf("run seconds did not come back after the top-up: %+v", items)
	}
	if err := f.store.SetTripleVerdict(context.Background(), stop); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		items, answer := k7Report(t, f.br, base+60*(9+int64(i)))
		if answer.Verdict != "stop" || countSKU(items, "sandbox.cpu") != 1 {
			t.Fatalf("window after reset %d: %+v %+v", i, answer, items)
		}
	}
	_, ans6 := k7Report(t, f.br, base+60*14)
	if ans6.Verdict != "stop" {
		t.Fatalf("sixth window after reset = %+v", ans6)
	}
	items, _ = k7Report(t, f.br, base+60*15)
	if countSKU(items, "sandbox.cpu") != 0 {
		t.Fatalf("the cap did not re-engage: %+v", items)
	}
	if n := len(rec.ofKind(alert.KindProviderIgnoresStop)); n != 2 {
		t.Fatalf("alerts after the second overrun = %d, want 2", n)
	}
}

func TestK7ContinueResetsTheCount(t *testing.T) {
	f := newUsageFixture(t)
	now := f.br.Now().Unix()
	stop := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: false, Reason: "over_budget", RefreshedAt: now}
	if err := f.store.SetTripleVerdict(context.Background(), stop); err != nil {
		t.Fatal(err)
	}
	base := int64(1800000000/60*60) - 60*20
	for i := 0; i < 4; i++ {
		if items, _ := k7Report(t, f.br, base+60*int64(i)); countSKU(items, "sandbox.cpu") != 1 {
			t.Fatalf("window %d not billed in full", i)
		}
	}
	serve := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now}
	if err := f.store.SetTripleVerdict(context.Background(), serve); err != nil {
		t.Fatal(err)
	}
	if items, _ := k7Report(t, f.br, base+60*4); countSKU(items, "sandbox.cpu") != 1 {
		t.Fatalf("continue window not billed in full")
	}
	stop.RefreshedAt = f.br.Now().Unix()
	if err := f.store.SetTripleVerdict(context.Background(), stop); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if items, _ := k7Report(t, f.br, base+60*(5+int64(i))); countSKU(items, "sandbox.cpu") != 1 {
			t.Fatalf("window %d after reset not billed in full", i)
		}
	}
	items, _ := k7Report(t, f.br, base+60*10)
	if countSKU(items, "sandbox.cpu") != 0 {
		t.Fatalf("the count was not reset by the continue window: %+v", items)
	}
}
