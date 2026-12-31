package acctusage

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

func failingLookup(err error) func(context.Context) ([]string, error) {
	return func(context.Context) ([]string, error) { return nil, err }
}

func TestAPinLookupFailureNamesItsCauseInTheCycleAndTheStaleAlert(t *testing.T) {
	lookupErr := errors.New("tapp: resolve app identity failed: every node refused")
	f := newReporterFixture(t, "https://unused")
	f.reporter.deps.Mock = false
	f.reporter.deps.TLSPins = failingLookup(lookupErr)
	alerter := &detailAlerter{}
	f.reporter.deps.Alerter = alerter
	if err := f.ledger.MarkReportOK(context.Background(), anchor-1); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 601

	err := f.reporter.ReportOnce(context.Background())
	if err == nil {
		t.Fatal("a cycle whose identity lookup fails must fail")
	}
	if !strings.Contains(err.Error(), "tapp: resolve app identity failed: every node refused") {
		t.Fatalf("the report cycle must carry the lookup's own error, got %q", err.Error())
	}
	ev := alerter.first(alert.Kind("acctusage_provider_stale"))
	if ev == nil {
		t.Fatal("the stale alert must fire")
	}
	lf, _ := ev.fields["last_failure"].(string)
	if !strings.Contains(lf, "tapp: resolve app identity failed: every node refused") {
		t.Fatalf("the stale alert's last_failure must carry the lookup's own error, got %q", lf)
	}
}
