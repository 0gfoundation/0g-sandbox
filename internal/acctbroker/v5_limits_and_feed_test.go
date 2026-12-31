package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

type v5HoldCall struct {
	mu     sync.Mutex
	began  chan string
	letGo  chan struct{}
	ended  []string
	calls  int
	onCall func()
}

func newV5HoldCall() *v5HoldCall {
	return &v5HoldCall{began: make(chan string, 64), letGo: make(chan struct{})}
}

func (h *v5HoldCall) hold(ctx context.Context, name string) error {
	h.mu.Lock()
	h.calls++
	if h.onCall != nil {
		h.onCall()
	}
	h.mu.Unlock()
	h.began <- name
	select {
	case <-h.letGo:
		h.mu.Lock()
		h.ended = append(h.ended, name)
		h.mu.Unlock()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *v5HoldCall) callCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

type v5UsageHoldAccounts struct {
	report *v5HoldCall
}

func (a *v5UsageHoldAccounts) LookupKey(context.Context, string) (Key, error) {
	return Key{}, errors.New("the key route is down")
}

func (a *v5UsageHoldAccounts) Verdict(context.Context, string, string, string) (Verdict, error) {
	return Verdict{Serve: true}, nil
}

func (a *v5UsageHoldAccounts) Verdicts(ctx context.Context, e []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, e)
}

func (a *v5UsageHoldAccounts) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	if err := a.report.hold(ctx, "usage"); err != nil {
		return nil, nil, err
	}
	out := []ItemOutcome{}
	for _, it := range items {
		out = append(out, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
	}
	return out, nil, nil
}

