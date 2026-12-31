package acctusage

import (
	"context"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"go.uber.org/zap"
)

type slowLister struct {
	frames [][]daytona.Sandbox
	delay  time.Duration
}

func (l *slowLister) ListSandboxes(context.Context) ([]daytona.Sandbox, error) {
	time.Sleep(l.delay)
	if len(l.frames) == 0 {
		return nil, nil
	}
	return l.frames[len(l.frames)-1], nil
}

func TestARetireWaitingThroughOverrunningTicksGetsItsTurn(t *testing.T) {
	f := newFixture(t)
	lister := &slowLister{delay: 120 * time.Millisecond, frames: [][]daytona.Sandbox{{acct("sb", "started")}}}
	alerter := &detailAlerter{}
	f.sampler = NewSampler(f.ledger, lister, f.clock, zap.NewNop(), alerter)
	f.sampler.Lookup = goneGetter
	f.sampler.RetireLockWait = 4 * time.Second
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}

	churnDone := make(chan struct{})
	go func() {
		for i := 0; i < 60; i++ {
			f.sampler.Tick(context.Background()) //nolint:errcheck
		}
		close(churnDone)
	}()
	time.Sleep(300 * time.Millisecond)

	retireDone := make(chan error, 1)
	go func() {
		_, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "fair"})
		retireDone <- err
	}()
	select {
	case err := <-retireDone:
		if err != nil {
			t.Fatalf("a retire waiting through overrunning ticks must get the next turn, got %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("the retire never got the lock while the ticks kept overrunning")
	}
	rec, err := f.ledger.Get(context.Background(), "sb")
	if err != nil || !rec.Closed {
		t.Fatalf("the retire that took its turn must close the record, got %+v %v", rec, err)
	}
	<-churnDone
}
