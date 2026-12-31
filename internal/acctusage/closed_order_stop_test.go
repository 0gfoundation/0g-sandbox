package acctusage

import (
	"context"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"go.uber.org/zap"
)

func closedOrderSandbox(id, order, state string) daytona.Sandbox {
	sb := labelledAdoptable(id, map[string]string{
		"daytona-owner": "acct:acc-9", "0g-billing": "account",
		"0g-order": order, "0g-principal": "p1", "0g-key": "0xk", "0g-rate": "1000:2000:3000",
	}, false)
	sb.State = state
	return sb
}

func TestClosedOrderLiveSandboxStoppedAndAlerted(t *testing.T) {
	f := newFixture(t)
	alerter := &recordingAlerter{}
	f.sampler = NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	var stops []string
	var stopCalls int
	f.sampler.QueueStop = func(_ context.Context, sandboxID, reason string) error {
		stopCalls++
		stops = append(stops, sandboxID+"|"+reason)
		return nil
	}
	closedOrderKey(t, f, "o-old", "sb-live", anchor-15*60)
	f.lister.frames = [][]daytona.Sandbox{{closedOrderSandbox("sb-live", "o-old", "started")}}

	f.clock.t = anchor
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 15
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if stopCalls != 1 || len(stops) != 1 || stops[0] != "sb-live|order_closed" {
		t.Fatalf("the first tick that sees a closed order's started sandbox must queue one stop, got %v", stops)
	}
	got := alerter.snapshot()
	found := 0
	for _, k := range got {
		if k == "acctusage_closed_order_listed" {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("a closed order whose sandbox is still listed at ten minutes must alert exactly once, got %v", got)
	}
}

func TestClosedOrderSandboxAlertWaitsTenMinutes(t *testing.T) {
	f := newFixture(t)
	alerter := &recordingAlerter{}
	f.sampler = NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	f.sampler.QueueStop = func(context.Context, string, string) error { return nil }
	closedOrderKey(t, f, "o-fresh", "sb-live", anchor-60)
	f.lister.frames = [][]daytona.Sandbox{{closedOrderSandbox("sb-live", "o-fresh", "started")}}

	f.clock.t = anchor
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, k := range alerter.snapshot() {
		if k == "acctusage_closed_order_listed" {
			t.Fatal("a sandbox closed less than ten minutes ago must not alert yet")
		}
	}
	f.clock.t = anchor + 601
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 615
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, k := range alerter.snapshot() {
		if k == "acctusage_closed_order_listed" {
			found = true
		}
	}
	if !found {
		t.Fatalf("listing past ten minutes must raise the closed-order alert once, got %v", alerter.snapshot())
	}
}