func (a *v5UsageHoldAccounts) Feed(context.Context, string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func (a *v5UsageHoldAccounts) ReclaimCheck(context.Context, string) (bool, error) { return false, nil }

type v5VerdictHoldAccounts struct {
	verdicts *v5HoldCall
}

func (a *v5VerdictHoldAccounts) LookupKey(context.Context, string) (Key, error) {
	return Key{}, errors.New("the key route is down")
}

func (a *v5VerdictHoldAccounts) Verdict(context.Context, string, string, string) (Verdict, error) {
	return Verdict{Serve: true}, nil
}

func (a *v5VerdictHoldAccounts) Verdicts(ctx context.Context, e []VerdictEntry) ([]VerdictAnswer, error) {
	if err := a.verdicts.hold(ctx, "verdicts"); err != nil {
		return nil, err
	}
	out := make([]VerdictAnswer, len(e))
	for i := range e {
		out[i] = VerdictAnswer{Verdict: Verdict{Serve: true, Cursor: 7}}
	}
	return out, nil
}

func (a *v5VerdictHoldAccounts) ReportUsage(context.Context, []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (a *v5VerdictHoldAccounts) Feed(context.Context, string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func (a *v5VerdictHoldAccounts) ReclaimCheck(context.Context, string) (bool, error) {
	return false, nil
}

func TestV5AUsageCallEndsAfterReportCallTimeout(t *testing.T) {
	old := reportCallTimeout
	reportCallTimeout = 120 * time.Millisecond
	t.Cleanup(func() { reportCallTimeout = old })
	f := newUsageFixture(t)
	client := &v5UsageHoldAccounts{report: newV5HoldCall()}
	f.br.Accounts = client
	itemsJSON, _ := json.Marshal([]AccountItem{{EventID: "v5-1", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		SKU: "cpu", AmountMicros: 500, ProviderID: "prov-1", Resource: "sbx-wait"}})
	if _, err := f.store.db.Exec(`INSERT INTO account_outbox
		(provider_app_id,sandbox_id,window_start,account_id,principal_id,key_id,micros,items_json,created_at)
		VALUES ('prov-1','sbx-wait',1800000000-60,'acc-1','pr-1','key-1',500,?,1800000000)`, itemsJSON); err != nil {
		t.Fatal(err)
	}
	drained := make(chan error, 1)
	go func() { drained <- f.br.DrainOutbox(context.Background(), 100) }()
	select {
	case <-client.report.began:
	case <-time.After(5 * time.Second):
		t.Fatal("no usage call was made")
	}
	select {
	case err := <-drained:
		t.Fatalf("the pass ended at once with %v while the call was still held", err)
	case <-time.After(60 * time.Millisecond):
	}
	select {
	case err := <-drained:
		if err == nil {
			t.Fatal("a usage call that never answered was drained without an error")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("the pass still waits for a usage call whose limit is %v", reportCallTimeout)
	}
	close(client.report.letGo)
}

func TestV5AVerdictCallEndsAfterVerdictCallTime(t *testing.T) {
	old := verdictCallTime
	verdictCallTime = 120 * time.Millisecond
	t.Cleanup(func() { verdictCallTime = old })
	f := newUsageFixture(t)
	client := &v5VerdictHoldAccounts{verdicts: newV5HoldCall()}
	f.br.Accounts = client
	if _, err := f.store.db.Exec(`UPDATE orders SET key_address='' WHERE id='ord-1'`); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: f.br.Now().Unix() - 3600}); err != nil {
		t.Fatal(err)
	}
	passed := make(chan error, 1)
	go func() { passed <- f.br.RefreshOpenOrderTriples(context.Background()) }()
	select {
	case <-client.verdicts.began:
	case <-time.After(5 * time.Second):
		t.Fatal("no verdict call was made")
	}
	select {
	case err := <-passed:
		t.Fatalf("the pass ended at once with %v while the call was still held", err)
	case <-time.After(60 * time.Millisecond):
	}
	select {
	case <-passed:
	case <-time.After(2 * time.Second):
		t.Fatalf("the pass still waits for a verdict call whose limit is %v", verdictCallTime)
	}
	close(client.verdicts.letGo)
}

func TestV5AnEmptyFastAnswerThatMovesNothingIsFollowedByThePause(t *testing.T) {
	oldPause := feedPauseOnEmpty
	feedPauseOnEmpty = 400 * time.Millisecond
	t.Cleanup(func() { feedPauseOnEmpty = oldPause })
	var mu sync.Mutex
	var at []time.Time
	f, c := k5Fixture(t, func(context.Context, string) ([]AccountEvent, string, error) {
		mu.Lock()
		at = append(at, time.Now())
		mu.Unlock()
		return nil, "", nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); f.br.FollowFeed(ctx, nil) }()
	k5WaitForCalls(t, c, 4)
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(at) < 4 {
		t.Fatalf("the loop asked the feed %d times", len(at))
	}
	for i := 1; i < len(at); i++ {
		if gap := at[i].Sub(at[i-1]); gap < 350*time.Millisecond {
			t.Fatalf("the gap after the answer that named nobody, moved nothing and came back fast was %v, want the pause of %v", gap, feedPauseOnEmpty)
		}
	}
}

func TestV5AnAnswerThatMovesTheCursorIsNotFollowedByThePause(t *testing.T) {
	oldPause := feedPauseOnEmpty
	feedPauseOnEmpty = 400 * time.Millisecond
	t.Cleanup(func() { feedPauseOnEmpty = oldPause })
	var mu sync.Mutex
	var at []time.Time
	n := 0
	f, c := k5Fixture(t, func(context.Context, string) ([]AccountEvent, string, error) {
		mu.Lock()
		defer mu.Unlock()
		at = append(at, time.Now())
		n++
		return nil, fmt.Sprintf("c%d", n), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); f.br.FollowFeed(ctx, nil) }()
	k5WaitForCalls(t, c, 4)
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(at) < 4 {
		t.Fatalf("the loop asked the feed %d times", len(at))
	}
	for i := 1; i < len(at); i++ {
		if gap := at[i].Sub(at[i-1]); gap >= 350*time.Millisecond {
			t.Fatalf("the gap after an answer that moved the cursor was %v, want no pause", gap)
		}
	}
}

type v5WallAlerter struct {
	mu   sync.Mutex
	at   []int64
	wall *clockBox
}

func (a *v5WallAlerter) Notify(context.Context, alert.Kind, alert.Severity, string, map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.at = append(a.at, a.wall.Now().Unix())
}

func TestV5AFailingFeedAlertsAfterFiveMinutesAndThenOnceAnHour(t *testing.T) {
	oldFirst, oldMax, oldAfter, oldEvery := feedFirstRetry, feedRetryMax, feedFailsAlertAfter, feedFailsAlertEvery
	feedFirstRetry, feedRetryMax, feedFailsAlertAfter, feedFailsAlertEvery = time.Millisecond, 2*time.Millisecond, time.Minute, 5*time.Minute
	t.Cleanup(func() {
		feedFirstRetry, feedRetryMax, feedFailsAlertAfter, feedFailsAlertEvery = oldFirst, oldMax, oldAfter, oldEvery
	})
	f := newUsageFixture(t)
	wall := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = wall.Now
	heard := &v5WallAlerter{wall: wall}
	f.br.Alerter = heard
	f.br.Accounts = &v5FeedDownAccounts{wall: wall}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); f.br.FollowFeed(ctx, nil) }()
	base := wall.t.Unix()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		wall.mu.Lock()
		now := wall.t.Unix()
		wall.mu.Unlock()
		if now >= base+26*60 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	heard.mu.Lock()
	at := append([]int64(nil), heard.at...)
	heard.mu.Unlock()
	if len(at) < 2 {
		t.Fatalf("a feed that fails for half an hour raised %d alerts, want the first after five minutes and then one an hour", len(at))
	}
	if at[0] < base+60 {
		t.Fatalf("the first alert came %d seconds into the failure, before the five minutes were up", at[0]-base)
	}
	for i := 1; i < len(at); i++ {
		if at[i]-at[i-1] < 5*60-5 {
			t.Fatalf("the alerts came %d seconds apart, want one an hour (five minutes here), not once a minute", at[i]-at[i-1])
		}
	}
	if len(at) > 6 {
		t.Fatalf("%d alerts in half an hour, want at most the first and one an hour", len(at))
	}
}

type v5FeedDownAccounts struct {
	wall *clockBox
}

func (a *v5FeedDownAccounts) LookupKey(context.Context, string) (Key, error) {
	return Key{}, errors.New("down")
}

func (a *v5FeedDownAccounts) Verdict(context.Context, string, string, string) (Verdict, error) {
	return Verdict{}, nil
}

func (a *v5FeedDownAccounts) Verdicts(ctx context.Context, e []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, e)
}

func (a *v5FeedDownAccounts) ReportUsage(context.Context, []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (a *v5FeedDownAccounts) Feed(context.Context, string) ([]AccountEvent, string, error) {
	a.wall.mu.Lock()
	a.wall.t = a.wall.t.Add(time.Minute)
	a.wall.mu.Unlock()
	return nil, "", errors.New("the feed is down")
}

func (a *v5FeedDownAccounts) ReclaimCheck(context.Context, string) (bool, error) { return false, nil }
