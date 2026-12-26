package acctbroker

import (
	"context"
	"errors"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"strings"
	"sync"
	"testing"
	"time"
)

var errV2KeyRoute = errors.New("the key route is down")

type v2Accounts struct {
	mu       sync.Mutex
	up       bool
	feedDown bool
	wall     *clockBox
}

func (a *v2Accounts) LookupKey(context.Context, string) (Key, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.up {
		return Key{}, errV2KeyRoute
	}
	return Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Products: []string{"sandbox"}}, nil
}

func (a *v2Accounts) Verdict(_ context.Context, acc, pr, key string) (Verdict, error) {
	return Verdict{AccountID: acc, PrincipalID: pr, KeyID: key, Serve: true, Cursor: 7,
		Scopes: []Scope{{Kind: "account", ID: acc, LeftMicros: left(1 << 40)}}}, nil
}

func (a *v2Accounts) Verdicts(ctx context.Context, e []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, e)
}

func (a *v2Accounts) ReportUsage(_ context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	out := []ItemOutcome{}
	for _, it := range items {
		out = append(out, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
	}
	return out, nil, nil
}

func (a *v2Accounts) Feed(context.Context, string) ([]AccountEvent, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.feedDown {
		return nil, "1", nil
	}
	a.wall.mu.Lock()
	a.wall.t = a.wall.t.Add(time.Minute)
	a.wall.mu.Unlock()
	return nil, "", errors.New("the feed is down")
}

func (a *v2Accounts) ReclaimCheck(context.Context, string) (bool, error) { return false, nil }

func v2MarkedKey(t *testing.T, f *usageFixture, wall *clockBox, now int64) {
	t.Helper()
	if _, err := f.store.db.Exec(`UPDATE orders SET key_address='0xlook' WHERE id='ord-1'`); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1 << 40)}}, RefreshedAt: now - 3600}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.MoveFeedCursor(context.Background(), "", "9", now, false,
		[]AccountEvent{{Type: "key", KeyID: "key-1", AccountID: "acc-1"}}); err != nil {
		t.Fatal(err)
	}
}

func TestV2AnHourOfFailingLookupsIsTold(t *testing.T) {
	f := newUsageFixture(t)
	wall := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = wall.Now
	f.br.AccountStaleSecs = 86400
	f.br.Accounts = &v2Accounts{wall: wall}
	heard := &recordingAlerter{}
	f.br.Alerter = heard
	base := wall.Now().Unix()
	v2MarkedKey(t, f, wall, base)
	count := func() int {
		heard.mu.Lock()
		defer heard.mu.Unlock()
		n := 0
		for _, a := range heard.alerts {
			if a.kind == alert.KindAccountUnreachable {
				n++
			}
		}
		return n
	}
	for _, step := range []struct {
		after time.Duration
		want  int
	}{
		{59 * time.Minute, 0},
		{61 * time.Minute, 1},
		{2 * time.Hour, 1},
		{2*time.Hour + 2*time.Minute, 2},
	} {
		wall.mu.Lock()
		wall.t = time.Unix(base, 0).Add(step.after)
		wall.mu.Unlock()
		if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := count(); got != step.want {
			t.Fatalf("%v after the mark: %d alerts of the kind, want %d", step.after, got, step.want)
		}
	}
	heard.mu.Lock()
	var first map[string]any
	for _, a := range heard.alerts {
		if a.kind == alert.KindAccountUnreachable {
			first = a.details
			break
		}
	}
	heard.mu.Unlock()
	if first["failing_since"] != int64(base) && first["failing_since"] != float64(base) {
		t.Fatalf("failing_since = %v, want the mark %d", first["failing_since"], base)
	}
	errText, _ := first["error"].(string)
	if !strings.Contains(errText, "key route") {
		t.Fatalf("error = %q, want the last failed lookup", errText)
	}
	if first["first_order"] != "ord-1" {
		t.Fatalf("first_order = %v", first["first_order"])
	}
	if first["first_stop_at"] != int64(base+86400) && first["first_stop_at"] != float64(base+86400) {
		t.Fatalf("first_stop_at = %v, want the mark plus ACCOUNT_STALE_SECS (%d)", first["first_stop_at"], base+86400)
	}
	f.br.Accounts.(*v2Accounts).mu.Lock()
	f.br.Accounts.(*v2Accounts).up = true
	f.br.Accounts.(*v2Accounts).mu.Unlock()
	for _, after := range []time.Duration{2*time.Hour + time.Minute, 3 * time.Hour} {
		wall.mu.Lock()
		wall.t = time.Unix(base, 0).Add(after)
		wall.mu.Unlock()
		if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := count(); got != 2 {
		t.Fatalf("once the lookups answer again: %d alerts, want the 2 from before", got)
	}
	var markLeft int64
	if err := f.store.db.QueryRow(`SELECT marked_at FROM key_states WHERE key_id='key-1'`).Scan(&markLeft); err != nil {
		t.Fatal(err)
	}
	if markLeft != 0 {
		t.Fatalf("the mark stays at %d after the lookups answer again, want it taken away", markLeft)
	}
}

func TestV2AFeedThatFailsAfterTheLookupsWereToldIsToldAsWell(t *testing.T) {
	f := newUsageFixture(t)
	wall := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = wall.Now
	f.br.AccountStaleSecs = 86400
	client := &v2Accounts{wall: wall, feedDown: true}
	f.br.Accounts = client
	heard := &recordingAlerter{}
	f.br.Alerter = heard
	base := wall.Now().Unix()
	v2MarkedKey(t, f, wall, base)
	wall.mu.Lock()
	wall.t = time.Unix(base, 0).Add(61 * time.Minute)
	wall.mu.Unlock()
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	countAll := func() int {
		heard.mu.Lock()
		defer heard.mu.Unlock()
		n := 0
		for _, a := range heard.alerts {
			if a.kind == alert.KindAccountUnreachable {
				n++
			}
		}
		return n
	}
	firstCount := countAll()
	secondCount := firstCount
	if firstCount != 1 {
		t.Fatalf("the pass at 61 minutes: %d alerts, want 1", firstCount)
	}
	oldFirst, oldMax, oldAfter := feedFirstRetry, feedRetryMax, feedFailsAlertAfter
	feedFirstRetry, feedRetryMax, feedFailsAlertAfter = time.Millisecond, 2*time.Millisecond, time.Minute
	defer func() { feedFirstRetry, feedRetryMax, feedFailsAlertAfter = oldFirst, oldMax, oldAfter }()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.br.FollowFeed(ctx, nil) }()
	deadline := time.Now().Add(20 * time.Second)
	for secondCount < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		secondCount = countAll()
	}
	stop()
	<-done
	if secondCount != 2 {
		t.Fatalf("the feed that fails as well: %d alerts in all, want one of the lookups and one of the feed", secondCount)
	}
	heard.mu.Lock()
	var last map[string]any
	for _, a := range heard.alerts {
		if a.kind == alert.KindAccountUnreachable {
			last = a.details
		}
	}
	heard.mu.Unlock()
	if since, _ := last["failing_since"].(int64); since < base+61*60 {
		t.Fatalf("the second alert began at %d, before the feed even started failing", since)
	}
	stopAt, _ := last["first_stop_at"].(int64)
	if stopAt != base+86400 {
		t.Fatalf("the first stop the feed names = %d, want the mark plus ACCOUNT_STALE_SECS (%d)", stopAt, base+86400)
	}
}
