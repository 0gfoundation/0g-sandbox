package acctusage

import (
	"context"
	"errors"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestAnOutageBetweenTheMarkAndTheReappearanceBillsAsRunning(t *testing.T) {
	down := false
	lister := &togglingLister{errList: func() bool { return down }}
	f, alerter := newGapFixture(t, stateGetter{err: errors.New("daytona GetSandbox sb: dial tcp: connection refused")}, lister)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	tickIgnoringErrors(t, f, anchor, []daytona.Sandbox{acct("sb", "started")})
	tickIgnoringErrors(t, f, anchor+15, []daytona.Sandbox{})
	rec, err := f.ledger.Get(context.Background(), "sb")
	if err != nil || rec.MissingSince != anchor+15 {
		t.Fatalf("the absence before the outage must mark the record, got %+v %v", rec, err)
	}
	down = true
	for _, ts := range []int64{anchor + 75, anchor + 150, anchor + 300, anchor + 600} {
		tickIgnoringErrors(t, f, ts, nil)
	}
	down = false
	tickIgnoringErrors(t, f, anchor+660, []daytona.Sandbox{acct("sb", "started")})

	for start := anchor + 60; start <= anchor+600; start += WindowSeconds {
		if w := mustWindow(t, f, start); w.RunSecs != WindowSeconds {
			t.Fatalf("an outage with no successful list after the mark does not prove absence; window %d must bill its run time, got %+v", start, w)
		}
	}
	if n := alerter.count(alert.Kind("acctusage_reappearance_gap")); n != 0 {
		t.Fatalf("an unproven absence must not raise the reappearance alert, got %d", n)
	}
	if n := alerter.count(alert.Kind("acctusage_gap_filled")); n != 1 {
		t.Fatalf("the gap of the outage must be billed under the contract rule with its alert, got %d", n)
	}
}

func TestAbsenceListsExactlyFiveMinutesApartDoNotProveAbsence(t *testing.T) {
	down := false
	lister := &togglingLister{errList: func() bool { return down }}
	f, alerter := newGapFixture(t, stateGetter{err: errors.New("daytona GetSandbox sb: dial tcp: connection refused")}, lister)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	tickIgnoringErrors(t, f, anchor, []daytona.Sandbox{acct("sb", "started")})
	tickIgnoringErrors(t, f, anchor+15, []daytona.Sandbox{})
	tickIgnoringErrors(t, f, anchor+315, []daytona.Sandbox{})
	down = true
	for _, ts := range []int64{anchor + 375, anchor + 480, anchor + 600} {
		tickIgnoringErrors(t, f, ts, nil)
	}
	down = false
	tickIgnoringErrors(t, f, anchor+660, []daytona.Sandbox{acct("sb", "started")})

	for start := anchor + 60; start <= anchor+600; start += WindowSeconds {
		if w := mustWindow(t, f, start); w.RunSecs != WindowSeconds {
			t.Fatalf("absence lists exactly five minutes apart do not prove absence; window %d must bill its run time, got %+v", start, w)
		}
	}
	if n := alerter.count(alert.Kind("acctusage_reappearance_gap")); n != 0 {
		t.Fatalf("an unproven absence must not raise the reappearance alert, got %d", n)
	}
	if n := alerter.count(alert.Kind("acctusage_gap_filled")); n != 1 {
		t.Fatalf("the gap must be billed under the contract rule with its alert, got %d", n)
	}
}

func TestOneMoreAbsenceListShortOfFiveMinutesStillBillsAsRunning(t *testing.T) {
	down := false
	lister := &togglingLister{errList: func() bool { return down }}
	f, alerter := newGapFixture(t, stateGetter{err: errors.New("daytona GetSandbox sb: dial tcp: connection refused")}, lister)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	tickIgnoringErrors(t, f, anchor, []daytona.Sandbox{acct("sb", "started")})
	tickIgnoringErrors(t, f, anchor+15, []daytona.Sandbox{})
	tickIgnoringErrors(t, f, anchor+200, []daytona.Sandbox{})
	down = true
	for _, ts := range []int64{anchor + 260, anchor + 400, anchor + 600} {
		tickIgnoringErrors(t, f, ts, nil)
	}
	down = false
	tickIgnoringErrors(t, f, anchor+660, []daytona.Sandbox{acct("sb", "started")})

	for start := anchor + 60; start <= anchor+600; start += WindowSeconds {
		if w := mustWindow(t, f, start); w.RunSecs != WindowSeconds {
			t.Fatalf("absence lists less than five minutes apart do not prove absence; window %d must bill its run time, got %+v", start, w)
		}
	}
	if n := alerter.count(alert.Kind("acctusage_reappearance_gap")); n != 0 {
		t.Fatalf("a short proven absence must not raise the reappearance alert, got %d", n)
	}
	if n := alerter.count(alert.Kind("acctusage_gap_filled")); n != 1 {
		t.Fatalf("the gap must be billed under the contract rule with its alert, got %d", n)
	}
}
