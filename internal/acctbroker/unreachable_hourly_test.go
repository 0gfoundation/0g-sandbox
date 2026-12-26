package acctbroker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

// countedFeed is v2Accounts, and says how often its feed was asked.
type countedFeed struct {
	*v2Accounts
	turns atomic.Int64
}

func (c *countedFeed) Feed(ctx context.Context, place string) ([]AccountEvent, string, error) {
	defer c.turns.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.feedDown {
		return nil, "", errors.New("the feed is down")
	}
	return nil, "1", nil
}

type unreachableFixture struct {
	*usageFixture
	wall    *clockBox
	account *countedFeed
	heard   *recordingAlerter
	base    time.Time
}

func newUnreachableFixture(t *testing.T) *unreachableFixture {
	f := &unreachableFixture{usageFixture: newUsageFixture(t), base: time.Unix(1800000000, 0), heard: &recordingAlerter{}}
	f.wall = &clockBox{t: f.base}
	f.account = &countedFeed{v2Accounts: &v2Accounts{wall: f.wall}}
	f.br.Now, f.br.AccountStaleSecs, f.br.Accounts, f.br.Alerter = f.wall.Now, 86400, f.account, f.heard
	v2MarkedKey(t, f.usageFixture, f.wall, f.base.Unix())
	return f
}

func (f *unreachableFixture) at(after time.Duration) {
	f.wall.mu.Lock()
	defer f.wall.mu.Unlock()
	f.wall.t = f.base.Add(after)
}

func (f *unreachableFixture) set(lookupsUp, feedDown bool) {
	f.account.mu.Lock()
	defer f.account.mu.Unlock()
	f.account.up, f.account.feedDown = lookupsUp, feedDown
}

func (f *unreachableFixture) told() int {
	f.heard.mu.Lock()
	defer f.heard.mu.Unlock()
	n := 0
	for _, a := range f.heard.alerts {
		if a.kind == alert.KindAccountUnreachable {
			n++
		}
	}
	return n
}

// follow runs the feed's loop beside the test until the test ends.
func (f *unreachableFixture) follow(t *testing.T) {
	t.Helper()
	pause, first, longest := feedPauseOnEmpty, feedFirstRetry, feedRetryMax
	feedPauseOnEmpty, feedFirstRetry, feedRetryMax = time.Millisecond, time.Millisecond, time.Millisecond
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.br.FollowFeed(ctx, nil) }()
	t.Cleanup(func() {
		stop()
		<-done
		feedPauseOnEmpty, feedFirstRetry, feedRetryMax = pause, first, longest
	})
}

// minute moves the clock, waits until the feed has been asked at that time and runs a pass.
func (f *unreachableFixture) minute(t *testing.T, m int) {
	t.Helper()
	f.at(time.Duration(m) * time.Minute)
	for want, deadline := f.account.turns.Load()+2, time.Now().Add(10*time.Second); f.account.turns.Load() < want; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the feed is not asked any more")
		}
	}
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestAFeedThatGoesOnTakesNoHourAwayFromTheAlertOfTheLookups(t *testing.T) {
	f := newUnreachableFixture(t)
	f.follow(t)
	for m := 58; m <= 121; m++ {
		f.minute(t, m)
		want := 0
		if m > 60 {
			want = 1
		}
		if m > 120 {
			want = 2
		}
		if n := f.told(); n != want {
			t.Fatalf("minute %d of failing lookups while the feed goes on: %d alerts, want %d", m, n, want)
		}
	}
}

func TestAFeedThatFailsAgainWithinTheHourIsNotToldAgain(t *testing.T) {
	f := newUnreachableFixture(t)
	f.set(true, true)
	f.follow(t)
	f.minute(t, 1)
	f.minute(t, 4)
	if n := f.told(); n != 0 {
		t.Fatalf("a feed that has failed for four minutes: %d alerts, want none yet", n)
	}
	f.minute(t, 7)
	if n := f.told(); n != 1 {
		t.Fatalf("a feed that has failed for six minutes: %d alerts, want 1", n)
	}
	f.set(true, false)
	f.minute(t, 8)
	f.set(true, true)
	f.minute(t, 9)
	f.minute(t, 20)
	if n := f.told(); n != 1 {
		t.Fatalf("it worked for a minute and has failed for eleven again: %d alerts, want the one of this hour", n)
	}
	f.minute(t, 68)
	if n := f.told(); n != 2 {
		t.Fatalf("an hour after the first: %d alerts, want 2", n)
	}
	f.set(true, false)
	f.minute(t, 69)
	f.set(true, true)
	f.minute(t, 130)
	f.minute(t, 133)
	if n := f.told(); n != 2 {
		t.Fatalf("it has failed for three minutes once more: %d alerts, want 2", n)
	}
}

func TestAPassThatReadsTheMarkedKeyAgainTellsNothing(t *testing.T) {
	f := newUnreachableFixture(t)
	f.set(true, false)
	f.at(3 * time.Hour)
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := f.told(); n != 0 {
		t.Fatalf("the lookup worked in this pass, three hours after the mark: %d alerts, want none", n)
	}
}
