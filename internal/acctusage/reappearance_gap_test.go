package acctusage

import (
	"context"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestReappearanceAfterALongGapIsBilledAsNotRunning(t *testing.T) {
	f := newFixture(t)
	alerter := &recordingAlerter{}
	f.sampler = samplerWithLookup(t, f, alerter, brokenGetter)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	started := [][]daytona.Sandbox{{acct("sb", "started")}}
	runTicks(t, f, []int64{anchor}, started)
	runTicks(t, f, []int64{anchor + 15, anchor + 75, anchor + 135, anchor + 195, anchor + 255, anchor + 315, anchor + 375}, [][]daytona.Sandbox{{}})
	runTicks(t, f, []int64{anchor + 435}, started)
	for _, start := range []int64{anchor + 60, anchor + 120, anchor + 180, anchor + 240, anchor + 300, anchor + 360} {
		w := mustWindow(t, f, start)
		if w.RunSecs != 0 {
			t.Fatalf("a gap of more than five minutes must be billed as not running, window %d has run_secs %d", start, w.RunSecs)
		}
		if !w.Present {
			t.Fatalf("a gap of more than five minutes must stay present, window %d is absent", start)
		}
	}
	if n := alerter.countKind("acctusage_reappearance_gap"); n != 1 {
		t.Fatalf("a reappearance after more than five minutes must alert once, got %d", n)
	}
}

func TestReappearanceAfterAShortGapStillBillsRunning(t *testing.T) {
	f := newFixture(t)
	alerter := &recordingAlerter{}
	f.sampler = samplerWithLookup(t, f, alerter, brokenGetter)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	started := [][]daytona.Sandbox{{acct("sb", "started")}}
	runTicks(t, f, []int64{anchor}, started)
	runTicks(t, f, []int64{anchor + 15, anchor + 75, anchor + 135}, [][]daytona.Sandbox{{}})
	runTicks(t, f, []int64{anchor + 195}, started)
	w := mustWindow(t, f, anchor+60)
	if w.RunSecs != WindowSeconds {
		t.Fatalf("a gap of three minutes must still bill the full minute, got run_secs %d", w.RunSecs)
	}
	if n := alerter.countKind("acctusage_reappearance_gap"); n != 0 {
		t.Fatalf("a short gap must not raise the reappearance alert, got %d", n)
	}
}
