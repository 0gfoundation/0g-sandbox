package acctusage

import (
	"context"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestRetireTreatsADestroyedSandboxAsGone(t *testing.T) {
	f := newFixture(t)
	alerter := &detailAlerter{}
	destroyedGetter := stubGetter{sb: &daytona.Sandbox{ID: "sb", State: "destroyed"}}
	f.sampler = samplerWithAlerter(t, f, alerter, destroyedGetter)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})
	f.clock.t = anchor + 700

	res, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "already destroyed"})
	if err != nil {
		t.Fatalf("a sandbox Daytona still returns in a destroyed state counts as gone, got %v", err)
	}
	if res.Record == nil || !res.Record.Closed {
		t.Fatalf("the retire must close the record, got %+v", res)
	}
	if order, ok, _ := f.ledger.OrderState(context.Background(), "o-sb"); !ok || order.State != "closed" {
		t.Fatalf("the retire must close the order key, got %+v %v", order, ok)
	}
}
