package acctbroker

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func r4P1Fixture(t *testing.T) *usageFixture {
	t.Helper()
	f := newUsageFixture(t)
	if _, err := f.store.db.Exec(`UPDATE orders SET cpu_ksec_micros=1000, mem_gb_ksec_micros=2000, disk_gb_kmin_micros=1000`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE listings SET cpu_ksec_micros=1000, mem_gb_ksec_micros=2000, disk_gb_kmin_micros=1000 WHERE app_id='prov-1'`); err != nil {
		t.Fatal(err)
	}
	return f
}

func r4P1WindowReport(t *testing.T, b *Broker, windowStart int64) []AccountItem {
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
	code, _, _, items, err := b.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	return items
}

func TestR4TenGBSixtyWindowsBill600MicroUSD(t *testing.T) {
	f := r4P1Fixture(t)
	now := f.br.Now().Unix()
	diskSum := int64(0)
	var firstDisk *AccountItem
	for i := 0; i < 60; i++ {
		windowStart := now - 3600 + 60*int64(i)
		if windowStart%60 != 0 {
			t.Fatalf("test window %d not aligned", windowStart)
		}
		for _, it := range r4P1WindowReport(t, f.br, windowStart) {
			if it.SKU == "sandbox.disk" {
				if firstDisk == nil {
					firstDisk = &AccountItem{}
					*firstDisk = it
				}
				diskSum += it.AmountMicros
			}
		}
	}
	if firstDisk == nil {
		t.Fatal("no disk item billed")
	}
	if firstDisk.QuantityMicros != 10*1000 {
		t.Fatalf("disk quantity per window = %d, want 10000 (10 gb-minutes)", firstDisk.QuantityMicros)
	}
	if diskSum != 600 {
		t.Fatalf("60 present windows of 10 GB at rate 1000 = %d micro-USD, want 600", diskSum)
	}
}

func TestR4RoutingHourlyFigureEqualsSixtyBilledWindows(t *testing.T) {
	rate := appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 1000}
	billed := int64(0)
	for i := 0; i < 60; i++ {
		cq, mq, dq := appauth.WindowQuantities(2, 4, 10, 60, true)
		billed += appauth.Amount(cq, rate.CPUKSecMicros) + appauth.Amount(mq, rate.MemGBKSecMicros) + appauth.Amount(dq, rate.DiskGBKMinMicros)
	}
	score := hourlyScore(createRequest{CPU: 2, MemGB: 4, DiskGB: 10}, rate)
	if score != billed {
		t.Fatalf("routing hourly score = %d, want the sum of 60 billed windows = %d", score, billed)
	}
	_ = time.Second
}
