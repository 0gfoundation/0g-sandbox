package acctusage

import (
	"context"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestAKnownIdentityHourStopsNothing(t *testing.T) {
	serve, pin := selfSignedCert(t, "the-broker")
	fb := newPinBroker(t, serve)
	f := reporterOverPins(t, fb.srv.URL, func(context.Context) ([]string, error) { return []string{pin}, nil })
	f.reporter.deps.MaxStaleSecs = 5
	f.reporter.deps.Starts = &Starts{}
	f.lister.frames = [][]daytona.Sandbox{{acct("sb-run", "started"), acct("sb-idle", "started")}}
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-run", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}

	began := f.reporter.deps.Starts.Began()
	takeBack := f.reporter.deps.Starts.Sent("sb-run", began)
	defer takeBack()

	for i := 0; i < 61; i++ {
		f.clock.t += 60
		if err := f.reporter.ReportOnce(context.Background()); err != nil {
			t.Fatalf("a report that both sides sent under the known identity is a success like any other: %v", err)
		}
	}
	if got := len(f.stops.snapshot()); got != 0 {
		t.Fatalf("an hour of successful reports under a known identity stopped something: %v", f.stops.snapshot())
	}
	if f.reporter.Stale(context.Background()) {
		t.Fatal("Stale must be false while the broker answers 200 over the pinned key")
	}
	if got := fb.seen(); got == 0 {
		t.Fatal("the broker must have received the reports of the whole hour")
	}
	if err := f.reporter.deps.Starts.answered("sb-run", func() error {
		_, _ = context.Background(), "broker_unreachable"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := len(f.stops.snapshot()); got != 0 {
		t.Fatalf("a start of the provider's own must keep a stop out of the queue: %v", f.stops.snapshot())
	}

	fb.srv.Close()
	for i := 0; i < 3; i++ {
		f.clock.t += 60
		_ = f.reporter.ReportOnce(context.Background())
	}
	stopped := f.stops.snapshot()
	if len(stopped) != 2 {
		t.Fatalf("once the broker is away too, everything must be stopped after ACCOUNT_MAX_STALE_SECS, got %v", stopped)
	}
	seen := map[string]bool{}
	for _, s := range stopped {
		if s != "sb-run|broker_unreachable" && s != "sb-idle|broker_unreachable" {
			t.Fatalf("unexpected stop record %q", s)
		}
		if seen[s] {
			t.Fatalf("a sandbox was stopped twice: %v", stopped)
		}
		seen[s] = true
	}
	if !f.reporter.Stale(context.Background()) {
		t.Fatal("Stale must be true once the broker itself is unreachable for the limit")
	}
}
