package acctusage

import (
	"context"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/redis/go-redis/v9"
)

func brokenLedger() *Ledger {
	return NewLedger(redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 50 * time.Millisecond}))
}

func TestStalenessReadErrorStopsNothing(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	f.lister.frames = [][]daytona.Sandbox{{acct("sb-live", "started")}}
	f.reporter.startedAt = anchor - 3600
	f.clock.t = anchor + 700
	f.reporter.deps.Ledger = brokenLedger()

	if err := f.reporter.ReportOnce(context.Background()); err == nil {
		t.Fatal("a cycle whose store is unreadable must fail")
	}
	if stops := f.stops.snapshot(); len(stops) != 0 {
		t.Fatalf("an unreadable stale input must stop nothing, got %v", stops)
	}

	f.reporter.deps.Ledger = f.ledger
	if err := f.ledger.MarkReportOK(context.Background(), anchor+690); err != nil {
		t.Fatal(err)
	}
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if stops := f.stops.snapshot(); len(stops) != 0 {
		t.Fatalf("a good read after an unreadable one must behave normally, got %v", stops)
	}
}
