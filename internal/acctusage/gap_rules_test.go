package acctusage

import (
	"context"
	"errors"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"go.uber.org/zap"
)

type togglingLister struct {
	scriptedLister
	errList func() bool
}

func (l *togglingLister) ListSandboxes(ctx context.Context) ([]daytona.Sandbox, error) {
	if l.errList != nil && l.errList() {
		return nil, errors.New("daytona: list currently failing")
	}
	return l.scriptedLister.ListSandboxes(ctx)
}

func newGapFixture(t *testing.T, lookup SandboxGetter, lister SandboxLister) (*fixture, *detailAlerter) {
	t.Helper()
	f := newFixture(t)
	alerter := &detailAlerter{}
	if lister == nil {
		lister = &togglingLister{}
	}
	f.lister = &lister.(*togglingLister).scriptedLister
	f.sampler = NewSampler(f.ledger, lister, f.clock, zap.NewNop(), alerter)
	f.sampler.Lookup = lookup
	return f, alerter
}

func tickIgnoringErrors(t *testing.T, f *fixture, ts int64, frame []daytona.Sandbox) {
	t.Helper()
	f.lister.frames = [][]daytona.Sandbox{frame}
	f.clock.t = ts
	f.sampler.Tick(context.Background()) //nolint:errcheck
}

func TestProviderOutageNeverMissingIsBilledUnderTheContract(t *testing.T) {
	down := false
	lister := &togglingLister{errList: func() bool { return down }}
	f, alerter := newGapFixture(t, stateGetter{}, lister)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	tickIgnoringErrors(t, f, anchor, []daytona.Sandbox{acct("sb", "started")})
	down = true
	for ts := anchor + 300; ts <= anchor+1200; ts += 300 {
		tickIgnoringErrors(t, f, ts, nil)
	}
	down = false
	tickIgnoringErrors(t, f, anchor+1235, []daytona.Sandbox{acct("sb", "started")})

	for start := anchor + 60; start <= anchor+1140; start += WindowSeconds {
		w := mustWindow(t, f, start)
		if w.RunSecs != WindowSeconds {
			t.Fatalf("a gap with the sandbox started before and after and never missing must bill the whole window %d, got %+v", start, w)
		}
	}
	if rec, err := f.ledger.Get(context.Background(), "sb"); err != nil || rec.MissingSince != 0 {
		t.Fatalf("a provider outage must not mark the record missing, got %+v %v", rec, err)
	}
	ev := alerter.first(alert.Kind("acctusage_gap_filled"))
	if ev == nil || ev.fields["rule"] != "contract_section_5" || ev.fields["windows"].(int64) != 19 {
		t.Fatalf("one gap alert must say the contract rule and the window count, got %+v", ev)
	}
	if n := alerter.count(alert.Kind("acctusage_reappearance_gap")); n != 0 {
		t.Fatalf("a never-missing gap must raise no missing alert, got %d", n)
	}
}

func TestMissingUnconfirmedTwentyMinutesIsBilledAsNotRunning(t *testing.T) {
	f, alerter := newGapFixture(t,
		stateGetter{err: errors.New("daytona GetSandbox sb: dial tcp: connection refused")}, nil)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	tickIgnoringErrors(t, f, anchor, []daytona.Sandbox{acct("sb", "started")})
	tickIgnoringErrors(t, f, anchor+15, []daytona.Sandbox{})
	rec, err := f.ledger.Get(context.Background(), "sb")
	if err != nil || rec.MissingSince != anchor+15 {
		t.Fatalf("an absent sandbox must mark missing-since on the record, got %+v %v", rec, err)
	}
	for ts := anchor + 300; ts <= anchor+1235; ts += 300 {
		tickIgnoringErrors(t, f, ts, []daytona.Sandbox{})
	}
	tickIgnoringErrors(t, f, anchor+1250, []daytona.Sandbox{acct("sb", "started")})

	for start := anchor + 60; start <= anchor+1140; start += WindowSeconds {
		w := mustWindow(t, f, start)
		if w.RunSecs != 0 {
			t.Fatalf("a missing-and-unconfirmed gap must bill no run time, window %d got %+v", start, w)
		}
		rec, err = f.ledger.Get(context.Background(), "sb")
		if err != nil {
			t.Fatal(err)
		}
	}
	if rec.MissingSince != 0 {
		t.Fatalf("a listed sandbox must clear its missing-since, got %+v", rec)
	}
	if n := alerter.count(alert.Kind("acctusage_reappearance_gap")); n != 1 {
		t.Fatalf("one alert for the missing-and-unconfirmed gap, got %d", n)
	}
	if n := alerter.count(alert.Kind("acctusage_gap_filled")); n != 0 {
		t.Fatalf("the missing rule must not fire the contract alert, got %d", n)
	}
}

func TestMissingMarkSurvivesARestartAndKeepsTheRule(t *testing.T) {
	f, alerter := newGapFixture(t,
		stateGetter{err: errors.New("daytona GetSandbox sb: dial tcp: connection refused")}, nil)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	tickIgnoringErrors(t, f, anchor, []daytona.Sandbox{acct("sb", "started")})
	tickIgnoringErrors(t, f, anchor+15, []daytona.Sandbox{})

	f.sampler = NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	f.sampler.Lookup = stateGetter{err: errors.New("daytona GetSandbox sb: dial tcp: connection refused")}
	for ts := anchor + 300; ts <= anchor+1235; ts += 300 {
		tickIgnoringErrors(t, f, ts, []daytona.Sandbox{})
	}
	rec, err := f.ledger.Get(context.Background(), "sb")
	if err != nil {
		t.Fatal(err)
	}
	if rec.MissingSince != anchor+15 {
		t.Fatalf("the missing mark must be read from the store after a restart, got %+v", rec)
	}
	tickIgnoringErrors(t, f, anchor+1250, []daytona.Sandbox{acct("sb", "started")})
	for start := anchor + 60; start <= anchor+1140; start += WindowSeconds {
		w := mustWindow(t, f, start)
		if w.RunSecs != 0 {
			t.Fatalf("the missing rule must survive the restart and bill no run time, window %d got %+v", start, w)
		}
	}
}
