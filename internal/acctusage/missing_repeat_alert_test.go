package acctusage

import (
	"context"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestMissingUnconfirmedAlertRepeatsEverySixHours(t *testing.T) {
	f := newFixture(t)
	alerter := &recordingAlerter{}
	f.sampler = samplerWithLookup(t, f, alerter, brokenGetter)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})
	runTicks(t, f, []int64{anchor + 15}, [][]daytona.Sandbox{{}})
	runTicks(t, f, []int64{anchor + 615}, [][]daytona.Sandbox{{}})
	if n := alerter.countKind("acctusage_missing_unconfirmed"); n != 1 {
		t.Fatalf("ten minutes missing and unconfirmed must alert once, got %d", n)
	}
	runTicks(t, f, []int64{anchor + 615 + 3600}, [][]daytona.Sandbox{{}})
	if n := alerter.countKind("acctusage_missing_unconfirmed"); n != 1 {
		t.Fatalf("still missing one hour after the alert must not re-alert, got %d", n)
	}
	runTicks(t, f, []int64{anchor + 615 + 6*3600 + 60}, [][]daytona.Sandbox{{}})
	if n := alerter.countKind("acctusage_missing_unconfirmed"); n != 2 {
		t.Fatalf("still missing six hours after the alert must re-alert, got %d", n)
	}
}
