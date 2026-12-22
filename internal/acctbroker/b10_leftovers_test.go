package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func b10AbandonedOrder(t *testing.T, f *usageFixture, id, acc, principal, key string) {
	t.Helper()
	now := f.br.Now().Unix()
	o := &Order{ID: id, ProviderAppID: "prov-1", AccountID: acc,
		PrincipalID: principal, KeyID: key, CPU: 2, MemGB: 4, DiskGB: 10,
		State: OrderPlacing, CreatedAt: now, UpdatedAt: now}
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := f.store.AbandonPlacing(context.Background(), id, now); err != nil {
		t.Fatal(err)
	}
}

func b10Report(t *testing.T, f *usageFixture, items []map[string]any) ([]byte, []AccountItem, int, map[string]ItemAnswer) {
	t.Helper()
	body := map[string]any{
		"window_start": 1800000000 - 60,
		"window_end":   1800000000,
		"items":        items,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	code, resp, answers, billed, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil {
		t.Fatalf("handle usage: %v", err)
	}
	return resp, billed, code, answers
}

func b10LeftoverItem(sandbox, order, acc string) map[string]any {
	return map[string]any{"sandbox_id": sandbox, "order_id": order, "account_id": acc,
		"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 45, "present": true, "closed": false}
}

func b10DeleteRows(t *testing.T, f *usageFixture) []ProviderDelete {
	t.Helper()
	rows, err := f.store.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestB10LeftoverOfAnAbandonedOrderIsDeletedOnceAndNotBilled(t *testing.T) {
	f := newUsageFixture(t)
	b10AbandonedOrder(t, f, "ord-l", "acc-1", "pr-1", "key-1")
	item := b10LeftoverItem("sbx-left", "ord-l", "acc-1")
	_, items, code, answers := b10Report(t, f, []map[string]any{item})
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	if answers["sbx-left"].Verdict != "stop" || answers["sbx-left"].Reason != "unknown_order" {
		t.Fatalf("answer = %+v, want stop/unknown_order", answers["sbx-left"])
	}
	if len(items) != 0 {
		t.Fatalf("a leftover was billed: %+v", items)
	}
	rows := b10DeleteRows(t, f)
	if len(rows) != 1 || rows[0].OrderID != "ord-l" || rows[0].SandboxID != "sbx-left" {
		t.Fatalf("the leftover was not queued: %+v", rows)
	}
	_, items, code, answers = b10Report(t, f, []map[string]any{item})
	if code != 200 {
		t.Fatalf("second report: %d", code)
	}
	if len(items) != 0 {
		t.Fatalf("a leftover was billed twice: %+v", items)
	}
	rows = b10DeleteRows(t, f)
	if len(rows) != 1 {
		t.Fatalf("the same leftover was queued twice: %+v", rows)
	}

	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) {
		return http.StatusOK, []byte(`{}`), nil
	}}
	f.br.ProviderGateway = gw
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	var calls []b9Call
	gw.mu.Lock()
	calls = append(calls, gw.calls...)
	gw.mu.Unlock()
	if len(calls) != 1 || calls[0].method != http.MethodDelete || calls[0].path != "/api/sandbox/sbx-left" {
		t.Fatalf("the queued delete was not sent to the provider: %+v", calls)
	}
	rows = b10DeleteRows(t, f)
	if len(rows) != 0 {
		t.Fatalf("the sent delete stayed due: %+v", rows)
	}

	sentPayload := gw.payloads()
	if string(sentPayload) == "" {
		t.Fatal("the delete carried no payload")
	}
	var payload struct {
		AccountID string `json:"account_id"`
	}
	if err := json.Unmarshal(sentPayload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.AccountID != "acc-1" {
		t.Fatalf("the delete payload names %q, want the order's account acc-1", payload.AccountID)
	}
}

func TestB10LeftoverWithNoClaimOnThisBrokerIsNotDeleted(t *testing.T) {
	f := newUsageFixture(t)
	_, _, code, answers := b10Report(t, f, []map[string]any{b10LeftoverItem("sbx-ghost", "ord-ghost", "acc-1")})
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	if answers["sbx-ghost"].Verdict != "stop" {
		t.Fatalf("answer = %+v", answers["sbx-ghost"])
	}
	if rows := b10DeleteRows(t, f); len(rows) != 0 {
		t.Fatalf("an unknown order id queued a delete: %+v", rows)
	}
}

func TestB10LeftoverForAnotherProviderOrAccountIsNotDeleted(t *testing.T) {
	f := newUsageFixture(t)
	b10AbandonedOrder(t, f, "ord-here", "acc-1", "pr-1", "key-1")
	another := &Order{ID: "ord-p2", ProviderAppID: "prov-2", SandboxID: "sbx-p2", AccountID: "acc-9",
		PrincipalID: "pr-9", KeyID: "key-9", CPU: 1, MemGB: 1, DiskGB: 1,
		State: OrderOpen, CreatedAt: f.br.Now().Unix(), UpdatedAt: f.br.Now().Unix()}
	if err := f.store.CreateOrder(context.Background(), another); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetOrderForward(context.Background(), "ord-p2", OrderClosed, f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	_, _, code, _ := b10Report(t, f, []map[string]any{
		b10LeftoverItem("sbx-p2", "ord-p2", "acc-1"),
		b10LeftoverItem("sbx-here", "ord-here", "acc-2"),
	})
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	if rows := b10DeleteRows(t, f); len(rows) != 0 {
		t.Fatalf("another provider's or another account's order queued a delete: %+v", rows)
	}
	raw, err := json.Marshal(map[string]any{
		"window_start": 1800000000 - 120,
		"window_end":   1800000000 - 60,
		"items":        []map[string]any{b10LeftoverItem("sbx-here", "ord-here", "acc-1")},
	})
	if err != nil {
		t.Fatal(err)
	}
	c2, _, _, _, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil {
		t.Fatal(err)
	}
	if c2 != 200 {
		t.Fatalf("report: %d", c2)
	}
	if rows := b10DeleteRows(t, f); len(rows) != 1 {
		t.Fatalf("the order holds no sandbox, so its leftover at this provider and account must queue one delete: %+v", rows)
	}
}

func TestB10AFailingLeftoverDeleteIsRetried(t *testing.T) {
	f := newUsageFixture(t)
	b10AbandonedOrder(t, f, "ord-r", "acc-1", "pr-1", "key-1")
	_, _, code, _ := b10Report(t, f, []map[string]any{b10LeftoverItem("sbx-retry", "ord-r", "acc-1")})
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) {
		return 502, nil, context.DeadlineExceeded
	}}
	f.br.ProviderGateway = gw
	cl := &clockBox{t: f.br.Now()}
	f.br.Now = cl.Now
	for i := 0; i < 2; i++ {
		if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
			t.Fatal(err)
		}
		rows := b10DeleteRows(t, f)
		if len(rows) != 1 {
			t.Fatalf("the failing leftover delete was dropped: %+v", rows)
		}
		if rows[0].Attempts != int64(i+1) {
			t.Fatalf("attempts = %d after %d passes", rows[0].Attempts, i+1)
		}
		if rows[0].NextTryAt <= cl.Now().Unix() {
			t.Fatalf("next try %d is not in the future", rows[0].NextTryAt)
		}
		cl.advance(30 * time.Minute)
	}
}

func TestB10TwoLeftoversOfOneOrderQueueTwoDeletes(t *testing.T) {
	f := newUsageFixture(t)
	b10AbandonedOrder(t, f, "ord-2l", "acc-1", "pr-1", "key-1")
	_, _, code, _ := b10Report(t, f, []map[string]any{
		b10LeftoverItem("sbx-left-1", "ord-2l", "acc-1"),
	})
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	_, _, code, _ = b10Report(t, f, []map[string]any{
		b10LeftoverItem("sbx-left-2", "ord-2l", "acc-1"),
	})
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	rows := b10DeleteRows(t, f)
	if len(rows) != 2 {
		t.Fatalf("two leftovers of one order must queue two deletes: %+v", rows)
	}
}
