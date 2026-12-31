package acctusage

import (
	"context"
	"errors"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestARetireThatFinishesLaterStillBillsTheTimeInBetween(t *testing.T) {
	f := newFixture(t)
	f.sampler = samplerWithAlerter(t, f, &detailAlerter{}, erroringLookup(errors.New("daytona is away")))
	queueDown := true
	f.sampler.QueueStop = func(context.Context, string, string) error {
		if queueDown {
			return errors.New("the stop queue is away")
		}
		return nil
	}
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor, anchor + 15, anchor + 30, anchor + 45}, oneState("started", 4))
	if _, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "stuck", Force: true}); err == nil {
		t.Fatal("the retire must stay unfinished while the stop cannot be queued")
	}
	runTicks(t, f, []int64{anchor + 60, anchor + 75, anchor + 90, anchor + 105}, oneState("started", 4))
	queueDown = false
	runTicks(t, f, []int64{anchor + 120, anchor + 135}, [][]daytona.Sandbox{{acct("sb", "started")}, {acct("sb", "started")}})

	for _, start := range []int64{anchor, anchor + 60} {
		if w := mustWindow(t, f, start); w.RunSecs != 60 || w.Closed {
			t.Errorf("minute %d: %d s, closed %v; want the full minute, still open", (start-anchor)/60, w.RunSecs, w.Closed)
		}
	}
	closed := int64(-1)
	for start := anchor; start <= anchor+300; start += WindowSeconds {
		if w, err := f.ledger.Window(context.Background(), "sb", start); err == nil && w != nil && w.Closed {
			closed = (start - anchor) / 60
		}
	}
	if closed < 2 {
		t.Errorf("closed in minute %d, want the minute the retire finished in or a later one", closed)
	}
}
