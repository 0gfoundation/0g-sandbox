package accountfake

import (
	"context"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

func TestAWindowMayEndAtMidnightAndASecondAhead(t *testing.T) {
	midnight := int64(1_800_000_000) / daySecs * daySecs
	for name, tc := range map[string]struct {
		now, start, end int64
		outcome, reason string
	}{
		"the last minute of a day":      {midnight + 5, midnight - 60, midnight, "applied", ""},
		"the first minute of a day":     {midnight + 65, midnight, midnight + 60, "applied", ""},
		"one second into the next day":  {midnight + 65, midnight - 59, midnight + 1, "rejected", "crosses_day"},
		"a clock a minute ahead":        {midnight + 300, midnight + 300, midnight + 360, "applied", ""},
		"a clock 61 seconds ahead":      {midnight + 300, midnight + 301, midnight + 361, "rejected", "in_future"},
		"an amount that is not its sum": {midnight + 300, midnight + 120, midnight + 180, "rejected", "amount_mismatch"},
	} {
		c := NewFromAt(File{Balances: map[string]int64{"acc-1": 1_000_000}}, func() int64 { return tc.now })
		it := acctbroker.UsageItemReport{EventID: "ev", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "k-1", SKU: "cpu",
			WindowStart: tc.start, WindowEnd: tc.end, QuantityMicros: 1_000_000, RateMicros: 100, AmountMicros: 100}
		if tc.reason == "amount_mismatch" {
			it.AmountMicros = 102
		}
		outcomes, _, err := c.ReportUsage(context.Background(), []acctbroker.UsageItemReport{it})
		if err != nil || outcomes[0].Outcome != tc.outcome || outcomes[0].Reason != tc.reason {
			t.Errorf("%s: %+v %v, want %s %s", name, outcomes, err, tc.outcome, tc.reason)
		}
	}
}

func TestAnItemThatIsKeptIsADuplicateAtAnyAge(t *testing.T) {
	start := int64(1_800_000_000) / daySecs * daySecs
	now := start + 120
	c := NewFromAt(File{Balances: map[string]int64{"acc-1": 1_000_000}, MaxItemAgeSecs: 3600}, func() int64 { return now })
	it := acctbroker.UsageItemReport{EventID: "ev", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "k-1", SKU: "cpu",
		WindowStart: start, WindowEnd: start + 60, QuantityMicros: 1_000_000, RateMicros: 100, AmountMicros: 100}
	report := func(it acctbroker.UsageItemReport) string {
		outcomes, _, err := c.ReportUsage(context.Background(), []acctbroker.UsageItemReport{it})
		if err != nil {
			t.Fatal(err)
		}
		return outcomes[0].Outcome + " " + outcomes[0].Reason
	}
	if got := report(it); got != "applied " {
		t.Fatal(got)
	}
	now = start + 60 + 3600
	fresh := it
	fresh.EventID = "ev-2"
	if got := report(fresh); got != "applied " {
		t.Fatalf("exactly as old as an item may be: %s", got)
	}
	now++
	fresh.EventID = "ev-3"
	if got := report(fresh); got != "rejected too_old" {
		t.Fatal(got)
	}
	if got := report(it); got != "duplicate seen" {
		t.Fatal(got)
	}
	if left := c.Balance("acc-1"); left != 1_000_000-200 {
		t.Fatalf("left %d", left)
	}
}

func TestManyWaitForTheFeedWhileEventsCome(t *testing.T) {
	c := NewFrom(File{})
	c.SetFeedWait(20 * time.Second)
	started := time.Now()
	done := make(chan int, 8)
	for range 8 {
		go func() {
			cursor, seen := "", 0
			for seen < 50 {
				events, next, err := c.Feed(context.Background(), cursor)
				if err != nil {
					t.Error(err)
					break
				}
				cursor, seen = next, seen+len(events)
			}
			done <- seen
		}()
	}
	for range 50 {
		c.PushEvent(FeedEvent{AccountID: "acc-1", Type: "account"})
	}
	for range 8 {
		if seen := <-done; seen != 50 {
			t.Fatalf("seen %d of 50", seen)
		}
	}
	if took := time.Since(started); took > 10*time.Second {
		t.Fatalf("an event was missed and the wait ran out: %s", took)
	}
}
