package acctusage

import (
	"context"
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

func TestExpiryOfTheLastUnsentWindowClosesTheOrderAndRetiresTheRecord(t *testing.T) {
	_, f, sampler := newOrderEndHarness(t)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	ticks := &fixture{ledger: f.ledger, lister: f.lister, clock: f.clock, sampler: sampler}
	runTicks(t, ticks, []int64{anchor, anchor + 15}, oneState("started", 2))
	runTicks(t, ticks, []int64{anchor + 60, anchor + 75}, [][]daytona.Sandbox{})
	assertOrderEnded(t, f, "o-sb", "sb", anchor+60)

	f.clock.t = anchor + 7*3600
	if err := sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertRecordRetired(t, f, "sb")
}
