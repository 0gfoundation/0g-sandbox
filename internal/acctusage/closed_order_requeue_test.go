package acctusage

import (
	"context"
	"sync"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"go.uber.org/zap"
)

func TestFailedClosedOrderStopIsAskedAgainAtFiveMinutes(t *testing.T) {
	f := newFixture(t)
	alerter := &recordingAlerter{}
	f.sampler = NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	var mu sync.Mutex
	var calls []int64
	failFirst := true
	f.sampler.QueueStop = func(_ context.Context, _, _ string) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, f.clock.t)
		if failFirst {
			failFirst = false
			return context.DeadlineExceeded
		}
		return nil
	}
	closedOrderKey(t, f, "o-old", "sb-live", anchor-15*60)
	live := []daytona.Sandbox{closedOrderSandbox("sb-live", "o-old", "started")}

	for _, ts := range []int64{anchor, anchor + 15, anchor + 30, anchor + 299, anchor + 300} {
		f.clock.t = ts
		f.lister.frames = [][]daytona.Sandbox{live}
		if err := f.sampler.Tick(context.Background()); err != nil {
			t.Fatalf("tick at %d: %v", ts, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("the stop of a closed order's failed-attempt sandbox must be re-queued at five minutes, calls at %v", calls)
	}
	if calls[1]-calls[0] < 300 {
		t.Fatalf("the second stop attempt must come five minutes after the failed one, calls at %v", calls)
	}
}

func TestClosedRecordWithStartedSandboxIsStopped(t *testing.T) {
	f := newFixture(t)
	alerter := &recordingAlerter{}
	f.sampler = NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	var mu sync.Mutex
	var calls []string
	f.sampler.QueueStop = func(_ context.Context, sandboxID, reason string) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, sandboxID+"|"+reason)
		return nil
	}
	rec := seeded("sb-unclosed")
	if err := f.ledger.Create(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	rec.Closed = true
	if err := f.ledger.Save(context.Background(), &rec); err != nil {
		t.Fatal(err)
	}
	closedOrderKey(t, f, "o-sb-unclosed", "sb-unclosed", anchor-120)
	f.lister.frames = [][]daytona.Sandbox{{acct("sb-unclosed", "started")}}
	for _, ts := range []int64{anchor, anchor + 15} {
		f.clock.t = ts
		if err := f.sampler.Tick(context.Background()); err != nil {
			t.Fatalf("tick at %d: %v", ts, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 || calls[0] != "sb-unclosed|order_closed" {
		t.Fatalf("a closed record whose sandbox is still started must queue its stop once, got %v", calls)
	}
}
