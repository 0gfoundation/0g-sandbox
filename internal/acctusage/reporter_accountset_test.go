package acctusage

import (
	"context"
	"net/http"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func unlabelledRecordSandbox(t *testing.T, f *reporterFixture, sid string, closed bool) {
	t.Helper()
	rec := seeded(sid)
	rec.Closed = closed
	if err := f.ledger.Create(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
}

func TestAStopVerdictReachesASandboxThatLostItsLabels(t *testing.T) {
	fb := newFakeBroker(t)
	fb.mu.Lock()
	fb.response = `{"sandboxes":{"sb-nolabel":{"verdict":"stop","reason":"unknown_order"},"sb-closedrec":{"verdict":"stop","reason":"unknown_order"},"sb-wallet":{"verdict":"stop","reason":"unknown_order"}}}`
	fb.mu.Unlock()
	f := newReporterFixture(t, fb.srv.URL)
	f.lister.frames = [][]daytona.Sandbox{{
		{ID: "sb-nolabel", State: "started", Labels: map[string]string{"daytona-owner": "acct:acc-1"}},
		{ID: "sb-closedrec", State: "started", Labels: map[string]string{"daytona-owner": "acct:acc-1"}},
		{ID: "sb-wallet", State: "started", Labels: map[string]string{"daytona-owner": "0xW", "0g-billing": "wallet"}},
	}}
	unlabelledRecordSandbox(t, f, "sb-nolabel", false)
	unlabelledRecordSandbox(t, f, "sb-closedrec", true)
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-nolabel", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-closedrec", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 120

	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	stops := f.stops.snapshot()
	if len(stops) != 1 || stops[0] != "sb-nolabel|unknown_order" {
		t.Fatalf("a stop verdict must reach the sandbox with an open record and lost labels, and only it, got %v", stops)
	}
}

func TestTheStaleSweepReachesASandboxThatLostItsLabels(t *testing.T) {
	fb := newFakeBroker(t)
	fb.mu.Lock()
	fb.status = http.StatusInternalServerError
	fb.mu.Unlock()
	f := newReporterFixture(t, fb.srv.URL)
	f.lister.frames = [][]daytona.Sandbox{{
		{ID: "sb-nolabel", State: "started", Labels: map[string]string{"daytona-owner": "acct:acc-1"}},
		{ID: "sb-wallet", State: "started", Labels: map[string]string{"daytona-owner": "0xW", "0g-billing": "wallet"}},
	}}
	unlabelledRecordSandbox(t, f, "sb-nolabel", false)
	unlabelledRecordSandbox(t, f, "sb-closedrec", true)
	f.lister.frames[0] = append(f.lister.frames[0], daytona.Sandbox{
		ID: "sb-closedrec", State: "started", Labels: map[string]string{"daytona-owner": "acct:acc-1"},
	})
	if err := f.ledger.MarkReportOK(context.Background(), anchor); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 601

	if err := f.reporter.ReportOnce(context.Background()); err == nil {
		t.Fatal("a failing broker must fail the report cycle")
	}
	stops := f.stops.snapshot()
	if len(stops) != 1 || stops[0] != "sb-nolabel|broker_unreachable" {
		t.Fatalf("the stale sweep must stop the started sandbox with an open record and lost labels, and only it, got %v", stops)
	}
}
