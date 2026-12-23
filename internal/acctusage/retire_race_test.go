package acctusage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"go.uber.org/zap"
)

type hookLister struct {
	frames  [][]daytona.Sandbox
	blockOn int
	entered chan struct{}
	block   chan struct{}
	calls   int
}

func (l *hookLister) ListSandboxes(context.Context) ([]daytona.Sandbox, error) {
	l.calls++
	frame := []daytona.Sandbox{}
	if l.calls <= len(l.frames) {
		frame = l.frames[l.calls-1]
	} else if len(l.frames) > 0 {
		frame = l.frames[len(l.frames)-1]
	}
	if l.blockOn != 0 && l.calls == l.blockOn {
		l.entered <- struct{}{}
		<-l.block
	}
	return frame, nil
}

type hookGetter struct {
	entered chan struct{}
	block   chan struct{}
}

func (g *hookGetter) enter() {
	select {
	case g.entered <- struct{}{}:
	default:
	}
}

func (g *hookGetter) GetSandbox(context.Context, string) (*daytona.Sandbox, error) {
	g.enter()
	<-g.block
	return nil, daytona.ErrNotFound
}

func onceSignal(ch chan struct{}) func() {
	return func() {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (s *Sampler) tickInBackground() chan error {
	done := make(chan error)
	go func() { done <- s.Tick(context.Background()) }()
	return done
}

func TestRetireDuringATickIsSerialized(t *testing.T) {
	f := newFixture(t)
	lister := &hookLister{
		frames:  [][]daytona.Sandbox{{acct("sb", "started")}, {acct("sb", "started")}},
		blockOn: 2, entered: make(chan struct{}), block: make(chan struct{}),
	}
	getter := &hookGetter{entered: make(chan struct{}, 1), block: make(chan struct{})}
	waited := make(chan struct{}, 1)
	f.sampler = NewSampler(f.ledger, lister, f.clock, zap.NewNop(), nil)
	f.sampler.Lookup = getter
	f.sampler.lockWaited = onceSignal(waited)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}

	f.clock.t = anchor + 195
	tickDone := f.sampler.tickInBackground()
	<-lister.entered

	retireDone := make(chan error, 1)
	go func() {
		_, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "race"})
		retireDone <- err
	}()
	select {
	case <-getter.entered:
	case <-waited:
	case <-time.After(2 * time.Second):
		t.Fatal("neither the lookup nor the lock wait fired")
	}
	close(lister.block)
	if err := <-tickDone; err != nil {
		t.Fatal(err)
	}
	close(getter.block)
	if err := <-retireDone; err != nil {
		t.Fatal(err)
	}

	rec, err := f.ledger.Get(context.Background(), "sb")
	if err != nil {
		t.Fatal(err)
	}
	if !rec.Closed {
		t.Fatalf("the record must stay closed after a retire during a tick, got %+v", rec)
	}
	if rec.LastSampleAt != anchor+195 {
		t.Fatalf("the retire must not clobber the tick's sample bookkeeping, got %+v", rec)
	}
	wins, err := f.ledger.QueuedWindows(context.Background(), anchor, anchor+300)
	if err != nil {
		t.Fatal(err)
	}
	closed := 0
	for _, w := range wins {
		if w.Closed {
			closed++
		}
	}
	if closed != 1 {
		t.Fatalf("exactly one closed window must exist, got %d: %+v", closed, wins)
	}
}

func TestRetireWaitsAtMostTheLockWaitForTheSampler(t *testing.T) {
	f := newFixture(t)
	lister := &hookLister{
		frames:  [][]daytona.Sandbox{{acct("sb", "started")}},
		blockOn: 1, entered: make(chan struct{}), block: make(chan struct{}),
	}
	f.sampler = NewSampler(f.ledger, lister, f.clock, zap.NewNop(), nil)
	f.sampler.Lookup = goneGetter
	f.sampler.RetireLockWait = 100 * time.Millisecond
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor
	tickDone := f.sampler.tickInBackground()
	<-lister.entered

	res, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "busy"})
	if res != nil || !errors.Is(err, ErrLockBusy) {
		t.Fatalf("retire must give up waiting for the sampler, got %+v %v", res, err)
	}
	rec, gerr := f.ledger.Get(context.Background(), "sb")
	if gerr != nil || rec.Closed {
		t.Fatalf("a retire that gave up must leave the record open, got %+v %v", rec, gerr)
	}
	close(lister.block)
	if terr := <-tickDone; terr != nil {
		t.Fatal(terr)
	}
}
