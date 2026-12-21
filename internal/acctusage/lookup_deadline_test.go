package acctusage

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

type hangingGetter struct {
	mu        sync.Mutex
	clock     *fakeClock
	advance   int64
	calls     int
	deadlines []time.Time
}

func (g *hangingGetter) GetSandbox(ctx context.Context, id string) (*daytona.Sandbox, error) {
	g.mu.Lock()
	g.calls++
	if dl, ok := ctx.Deadline(); ok {
		g.deadlines = append(g.deadlines, dl)
	}
	g.clock.t += g.advance
	advance := g.advance
	g.mu.Unlock()
	_ = advance
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(150 * time.Millisecond):
		return nil, fmt.Errorf("daytona GetSandbox %s: still hanging", id)
	}
}

func (g *hangingGetter) lookupCalls() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

func thirtyIDs() []string {
	ids := make([]string, 30)
	for i := range ids {
		ids[i] = fmt.Sprintf("sb-%02d", i)
	}
	return ids
}

func closedWindowPastAck(t *testing.T, f *fixture, id string, acked int64) time.Duration {
	t.Helper()
	for offset := int64(60); offset <= 600; offset += 60 {
		w, err := f.ledger.Window(context.Background(), id, acked+offset)
		if err == nil {
			if !w.Closed {
				t.Fatalf("the close window of %s must carry the closed item: %+v", id, w)
			}
			return 0
		}
	}
	t.Fatalf("the close of %s must land in a window recomputed past the acknowledged one", id)
	return 0
}

func TestTickWithHangingLookupsStaysBounded(t *testing.T) {
	f := newFixture(t)
	getter := &hangingGetter{clock: f.clock, advance: 60}
	f.sampler = samplerWithLookup(t, f, &recordingAlerter{}, getter)

	for _, id := range thirtyIDs() {
		rec := seeded(id)
		rec.AckedWindow = anchor
		if err := f.ledger.Create(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
		f.sampler.missing[id] = 3
	}
	f.lister.frames = [][]daytona.Sandbox{{}}
	f.clock.t = anchor + 30

	started := time.Now()
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed >= TickInterval {
		t.Fatalf("the tick must end within its period even with a hanging lookup, took %s", elapsed)
	}
	if calls := getter.lookupCalls(); calls != 10 {
		t.Fatalf("at most 10 lookups may run in one tick, the rest wait for the next tick, got %d calls", calls)
	}
	for _, id := range thirtyIDs() {
		rec, err := f.ledger.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if !rec.Closed {
			t.Fatalf("a fourth miss must close %s even when its lookup was skipped: %+v", id, rec)
		}
		if w, werr := f.ledger.Window(context.Background(), id, anchor); werr == nil {
			t.Fatalf("no write may land in the acknowledged window of %s: %+v", id, w)
		}
		closedWindowPastAck(t, f, id, anchor)
	}
}

func TestConfirmationLookupCarriesAShortDeadline(t *testing.T) {
	f := newFixture(t)
	getter := &hangingGetter{clock: f.clock}
	f.sampler = samplerWithLookup(t, f, &recordingAlerter{}, getter)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	f.lister.frames = [][]daytona.Sandbox{{}}
	f.clock.t = anchor
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := f.sampler.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(getter.deadlines) == 0 {
		t.Fatal("every confirmation lookup must carry a deadline")
	}
	for _, dl := range getter.deadlines {
		if remaining := time.Until(dl); remaining <= 0 || remaining > 3*time.Second+50*time.Millisecond {
			t.Fatalf("a confirmation lookup deadline must be at most 3s away, got %v", remaining)
		}
	}
}
