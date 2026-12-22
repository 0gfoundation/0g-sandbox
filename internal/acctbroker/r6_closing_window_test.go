package acctbroker

import (
	"context"
	"testing"
)

func closeWindowOrder(t *testing.T, f *usageFixture, sbx, orderID string, closedAt int64) {
	t.Helper()
	if err := f.store.CreateOrder(context.Background(), openOrder(orderID, "prov-1", sbx, "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.CloseOrderWithDelete(context.Background(), orderID, "prov-1", "", nil, closedAt); err != nil {
		t.Fatal(err)
	}
}

func windowItem(sbx, orderID string, closed bool) map[string]any {
	return map[string]any{"sandbox_id": sbx, "order_id": orderID, "account_id": "acc-1",
		"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 45, "present": true, "closed": closed}
}

func closingWindowFixture(t *testing.T, closedAt int64) (*usageFixture, string, string) {
	f := newUsageFixture(t)
	closeWindowOrder(t, f, "sbx-cw", "ord-cw", closedAt)
	return f, "sbx-cw", "ord-cw"
}

func TestClosingItemAtCloseTimeIsBilled(t *testing.T) {
	now := int64(1800000000)
	f, sbx, orderID := closingWindowFixture(t, now-300)
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["window_start"] = now - 300
		body["window_end"] = now - 240
		body["items"] = []map[string]any{windowItem(sbx, orderID, true)}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers[sbx].Verdict != "continue" {
		t.Fatalf("answer = %+v", answers[sbx])
	}
	if len(items) == 0 {
		t.Fatal("closing item at close time not billed")
	}
}

func TestClosingItemInFollowingWindowIsBilled(t *testing.T) {
	now := int64(1800000000)
	f, sbx, orderID := closingWindowFixture(t, now-300)
	_, _, code, answers := f.report(t, func(body map[string]any) {
		body["window_start"] = now - 300
		body["window_end"] = now - 240
		body["items"] = []map[string]any{windowItem(sbx, orderID, false)}
	})
	if code != 200 || answers[sbx].Verdict != "continue" {
		t.Fatalf("first window: code %d answer %+v", code, answers[sbx])
	}
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["window_start"] = now - 240
		body["window_end"] = now - 180
		body["items"] = []map[string]any{windowItem(sbx, orderID, true)}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers[sbx].Verdict != "continue" {
		t.Fatalf("closing answer = %+v", answers[sbx])
	}
	if len(items) == 0 {
		t.Fatal("closing item in the following window not billed")
	}
}

func TestNothingAfterAcceptedClosingItem(t *testing.T) {
	now := int64(1800000000)
	f, sbx, orderID := closingWindowFixture(t, now-300)
	_, _, code, _ := f.report(t, func(body map[string]any) {
		body["window_start"] = now - 300
		body["window_end"] = now - 240
		body["items"] = []map[string]any{windowItem(sbx, orderID, false)}
	})
	if code != 200 {
		t.Fatalf("first window code = %d", code)
	}
	_, _, code, _ = f.report(t, func(body map[string]any) {
		body["window_start"] = now - 240
		body["window_end"] = now - 180
		body["items"] = []map[string]any{windowItem(sbx, orderID, true)}
	})
	if code != 200 {
		t.Fatalf("closing window code = %d", code)
	}
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["window_start"] = now - 180
		body["window_end"] = now - 120
		body["items"] = []map[string]any{windowItem(sbx, orderID, true)}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers[sbx].Verdict != "stop" || answers[sbx].Reason != "order_closed" {
		t.Fatalf("answer after closing item = %+v", answers[sbx])
	}
	if len(items) != 0 {
		t.Fatalf("window after accepted closing item billed: %+v", items)
	}
}

func TestWindowPast120SecondsAfterCloseIsRefused(t *testing.T) {
	now := int64(1800000000)
	f, sbx, orderID := closingWindowFixture(t, now-300)
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["window_start"] = now - 180
		body["window_end"] = now - 120
		body["items"] = []map[string]any{windowItem(sbx, orderID, false)}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers[sbx].Verdict != "continue" {
		t.Fatalf("window at exactly 120s: %+v", answers[sbx])
	}
	if len(items) == 0 {
		t.Fatal("window at exactly 120s not billed")
	}
	_, items, code, answers = f.report(t, func(body map[string]any) {
		body["window_start"] = now - 120
		body["window_end"] = now - 60
		body["items"] = []map[string]any{windowItem(sbx, orderID, false)}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers[sbx].Verdict != "stop" || answers[sbx].Reason != "order_closed" {
		t.Fatalf("window starting 121s after close answer = %+v", answers[sbx])
	}
	if len(items) != 0 {
		t.Fatalf("window 121s after close billed: %+v", items)
	}
}
