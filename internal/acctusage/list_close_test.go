package acctusage

import (
	"context"
	"fmt"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"go.uber.org/zap"
)

type stubGetter struct {
	sb  *daytona.Sandbox
	err error
}

func (g stubGetter) GetSandbox(context.Context, string) (*daytona.Sandbox, error) {
	return g.sb, g.err
}

var aliveGetter = stubGetter{sb: &daytona.Sandbox{ID: "sb", State: "started"}}
var goneGetter = stubGetter{err: fmt.Errorf("daytona GetSandbox sb: %w", daytona.ErrNotFound)}
var brokenGetter = stubGetter{err: fmt.Errorf("daytona GetSandbox sb: dial tcp: connection refused")}

func samplerWithLookup(t *testing.T, f *fixture, alerter *recordingAlerter, lookup SandboxGetter) *Sampler {
	t.Helper()
	s := NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	s.Lookup = lookup
	return s
}

func TestMissingLiveSandboxKeepsItsLastSample(t *testing.T) {
	f := newFixture(t)
	f.sampler = samplerWithLookup(t, f, &recordingAlerter{}, aliveGetter)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})
	runTicks(t, f, []int64{anchor + 15}, [][]daytona.Sandbox{{}})
	rec, err := f.ledger.Get(context.Background(), "sb")
	if err != nil || rec.Closed {
		t.Fatalf("a sandbox missing from one list while it is alive must keep its record open: %+v %v", rec, err)
	}
	if order, ok := f.ledger.GetOrderState(context.Background(), "o-sb"); ok && order.State == "closed" {
		t.Fatal("no order may be closed while the sandbox is not confirmed gone")
	}
	runTicks(t, f, []int64{anchor + 30}, [][]daytona.Sandbox{{acct("sb", "started")}})
	w := mustWindow(t, f, anchor)
	if w.RunSecs != 2*TickIntervalSeconds || w.Closed {
		t.Fatalf("sampling must continue around the miss, got %+v", w)
	}
}

func TestMissingSandboxClosesOnlyWhenConfirmedGone(t *testing.T) {
	t.Run("get answers 404", func(t *testing.T) {
		f := newFixture(t)
		f.sampler = samplerWithLookup(t, f, &recordingAlerter{}, goneGetter)
		if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
			t.Fatal(err)
		}
		runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})
		runTicks(t, f, []int64{anchor + 15, anchor + 30}, [][]daytona.Sandbox{{}, {}})
		rec, err := f.ledger.Get(context.Background(), "sb")
		if err != nil || !rec.Closed {
			t.Fatalf("a 404 from GetSandbox must close the record in that window: %+v %v", rec, err)
		}
		w := mustWindow(t, f, anchor)
		if !w.Closed {
			t.Fatalf("the window of the 404 must carry the closed item: %+v", w)
		}
		if order, ok := f.ledger.GetOrderState(context.Background(), "o-sb"); !ok || order.State != "closed" {
			t.Fatalf("the order key must be closed, got %+v %v", order, ok)
		}
	})
	t.Run("get errors", func(t *testing.T) {
		f := newFixture(t)
		alerter := &recordingAlerter{}
		f.sampler = samplerWithLookup(t, f, alerter, brokenGetter)
		if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
			t.Fatal(err)
		}
		runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})
		for i := 1; i <= 3; i++ {
			runTicks(t, f, []int64{anchor + int64(i)*15}, [][]daytona.Sandbox{{}})
			if rec, err := f.ledger.Get(context.Background(), "sb"); err != nil || rec.Closed {
				t.Fatalf("a missing sandbox with an erroring lookup must not close, got %+v %v", rec, err)
			}
		}
		runTicks(t, f, []int64{anchor + 615}, [][]daytona.Sandbox{{}})
		rec, err := f.ledger.Get(context.Background(), "sb")
		if err != nil || rec.Closed {
			t.Fatalf("a missing sandbox with an erroring lookup must never close on misses alone: %+v %v", rec, err)
		}
		if n := alerter.countKind("acctusage_missing_unconfirmed"); n != 1 {
			t.Fatalf("ten minutes missing and unconfirmed must alert once, got %d", n)
		}
	})
}

