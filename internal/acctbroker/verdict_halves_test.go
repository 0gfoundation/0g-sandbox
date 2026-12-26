package acctbroker

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// halvesFixture is a broker with so many payers whose verdicts are old, and a
// service whose verdict calls the test answers.
func halvesFixture(t *testing.T, payers int, answer func(context.Context, []VerdictEntry) ([]VerdictAnswer, error)) (*Broker, *SQLiteStore, int64) {
	t.Helper()
	store := n2Open(t, filepath.Join(t.TempDir(), "db"))
	now := int64(1800000600)
	n3SeedPayers(t, store, payers, now-840)
	c := n3ClientFor(0)
	c.singleVerdict = func(context.Context) (Verdict, error) { return Verdict{}, errors.New("connection refused") }
	c.verdictFn = answer
	return n2Broker(store, c, &clockBox{t: time.Unix(now, 0)}), store, now
}

func renewedVerdicts(t *testing.T, store *SQLiteStore, now int64) int {
	t.Helper()
	n := 0
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM triple_verdicts WHERE refreshed_at=?`, now).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// passEnds runs a pass and fails when it has not ended after ten seconds.
func passEnds(t *testing.T, br *Broker, ctx context.Context) {
	t.Helper()
	beginPass(ctx, br)(t)
}

// beginPass begins a pass and gives the function that waits for its end.
func beginPass(ctx context.Context, br *Broker) func(t *testing.T) {
	done := make(chan error, 1)
	go func() { done <- br.RefreshOpenOrderTriples(ctx) }()
	return func(t *testing.T) {
		t.Helper()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second * raceSlowdown):
			t.Fatal("the pass does not end")
		}
	}
}

func TestAPassEndsWhenEveryCallIsRefused(t *testing.T) {
	var calls atomic.Int64
	br, store, now := halvesFixture(t, 1000, func(_ context.Context, e []VerdictEntry) ([]VerdictAnswer, error) {
		calls.Add(1)
		if len(e) > 1 {
			return nil, ErrRefused
		}
		return n3Answers(e), nil
	})
	passEnds(t, br, context.Background())
	if n := renewedVerdicts(t, store, now); n != 1000 {
		t.Fatalf("%d verdicts are new, want all 1000: each is taken when it is asked for alone", n)
	}
	if n := calls.Load(); n != 10*199 {
		t.Fatalf("%d calls, want 199 for each hundred", n)
	}
}

func TestNeverMoreThanFourVerdictCallsAtOnce(t *testing.T) {
	var mu sync.Mutex
	running, most := 0, 0
	br, store, now := halvesFixture(t, 1200, func(_ context.Context, e []VerdictEntry) ([]VerdictAnswer, error) {
		mu.Lock()
		running++
		most = max(most, running)
		mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		if len(e) > 25 {
			return nil, ErrRefused
		}
		return n3Answers(e), nil
	})
	passEnds(t, br, context.Background())
	if n := renewedVerdicts(t, store, now); n != 1200 {
		t.Fatalf("%d verdicts are new, want all 1200", n)
	}
	if most != verdictCallsAtOnce {
		t.Fatalf("%d verdict calls at once, want %d", most, verdictCallsAtOnce)
	}
}

func TestAPassWithoutTimeLeftAsksNoMoreHalves(t *testing.T) {
	ctx, end := context.WithCancel(context.Background())
	var calls atomic.Int64
	br, store, now := halvesFixture(t, 1000, func(context.Context, []VerdictEntry) ([]VerdictAnswer, error) {
		calls.Add(1)
		end()
		return nil, ErrRefused
	})
	passEnds(t, br, ctx)
	if n := calls.Load(); n > int64(verdictCallsAtOnce) {
		t.Fatalf("%d calls although the pass had no time left after the first, want at most %d", n, verdictCallsAtOnce)
	}
	if n := renewedVerdicts(t, store, now); n != 0 {
		t.Fatalf("%d verdicts are new although every call was refused", n)
	}
}
