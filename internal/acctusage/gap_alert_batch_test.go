package acctusage

import (
	"context"
	"fmt"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestARestartWithManySandboxGapsAlertsOnceWithTheCount(t *testing.T) {
	f := newFixture(t)
	alerter := &detailAlerter{}
	f.sampler = samplerWithAlerter(t, f, alerter, goneGetter)
	ids := make([]daytona.Sandbox, 0, 12)
	for i := 0; i < 12; i++ {
		if err := f.ledger.Create(context.Background(), seeded(fmt.Sprintf("sb-%02d", i))); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, acct(fmt.Sprintf("sb-%02d", i), "started"))
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{ids})
	f.clock.t = anchor + 3660
	runTicks(t, f, []int64{anchor + 3660}, [][]daytona.Sandbox{ids})

	if n := alerter.count(alert.Kind("acctusage_gap_filled")); n != 1 {
		t.Fatalf("a restart that filled gaps for many sandboxes must raise one alert, got %d", n)
	}
	ev := alerter.first(alert.Kind("acctusage_gap_filled"))
	if ev.fields["count"] != 12 {
		t.Fatalf("the one alert must carry the count of gapped sandboxes, got %v", ev.fields["count"])
	}
	want := fmt.Sprint([]string{"o-sb-00", "o-sb-01", "o-sb-02", "o-sb-03", "o-sb-04",
		"o-sb-05", "o-sb-06", "o-sb-07", "o-sb-08", "o-sb-09"})
	if got := fmt.Sprint(ev.fields["orders"]); got != want {
		t.Fatalf("the one alert must carry the first ten order ids, got %s", got)
	}
}
