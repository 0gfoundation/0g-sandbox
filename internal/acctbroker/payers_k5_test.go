package acctbroker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

type k5Client struct {
	mu     sync.Mutex
	p1     p1Client
	feedFn func(ctx context.Context, cursor string) ([]AccountEvent, string, error)
	calls  int
}

func (c *k5Client) LookupKey(ctx context.Context, address string) (Key, error) {
	return c.p1.LookupKey(ctx, address)
}

func (c *k5Client) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	return c.p1.Verdict(ctx, accountID, principalID, keyID)
}

func (c *k5Client) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, c.Verdict, entries)
}

func (c *k5Client) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (c *k5Client) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return c.feedFn(ctx, cursor)
}

func (c *k5Client) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func (c *k5Client) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func k5Fixture(t *testing.T, feedFn func(ctx context.Context, cursor string) ([]AccountEvent, string, error)) (*usageFixture, *k5Client) {
	t.Helper()
	f := newUsageFixture(t)
	c := &k5Client{feedFn: feedFn}
	c.p1.keys = map[string]Key{}
	c.p1.verdicts = map[string]Verdict{
		"acc-1/pr-1/key-1": {Serve: true, AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1"},
		"acc-2/pr-2/key-2": {Serve: true, AccountID: "acc-2", PrincipalID: "pr-2", KeyID: "key-2"},
	}
	c.p1.keys["0xwallet-a"] = Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		Products: []string{"sandbox"},
		Verdict:  &Verdict{Serve: true, AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1"}}
	f.br.Accounts = c
	return f, c
}

var k5Event = AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"}

func k5WaitForCalls(t *testing.T, c *k5Client, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && c.callCount() < n {
		time.Sleep(5 * time.Millisecond)
	}
	if c.callCount() < n {
		t.Fatalf("the loop made %d feed calls, want %d", c.callCount(), n)
	}
}

func TestP5AnEventIsStoredWithinAHundredMillisecondsOfBeingTold(t *testing.T) {
	answer := make(chan struct{})
	f, _ := k5Fixture(t, func(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
		select {
		case <-answer:
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
		return []AccountEvent{k5Event}, "0", nil
	})
	f.br.Now = func() time.Time { return time.Now() }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		f.br.FollowFeed(ctx, nil)
		close(done)
	}()
	k5WaitForCalls(t, f.br.Accounts.(*k5Client), 1)
	told := time.Now()
	close(answer)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !p1ServeFresh(t, f, told) {
		time.Sleep(2 * time.Millisecond)
	}
	if !p1ServeFresh(t, f, told) {
		t.Fatal("the event told to the feed was never stored")
	}
	if latency := time.Since(told); latency > 100*time.Millisecond*raceSlowdown {
		t.Fatalf("the event was stored %v after it was told, want within 100ms", latency)
	}
	cancel()
	<-done
}

func p1ServeFresh(t *testing.T, f *usageFixture, told time.Time) bool {
	t.Helper()
	var serve int64
	var refreshed int64
	err := f.store.db.QueryRow(`SELECT serve, refreshed_at FROM triple_verdicts
		WHERE account_id='acc-1' AND principal_id='pr-1' AND key_id='key-1'`).Scan(&serve, &refreshed)
	if err != nil {
		return false
	}
	return serve != 0 && refreshed >= told.Unix()
}

func TestP5ThreeFailuresWaitTwiceAsLongEachTime(t *testing.T) {
	oldRetry, oldMax := feedFirstRetry, feedRetryMax
	feedFirstRetry, feedRetryMax = 20*time.Millisecond, 640*time.Millisecond
	t.Cleanup(func() { feedFirstRetry, feedRetryMax = oldRetry, oldMax })
	failErr := errors.New("feed down")
	var mu sync.Mutex
	var times []time.Time
	f, _ := k5Fixture(t, func(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
		mu.Lock()
		defer mu.Unlock()
		times = append(times, time.Now())
		return nil, "", failErr
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.br.FollowFeed(ctx, nil)
		close(done)
	}()
	k5WaitForCalls(t, f.br.Accounts.(*k5Client), 4)
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(times) < 4 {
		t.Fatalf("the loop made %d calls, want 4", len(times))
	}
	gap := func(i int) time.Duration { return times[i+1].Sub(times[i]) }
	if gap(0) < feedFirstRetry {
		t.Fatalf("the first retry came after %v, want at least %v", gap(0), feedFirstRetry)
	}
	if gap(1) < 2*feedFirstRetry {
		t.Fatalf("the second retry came after %v, want at least %v", gap(1), 2*feedFirstRetry)
	}
	if gap(2) < 4*feedFirstRetry {
		t.Fatalf("the third retry came after %v, want at least %v", gap(2), 4*feedFirstRetry)
	}
}

func TestP5EmptyAnswersThatComeBackAtOnceDoNotSpin(t *testing.T) {
	oldPause := feedPauseOnEmpty
	feedPauseOnEmpty = 60 * time.Millisecond
	t.Cleanup(func() { feedPauseOnEmpty = oldPause })
	f, c := k5Fixture(t, func(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
		cursor = ""
		return nil, cursor, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		f.br.FollowFeed(ctx, nil)
		close(done)
	}()
	time.Sleep(300 * time.Millisecond)
	cancel()
	<-done
	if got := c.callCount(); got > 6 {
		t.Fatalf("an empty answer at once led to %d calls in 300ms, the loop spins", got)
	}
}

func TestP5ErrFeedGoneReadsEveryOpenPayerAndContinuesFromItsHead(t *testing.T) {
	f, _ := k5Fixture(t, func(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
		return nil, "7", ErrFeedGone
	})
	p1Wallet(t, f, "ord-1", "0xwallet-a")
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := f.store.FeedCursor(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got != "7" {
		t.Fatalf("the feed continues from %q, want the head 7", got)
	}
	if usable, _, ok := p1KeyState(t, f, "key-1"); !ok || usable != 1 {
		t.Fatalf("the answer that names every payer read no payer: usable=%d ok=%v", usable, ok)
	}
	if c := f.br.Accounts.(*k5Client); c.p1.verdictCalls == 0 {
		t.Fatal("the payer without a wallet was not read by its ids")
	}
}

func TestP5TheLoopEndsWithinASecondOfItsContext(t *testing.T) {
	f, _ := k5Fixture(t, func(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
		<-make(chan struct{})
		return nil, "", nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.br.FollowFeed(ctx, nil)
		close(done)
	}()
	k5WaitForCalls(t, f.br.Accounts.(*k5Client), 1)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the loop did not end within a second of its context")
	}
}

func TestP5FiveMinutesOfFailuresAlertAccountUnreachableOnceAnHour(t *testing.T) {
	oldRetry, oldMax := feedFirstRetry, feedRetryMax
	oldAfter, oldEvery := feedFailsAlertAfter, feedFailsAlertEvery
	feedFirstRetry, feedRetryMax = 5*time.Millisecond, 20*time.Millisecond
	feedFailsAlertAfter, feedFailsAlertEvery = 50*time.Millisecond, time.Hour
	t.Cleanup(func() {
		feedFirstRetry, feedRetryMax = oldRetry, oldMax
		feedFailsAlertAfter, feedFailsAlertEvery = oldAfter, oldEvery
	})
	rec := &recordingAlerter{}
	f, _ := k5Fixture(t, func(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
		return nil, "", errors.New("feed down")
	})
	f.br.Now = func() time.Time { return time.Now() }
	f.br.SetAlerter(rec)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.br.FollowFeed(ctx, nil)
		close(done)
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	<-done
	n := 0
	for _, a := range rec.alerts {
		if a.kind == alert.Kind("account_unreachable") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("the unreachable alert fired %d times, want 1", n)
	}
}

func TestP5APanicInATurnIsRecoveredAndTheLoopGoesOn(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	var answered bool
	f, _ := k5Fixture(t, func(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			panic("feed panic")
		}
		answered = true
		return []AccountEvent{k5Event}, "0", nil
	})
	f.br.Now = func() time.Time { return time.Now() }
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		f.br.FollowFeed(ctx, nil)
		close(done)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		ok := answered
		mu.Unlock()
		if ok {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	ok := answered
	mu.Unlock()
	if !ok {
		t.Fatal("the loop did not go on after a panic in a turn")
	}
	cancel()
}
