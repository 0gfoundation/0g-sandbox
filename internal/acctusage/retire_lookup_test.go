package acctusage

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"go.uber.org/zap"
)

type stateGetter struct {
	sb  *daytona.Sandbox
	err error
}

func (g stateGetter) GetSandbox(context.Context, string) (*daytona.Sandbox, error) {
	if g.err != nil {
		return nil, g.err
	}
	if g.sb == nil {
		return nil, fmt.Errorf("daytona GetSandbox: %w", daytona.ErrNotFound)
	}
	return g.sb, nil
}

func labellessRunning(id string) daytona.Sandbox {
	return daytona.Sandbox{ID: id, State: "started"}
}

func TestRetireLookupRefusesARunningSandboxThatLostItsLabels(t *testing.T) {
	f := newFixture(t)
	alerter := &detailAlerter{}
	f.sampler = samplerWithAlerter(t, f, alerter, stateGetter{sb: &daytona.Sandbox{ID: "sb", State: "started"}})
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{labellessRunning("sb")}})

	res, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "stuck"})
	if err == nil {
		t.Fatalf("retire of a running sandbox found by id must be refused, got %+v", res)
	}
	var exists *SandboxExistsError
	if !errors.As(err, &exists) || exists.State != "started" {
		t.Fatalf("retire must refuse with the sandbox's state, got %v", err)
	}
	rec, gerr := f.ledger.Get(context.Background(), "sb")
	if gerr != nil || rec.Closed {
		t.Fatalf("a refused retire must leave the record open, got %+v %v", rec, gerr)
	}
}

func TestRetireForceQueuesAStopAndClosesTheRecord(t *testing.T) {
	f := newFixture(t)
	alerter := &detailAlerter{}
	f.sampler = samplerWithAlerter(t, f, alerter, stateGetter{sb: &daytona.Sandbox{ID: "sb", State: "started"}})
	stops := &stopRecorder{}
	f.sampler.QueueStop = stops.queueStop
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{labellessRunning("sb")}})

	res, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "stuck", Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Record == nil || !res.Record.Closed {
		t.Fatalf("a forced retire must close the record, got %+v", res)
	}
	if !res.StopQueued {
		t.Fatalf("a forced retire must report the queued stop, got %+v", res)
	}
	got := stops.snapshot()
	if len(got) != 1 || got[0] != "sb|order_closed" {
		t.Fatalf("a forced retire must queue exactly one stop for the sandbox, got %v", got)
	}
	if order, ok, _ := f.ledger.OrderState(context.Background(), "o-sb"); !ok || order.State != "closed" {
		t.Fatalf("the order key must be closed after a forced retire, got %+v %v", order, ok)
	}
	ev := alerter.first(alert.Kind("acctusage_order_retired"))
	if ev == nil || ev.fields["order"] != "o-sb" || ev.fields["sandbox"] != "sb" || ev.fields["forced"] != true {
		t.Fatalf("the retire alert must name the forced stop, got %+v", ev)
	}
}

func TestRetireLookup404RetiresTheRecord(t *testing.T) {
	f := newFixture(t)
	alerter := &detailAlerter{}
	f.sampler = samplerWithAlerter(t, f, alerter, stateGetter{})
	stops := &stopRecorder{}
	f.sampler.QueueStop = stops.queueStop
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})

	res, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "gone"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Record == nil || !res.Record.Closed {
		t.Fatalf("retire must close the record, got %+v", res)
	}
	if res.StopQueued || stops.snapshot() != nil {
		t.Fatalf("a plain retire of a gone sandbox must queue no stop, got %+v %v", res, stops.snapshot())
	}
}

func TestRetireLookupErrorLeavesTheRecordUntouched(t *testing.T) {
	f := newFixture(t)
	alerter := &detailAlerter{}
	f.sampler = samplerWithAlerter(t, f, alerter,
		stateGetter{err: fmt.Errorf("daytona GetSandbox sb: dial tcp: connection refused")})
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})
	f.clock.t = anchor + 15

	res, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "stuck"})
	if res != nil || !errors.Is(err, ErrLookupUnavailable) {
		t.Fatalf("a lookup error must refuse retire with the lookup-unavailable error, got %+v %v", res, err)
	}
	rec, gerr := f.ledger.Get(context.Background(), "sb")
	if gerr != nil || rec.Closed {
		t.Fatalf("a failed lookup must leave the record open, got %+v %v", rec, gerr)
	}
	if order, ok, _ := f.ledger.OrderState(context.Background(), "o-sb"); !ok || order.State == "closed" {
		t.Fatalf("a failed lookup must leave the order open, got %+v %v", order, ok)
	}
	if alerter.first(alert.Kind("acctusage_order_retired")) != nil {
		t.Fatal("a failed lookup must raise no retire alert")
	}
}

func TestClosedOrderStopFindsALabelLessSandboxInTheRawList(t *testing.T) {
	f := newFixture(t)
	alerter := &detailAlerter{}
	stops := &stopRecorder{}
	f.sampler = NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	f.sampler.QueueStop = stops.queueStop
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	rec, err := f.ledger.Get(context.Background(), "sb")
	if err != nil {
		t.Fatal(err)
	}
	rec.Closed = true
	if err := f.ledger.Save(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	closedOrderKey(t, f, "o-sb", "sb", anchor-700)

	f.lister.frames = [][]daytona.Sandbox{{labellessRunning("sb")}}
	f.clock.t = anchor
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := stops.snapshot(); len(got) != 1 || got[0] != "sb|order_closed" {
		t.Fatalf("the closed-order stop must act on a sandbox found by id whatever its labels, got %v", got)
	}
}
