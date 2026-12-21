package acctusage

import (
	"context"
	"sync"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

type switchableGetter struct {
	mu    sync.Mutex
	inner SandboxGetter
}

func (g *switchableGetter) GetSandbox(ctx context.Context, id string) (*daytona.Sandbox, error) {
	g.mu.Lock()
	inner := g.inner
	g.mu.Unlock()
	return inner.GetSandbox(ctx, id)
}

func (g *switchableGetter) set(inner SandboxGetter) {
	g.mu.Lock()
	g.inner = inner
	g.mu.Unlock()
}

func TestAnAliveLookupResetsTheMissCounter(t *testing.T) {
	f := newFixture(t)
	getter := &switchableGetter{inner: brokenGetter}
	alerter := &recordingAlerter{}
	f.sampler = samplerWithLookup(t, f, alerter, getter)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}

	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})
	getter.set(brokenGetter)
	runTicks(t, f, []int64{anchor + 15, anchor + 30, anchor + 45}, [][]daytona.Sandbox{{}, {}, {}})
	if rec, err := f.ledger.Get(context.Background(), "sb"); err != nil || rec.Closed {
		t.Fatalf("three misses with an erroring lookup must not close: %+v %v", rec, err)
	}

	getter.set(aliveGetter)
	runTicks(t, f, []int64{anchor + 60}, [][]daytona.Sandbox{{}})
	rec, err := f.ledger.Get(context.Background(), "sb")
	if err != nil || rec.Closed {
		t.Fatalf("a sandbox whose lookup answers 200 must not be closed: %+v %v", rec, err)
	}

	getter.set(brokenGetter)
	runTicks(t, f, []int64{anchor + 75, anchor + 90, anchor + 105}, [][]daytona.Sandbox{{}, {}, {}})
	if rec, err := f.ledger.Get(context.Background(), "sb"); err != nil || rec.Closed {
		t.Fatalf("the miss counter must restart from zero after an alive lookup, three misses must not close: %+v %v", rec, err)
	}
	runTicks(t, f, []int64{anchor + 120}, [][]daytona.Sandbox{{}})
	if rec, err := f.ledger.Get(context.Background(), "sb"); err != nil || !rec.Closed {
		t.Fatalf("four consecutive misses after an alive lookup must close: %+v %v", rec, err)
	}

	runTicks(t, f, []int64{anchor + 135}, [][]daytona.Sandbox{{acct("sb", "started")}})
}
