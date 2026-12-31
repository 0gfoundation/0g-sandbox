package acctusage

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"go.uber.org/zap"
)

func TestClosedItemBelongsToTheWindowWhereTheDeleteIsObserved(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	sampler := NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), nil)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	ticks := &fixture{ledger: f.ledger, lister: f.lister, clock: f.clock, sampler: sampler}
	runTicks(t, ticks, []int64{anchor, anchor + 15, anchor + 30, anchor + 45},
		[][]daytona.Sandbox{{acct("sb", "started")}, {acct("sb", "started")}, {acct("sb", "started")}, {acct("sb", "started")}})
	if err := f.ledger.MarkReportOK(context.Background(), anchor+50); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 62
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ledger.Window(context.Background(), "sb", anchor); err == nil {
		t.Fatal("the reporter's first cycle must acknowledge and remove window 0")
	}
	if err := f.ledger.MarkDeleteIntent(context.Background(), "sb"); err != nil {
		t.Fatal(err)
	}

	f.clock.t = anchor + 65
	if err := sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, err := f.ledger.Window(context.Background(), "sb", anchor); err == nil {
		t.Fatalf("an acknowledged window must never be rebuilt as a closed item, got %+v", got)
	}
	closedItem, err := f.ledger.Window(context.Background(), "sb", anchor+60)
	if err != nil {
		t.Fatalf("the closed item must live in the window that observed the delete: %v", err)
	}
	if !closedItem.Closed || closedItem.RunSecs != 0 || closedItem.Present {
		t.Fatalf("want run_secs 0 present false closed true, got %+v", closedItem)
	}
	rec, err := f.ledger.Get(context.Background(), "sb")
	if err != nil || !rec.Closed {
		t.Fatalf("the record must be closed after the delete intent: %+v %v", rec, err)
	}

	f.clock.t = anchor + 125
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := fb.calls()
	firstShown := 0
	for _, c := range calls {
		var body map[string]any
		if err := json.Unmarshal(c.body, &body); err != nil {
			t.Fatal(err)
		}
		switch int64(body["window_start"].(float64)) {
		case anchor:
			firstShown++
		case anchor + 60:
			item, _ := body["items"].([]any)
			if len(item) != 1 {
				t.Fatalf("the closing report must carry exactly one item, got %v", item)
			}
			m := item[0].(map[string]any)
			if m["closed"] != true || m["run_secs"].(float64) != 0 {
				t.Errorf("the closed item must arrive as run_secs 0 closed true, got %v", m)
			}
		}
	}
	if firstShown != 1 {
		t.Fatalf("window 0 must be shown to the broker exactly once, saw it %d times", firstShown)
	}
}

func TestCloseInTheSameWindowKeepsTheSampledSecondsInOneItem(t *testing.T) {
	f := newFixture(t)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor, anchor + 15, anchor + 30}, oneState("started", 3))
	if err := f.ledger.MarkDeleteIntent(context.Background(), "sb"); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor + 45}, [][]daytona.Sandbox{{acct("sb", "started")}})
	w := mustWindow(t, f, anchor)
	if w.RunSecs != 45 || !w.Closed {
		t.Fatalf("a delete observed in the last sampled window must close that one item with its seconds, got %+v", w)
	}
	if _, err := f.ledger.Window(context.Background(), "sb", anchor+60); err == nil {
		t.Error("no window may follow the closed item")
	}
}
