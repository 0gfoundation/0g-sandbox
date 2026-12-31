package acctbroker

import (
	"context"
	"net/http"
	"testing"
)

func placingOrder(id, sbx, acc, principal, key string) *Order {
	o := openOrder(id, "prov-1", sbx, acc, principal, key)
	o.State = OrderPlacing
	o.OpenedAt = 0
	return o
}

func TestUsagePlacingOrderWithoutSandboxIsNeverBilled(t *testing.T) {
	f := newUsageFixture(t)
	if err := f.store.CreateOrder(context.Background(), placingOrder("ord-placing", "", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["items"] = []map[string]any{
			{"sandbox_id": "", "order_id": "ord-placing", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": false},
		}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers[""].Verdict != "stop" || answers[""].Reason != "unknown_order" {
		t.Fatalf("empty sandbox answer = %+v", answers[""])
	}
	if len(items) != 0 {
		t.Fatalf("placing order billed: %+v", items)
	}
}

func TestUsagePlacingOrderWithSandboxIsNeverBilled(t *testing.T) {
	f := newUsageFixture(t)
	if err := f.store.CreateOrder(context.Background(), placingOrder("ord-pl2", "sbx-pl2", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["items"] = []map[string]any{
			{"sandbox_id": "sbx-pl2", "order_id": "ord-pl2", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": false},
		}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers["sbx-pl2"].Verdict != "stop" {
		t.Fatalf("placing answer = %+v", answers["sbx-pl2"])
	}
	if len(items) != 0 {
		t.Fatalf("placing order billed: %+v", items)
	}
}

func TestUsageWindowBeforeOrderOpenedIsRefused(t *testing.T) {
	f := newUsageFixture(t)
	late := openOrder("ord-late", "prov-1", "sbx-late", "acc-1", "pr-1", "key-1")
	late.CreatedAt = f.br.Now().Unix() + 121
	late.OpenedAt = late.CreatedAt
	if err := f.store.CreateOrder(context.Background(), late); err != nil {
		t.Fatal(err)
	}
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["items"] = []map[string]any{
			{"sandbox_id": "sbx-late", "order_id": "ord-late", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": false},
		}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers["sbx-late"].Verdict != "stop" || answers["sbx-late"].Reason != "unknown_order" {
		t.Fatalf("pre-open answer = %+v", answers["sbx-late"])
	}
	if len(items) != 0 {
		t.Fatalf("pre-open window billed: %+v", items)
	}
}

func TestUsageWindowEndingAtOrderOpenedIsAccepted(t *testing.T) {
	f := newUsageFixture(t)
	onschedule := openOrder("ord-on", "prov-1", "sbx-on", "acc-1", "pr-1", "key-1")
	onschedule.OpenedAt = f.br.Now().Unix()
	if err := f.store.CreateOrder(context.Background(), onschedule); err != nil {
		t.Fatal(err)
	}
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["items"] = []map[string]any{
			{"sandbox_id": "sbx-on", "order_id": "ord-on", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": false},
		}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers["sbx-on"].Verdict != "continue" {
		t.Fatalf("answer = %+v", answers["sbx-on"])
	}
	if len(items) == 0 {
		t.Fatal("opened boundary window not billed")
	}
}

func TestUsageDuplicateSandboxIDIs400(t *testing.T) {
	f := newUsageFixture(t)
	_, _, code, _ := f.report(t, func(body map[string]any) {
		it := map[string]any{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
			"run_secs": 45, "present": true, "closed": false}
		body["items"] = []map[string]any{it,
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": false}}
	})
	if code != http.StatusBadRequest {
		t.Fatalf("duplicate sandbox_id: code %d", code)
	}
}
