package acctbroker_test

import (
	"context"
	"testing"
	"time"
)

func TestTheChargeThatSpendsTheLastMoneyStopsTheSandbox(t *testing.T) {
	store, br, client, _ := newOutboxFixture(t, 0)
	last := client.Balance("acc-1")
	client.SetBalance("acc-1", 1)
	answers, _ := tbReportWindow(t, br, 1800000000-120, "sbx-1")
	if answers["sbx-1"].Verdict != "continue" {
		t.Fatalf("while there is money: %+v", answers["sbx-1"])
	}
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if b := client.Balance("acc-1"); b >= 0 {
		t.Fatalf("the minute should cost more than the account has: %d", b)
	}
	answers, _ = tbReportWindow(t, br, 1800000000-60, "sbx-1")
	if answers["sbx-1"].Verdict != "stop" || answers["sbx-1"].Reason != "no_funds" {
		t.Fatalf("the report after that charge: %+v", answers["sbx-1"])
	}

	client.SetBalance("acc-1", last)
	br.Now = func() time.Time { return time.Unix(1800000300, 0) }
	if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	tv, ok := tripleOf(t, store, "acc-1", "pr-1", "key-1")
	if !ok || !tv.Serve {
		t.Fatalf("after a top-up: %+v", tv)
	}
}
