package acctusage

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"go.uber.org/zap"
)

func newOrderEndHarness(t *testing.T) (*fakeBroker, *reporterFixture, *Sampler) {
	t.Helper()
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	sampler := NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), nil)
	sampler.Lookup = goneGetter
	return fb, f, sampler
}

func assertOrderEnded(t *testing.T, f *reporterFixture, order, sid string, closedWindow int64) {
	t.Helper()
	raw, err := f.ledger.rdb.Get(context.Background(), orderKeyPrefix+order).Result()
	if err != nil || !strings.Contains(raw, `"state":"closed"`) {
		t.Fatalf("the order key must end closed, got %q %v", raw, err)
	}
	ttl, err := f.ledger.rdb.TTL(context.Background(), orderKeyPrefix+order).Result()
	if err != nil || ttl < 29*24*time.Hour {
		t.Fatalf("a closed order key must be kept thirty days, got %v %v", ttl, err)
	}
	if n, _ := f.ledger.rdb.Exists(context.Background(), "acct:delint:"+sid).Result(); n != 0 {
		t.Fatalf("the delete intent key of %s must be cleared", sid)
	}
	if _, err := f.ledger.Window(context.Background(), sid, closedWindow+WindowSeconds); err == nil {
		t.Fatalf("no window may follow the closed item of %s", sid)
	}
}

func assertRecordRetired(t *testing.T, f *reporterFixture, sid string) {
	t.Helper()
	if _, err := f.ledger.Get(context.Background(), sid); err == nil {
		t.Fatalf("the closed record %s must be retired", sid)
	}
}

func drainReports(t *testing.T, f *reporterFixture, from int64) {
	t.Helper()
	f.clock.t = from
	for i := 0; i < 3; i++ {
		if err := f.reporter.ReportOnce(context.Background()); err != nil {
			t.Fatalf("the report cycle must succeed while the broker is up: %v", err)
		}
		f.clock.t += WindowSeconds
	}
}

func TestEveryEndingClosesTheOrderAndRetiresTheRecord(t *testing.T) {
	cases := []struct {
		name         string
		intent       bool
		closedWindow int64
	}{
		{name: "broker delete answered 2xx", intent: true, closedWindow: anchor},
		{name: "admin delete", intent: false, closedWindow: anchor + 60},
		{name: "force", intent: false, closedWindow: anchor + 60},
		{name: "delete answered 404", intent: false, closedWindow: anchor + 60},
		{name: "vanish (sandbox gone, no intent)", intent: false, closedWindow: anchor + 60},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, f, sampler := newOrderEndHarness(t)
			if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
				t.Fatal(err)
			}
			ticks := &fixture{ledger: f.ledger, lister: f.lister, clock: f.clock, sampler: sampler}
			runTicks(t, ticks, []int64{anchor, anchor + 15, anchor + 30, anchor + 45}, oneState("started", 4))
			if tc.intent {
				if err := f.ledger.MarkDeleteIntent(context.Background(), "sb"); err != nil {
					t.Fatal(err)
				}
			}
			runTicks(t, ticks, []int64{anchor + 65, anchor + 80}, [][]daytona.Sandbox{})
			assertOrderEnded(t, f, "o-sb", "sb", tc.closedWindow)
			if tc.intent {
				rec, err := f.ledger.Get(context.Background(), "sb")
				if err != nil || !rec.Closed {
					t.Fatalf("the broker delete must close the record: %+v %v", rec, err)
				}
			}
			drainReports(t, f, anchor+125)
			if err := sampler.Tick(context.Background()); err != nil {
				t.Fatalf("the terminating tick: %v", err)
			}
			assertRecordRetired(t, f, "sb")
		})
	}
}

func TestACloseUnsentForSixHoursIsStatedAgainAndDelivered(t *testing.T) {
	fb, f, sampler := newOrderEndHarness(t)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	ticks := &fixture{ledger: f.ledger, lister: f.lister, clock: f.clock, sampler: sampler}
	runTicks(t, ticks, []int64{anchor, anchor + 15}, oneState("started", 2))
	runTicks(t, ticks, []int64{anchor + 60, anchor + 75}, [][]daytona.Sandbox{})
	assertOrderEnded(t, f, "o-sb", "sb", anchor+60)

	const later = anchor + 7*3600
	runTicks(t, ticks, []int64{later, later + 15}, [][]daytona.Sandbox{})
	if _, err := f.ledger.Get(context.Background(), "sb"); err != nil {
		t.Fatalf("a close the broker never saw must keep its record: %v", err)
	}
	f.clock.t = later + 65
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := fb.calls()
	if len(calls) != 1 {
		t.Fatalf("only the restated close may be sent after six hours, saw %d reports", len(calls))
	}
	var body reportBody
	if err := json.Unmarshal(calls[0].body, &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Items) != 1 || body.WindowStart != later || !body.Items[0].Closed || body.Items[0].Present || body.Items[0].RunSecs != 0 {
		t.Fatalf("the close must be stated in the current minute with nothing to bill, got %+v", body)
	}
	runTicks(t, ticks, []int64{later + 75}, [][]daytona.Sandbox{})
	assertRecordRetired(t, f, "sb")
}
