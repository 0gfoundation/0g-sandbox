package acctusage

import (
	"context"
	"errors"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func erroringLookup(err error) SandboxGetter {
	return stateGetter{err: err}
}

func TestForcedRetireTreatsAFailingLookupAsAnExistingSandbox(t *testing.T) {
	f := newFixture(t)
	alerter := &detailAlerter{}
	lookupErr := errors.New("daytona: broken row answers 500")
	f.sampler = samplerWithAlerter(t, f, alerter, erroringLookup(lookupErr))
	stops := &stopRecorder{}
	f.sampler.QueueStop = stops.queueStop
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{labellessRunning("sb")}})

	res, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "stuck", Force: true})
	if err != nil {
		t.Fatalf("a forced retire must get past a failing lookup, got %v", err)
	}
	if res.StopQueued != true {
		t.Fatalf("the forced retire must queue its stop, got %+v", res)
	}
	if got := stops.snapshot(); len(got) != 1 || got[0] != "sb|order_closed" {
		t.Fatalf("one queued stop only, got %v", got)
	}
	rec, rerr := f.ledger.Get(context.Background(), "sb")
	if rerr != nil || !rec.Closed {
		t.Fatalf("the record must be closed, got %+v %v", rec, rerr)
	}
	ws, werr := f.ledger.QueuedWindows(context.Background(), 0, anchor+2*WindowSeconds)
	if werr != nil {
		t.Fatal(werr)
	}
	var closedItems []Window
	for _, w := range ws {
		if w.Closed {
			closedItems = append(closedItems, w)
		}
	}
	if len(closedItems) != 1 || closedItems[0].RunSecs != 0 || closedItems[0].Present {
		t.Fatalf("exactly one closed item of run_secs 0 must be queued, got %+v", closedItems)
	}
	if order, ok, _ := f.ledger.OrderState(context.Background(), "o-sb"); !ok || order.State != "closed" {
		t.Fatalf("the order key must be closed, got %+v %v", order, ok)
	}
	ev := alerter.first(alert.Kind("acctusage_order_retired"))
	if ev == nil {
		t.Fatal("the audit alert must fire")
	}
	if ev.fields["forced"] != true {
		t.Fatalf("the audit entry must say the retire was forced, got %v", ev.fields)
	}
}

func TestUnforcedRetireKeepsRefusingAFailingLookup(t *testing.T) {
	f := newFixture(t)
	f.sampler = samplerWithAlerter(t, f, &detailAlerter{}, erroringLookup(errors.New("daytona: broken row")))
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{labellessRunning("sb")}})

	res, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "stuck"})
	if !errors.Is(err, ErrLookupUnavailable) {
		t.Fatalf("without force a failing lookup must keep answering ErrLookupUnavailable, got %v %v", res, err)
	}
	rec, gerr := f.ledger.Get(context.Background(), "sb")
	if gerr != nil || rec.Closed {
		t.Fatalf("nothing may change without force, got %+v %v", rec, gerr)
	}
	if order, ok, _ := f.ledger.OrderState(context.Background(), "o-sb"); ok && order.State == "closed" {
		t.Fatal("the order key must stay open without force")
	}
}
