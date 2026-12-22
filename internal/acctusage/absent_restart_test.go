package acctusage

import (
	"context"
	"errors"
	"go.uber.org/zap"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestAnAbsenceProvenBeforeARestartBillsNoRunTimeAfterIt(t *testing.T) {
	f, alerter := newGapFixture(t,
		stateGetter{err: errors.New("daytona GetSandbox sb: dial tcp: connection refused")}, nil)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	tickIgnoringErrors(t, f, anchor, []daytona.Sandbox{acct("sb", "started")})
	tickIgnoringErrors(t, f, anchor+15, []daytona.Sandbox{})
	tickIgnoringErrors(t, f, anchor+400, []daytona.Sandbox{})

	f.sampler = NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	f.sampler.Lookup = stateGetter{err: errors.New("daytona GetSandbox sb: dial tcp: connection refused")}
	tickIgnoringErrors(t, f, anchor+470, []daytona.Sandbox{acct("sb", "started")})

	for start := anchor + 60; start <= anchor+420; start += WindowSeconds {
		if w := mustWindow(t, f, start); w.RunSecs != 0 {
			t.Fatalf("a restart must not forget the proven absence; window %d must bill no run time, got %+v", start, w)
		}
	}
	if n := alerter.count(alert.Kind("acctusage_reappearance_gap")); n != 1 {
		t.Fatalf("the proven absence must raise the reappearance alert even across the restart, got %d", n)
	}
}
