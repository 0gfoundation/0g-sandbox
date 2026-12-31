package acctusage

import (
	"context"
	"net/http"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestStaleStopIsRequeuedEveryFiveMinutes(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	f.lister.frames = [][]daytona.Sandbox{{acct("sb-keep", "started")}}
	if err := f.ledger.MarkReportOK(context.Background(), anchor); err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	fb.status = http.StatusInternalServerError
	fb.mu.Unlock()
	for _, at := range []int64{anchor + 601, anchor + 721, anchor + 841} {
		f.clock.t = at
		if err := f.reporter.ReportOnce(context.Background()); err == nil {
			t.Fatal("a failing broker must fail the report cycle")
		}
	}
	stops := f.stops.snapshot()
	if len(stops) != 1 || stops[0] != "sb-keep|broker_unreachable" {
		t.Fatalf("within five minutes a stale stop is queued once, got %v", stops)
	}

	f.clock.t = anchor + 901
	if err := f.reporter.ReportOnce(context.Background()); err == nil {
		t.Fatal("a failing broker must fail the report cycle")
	}
	stops = f.stops.snapshot()
	if len(stops) != 2 || stops[1] != "sb-keep|broker_unreachable" {
		t.Fatalf("a still-started sandbox must be re-queued every five minutes while stale, got %v", stops)
	}
}
