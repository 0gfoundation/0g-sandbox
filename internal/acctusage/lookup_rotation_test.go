package acctusage

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

type hangingBlockGetter struct {
	mu    sync.Mutex
	calls []string
}

func (g *hangingBlockGetter) GetSandbox(ctx context.Context, id string) (*daytona.Sandbox, error) {
	g.mu.Lock()
	g.calls = append(g.calls, id)
	g.mu.Unlock()
	<-ctx.Done()
	return nil, ctx.Err()
}

func (g *hangingBlockGetter) snapshot() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.calls...)
}

func TestMissingLookupsRunConcurrentlyAndRotate(t *testing.T) {
	f := newFixture(t)
	getter := &hangingBlockGetter{}
	f.sampler = samplerWithLookup(t, f, &recordingAlerter{}, getter)
	for _, id := range thirtyIDs() {
		if err := f.ledger.Create(context.Background(), seeded(id)); err != nil {
			t.Fatal(err)
		}
	}
	f.lister.frames = [][]daytona.Sandbox{{}}

	for i := 0; i < 3; i++ {
		f.clock.t = anchor + int64(i)*15
		started := time.Now()
		if err := f.sampler.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(started); elapsed >= 4*time.Second {
			t.Fatalf("a tick with hanging lookups must stay within 3s of lookup deadline, tick %d took %s", i, elapsed)
		}
	}

	seen := map[string]int{}
	for _, id := range getter.snapshot() {
		seen[id]++
	}
	if len(seen) != 30 {
		t.Fatalf("after three ticks every missing record must have been looked up once, got %d distinct ids", len(seen))
	}
	for _, id := range thirtyIDs() {
		if seen[id] != 1 {
			t.Fatalf("%s must be looked up exactly once across three ticks, got %d", id, seen[id])
		}
	}
	for _, id := range thirtyIDs() {
		rec, err := f.ledger.Get(context.Background(), id)
		if err != nil || rec.Closed {
			t.Fatalf("a hanging lookup must leave %s open: %+v %v", id, rec, err)
		}
	}
}
