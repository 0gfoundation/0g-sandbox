package acctbroker

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestChargesThatWaitAQuarterOfAnHourAreTold(t *testing.T) {
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	svc := l1Service(clock)
	alerter := &l1Alerter{}
	_, br := l1Broker(t, []string{"acc-1"}, svc, alerter, clock)
	br.MaxItemAge = 7 * 86400
	arrived := now
	l1ReportMinute(t, br, arrived-60, "acc-1")
	svc.fail["acc-1"] = true
	told := func(at time.Duration) int {
		t.Helper()
		now = arrived + int64(at/time.Second)
		if err := br.DrainOutbox(context.Background(), 100); err == nil {
			t.Fatal("the pass should fail while the service does")
		}
		return len(alerter.ofKind(KindAccountChargesWaiting))
	}
	for _, step := range []struct {
		at   time.Duration
		want int
	}{{2 * time.Minute, 0}, {14 * time.Minute, 0}, {16 * time.Minute, 1}, {17 * time.Minute, 1}, {75 * time.Minute, 1}, {77 * time.Minute, 2}} {
		if got := told(step.at); got != step.want {
			t.Fatalf("%s after the charge came in there were %d alerts, want %d", step.at, got, step.want)
		}
	}
	svc.fail["acc-1"] = false
	now = arrived + 4*3600
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := len(alerter.ofKind(KindAccountChargesWaiting)); got != 2 {
		t.Fatalf("nothing waits any more and there are %d alerts, want 2", got)
	}
}

func TestTheAlertsForgetWhatIsOlderThanTheirHour(t *testing.T) {
	now := time.Unix(1800000000, 0)
	br := &Broker{Now: func() time.Time { return now }}
	br.SetAlerter(&l1Alerter{})
	for i := 0; i < 3000; i++ {
		br.alertHeldOnce(fmt.Sprintf("acc-%d", i))
		br.alertItemsWaiting("acc-1", "event", fmt.Sprintf("reason-%d", i))
		now = now.Add(10 * time.Second)
	}
	if held, waiting := len(br.heldAlerts), len(br.waitingAlerts); held > 361 || waiting > 361 {
		t.Fatalf("%d accounts and %d reasons are kept, want those of the last hour", held, waiting)
	}
	now = now.Add(-10 * time.Second)
	before := len(br.heldAlerts)
	br.alertHeldOnce("acc-2999")
	if len(br.heldAlerts) != before {
		t.Fatal("an account that was told of within the hour was forgotten")
	}
}
