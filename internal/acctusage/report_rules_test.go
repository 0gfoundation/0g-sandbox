package acctusage

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestAMinuteIsReportedOnlyWhenItIsOver(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 45, false)); err != nil {
		t.Fatal(err)
	}
	reported := func(at int64) bool {
		f.clock.t = at
		if err := f.reporter.ReportOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		for _, c := range fb.calls() {
			var body reportBody
			if err := json.Unmarshal(c.body, &body); err != nil {
				t.Fatal(err)
			}
			if body.WindowStart == anchor && len(body.Items) == 1 {
				return true
			}
		}
		return false
	}
	if reported(anchor + 59) {
		t.Fatal("a minute went out a second before its end")
	}
	if !reported(anchor + 60) {
		t.Fatal("the finished minute was not reported")
	}
}

func TestReportsThatAreOnlyRefusedDoNotKeepSandboxesRunning(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	f.lister.frames = [][]daytona.Sandbox{{acct("sb-1", "started")}}
	if err := f.ledger.MarkReportOK(context.Background(), anchor); err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	fb.status = http.StatusBadRequest
	fb.mu.Unlock()
	for at := int64(anchor + 60); at <= anchor+600; at += 60 {
		if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", at-60, 60, false)); err != nil {
			t.Fatal(err)
		}
		f.clock.t = at
		if err := f.reporter.ReportOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.stops.snapshot(); len(got) != 0 {
		t.Fatalf("stopped within ten minutes: %v", got)
	}
	f.clock.t = anchor + 660
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.stops.snapshot(); len(got) != 1 || got[0] != "sb-1|broker_unreachable" {
		t.Fatalf("after ten minutes of refused reports the provider stopped %v, want its account sandbox", got)
	}
}
