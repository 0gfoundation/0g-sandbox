package acctusage

import (
	"context"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"go.uber.org/zap"
)

func TestBrokenLabelsAlertOncePerSandboxPerHour(t *testing.T) {
	f := newFixture(t)
	alerter := &recordingAlerter{}
	f.sampler = NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	bad := labelledAdoptable("sb-bad", map[string]string{
		"daytona-owner": "acct:acc-9", "0g-billing": "account", "0g-principal": "p1",
	}, false)
	frames := [][]daytona.Sandbox{{bad}, {bad}, {bad}}
	f.lister.frames = frames

	for _, at := range []int64{anchor, anchor + 15} {
		f.clock.t = at
		if err := f.sampler.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := alerter.countKind("acctusage_adoption_failed"); got != 1 {
		t.Fatalf("a sandbox with broken labels must alert once per hour, not every tick, got %d", got)
	}

	f.clock.t = anchor + 3601
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := alerter.countKind("acctusage_adoption_failed"); got != 2 {
		t.Fatalf("a sandbox with broken labels alerts again after an hour, got %d", got)
	}
}

func (a *recordingAlerter) countKind(kind string) int {
	n := 0
	for _, k := range a.snapshot() {
		if k == kind {
			n++
		}
	}
	return n
}
