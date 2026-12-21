package acctbroker

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type r4FeedClient struct {
	mu           chanMutex
	events       []AccountEvent
	keys         map[string]Key
	verdicts     map[string]Verdict
	feedCursors  atomic.Int64
	verdictCalls atomic.Int64
	failVerdict  atomic.Int64
}

type chanMutex struct{}

func (c *r4FeedClient) LookupKey(ctx context.Context, address string) (Key, error) {
	if k, ok := c.keys[address]; ok {
		return k, nil
	}
	return Key{}, errR4UnknownKey()
}

func errR4UnknownKey() error {
	return &r4UnknownKeyError{}
}

type r4UnknownKeyError struct{}

func (*r4UnknownKeyError) Error() string { return "unknown key" }

func (c *r4FeedClient) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	c.verdictCalls.Add(1)
	if c.failVerdict.Load() > 0 {
		return Verdict{}, errR4AccountDown()
	}
	return c.verdicts[accountID+"/"+principalID+"/"+keyID], nil
}

func errR4AccountDown() error {
	return &r4AccountDownError{}
}

type r4AccountDownError struct{}

func (*r4AccountDownError) Error() string { return "account down" }

func (c *r4FeedClient) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (c *r4FeedClient) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	if cursor != "" {
		c.feedCursors.Add(1)
	}
	start := 0
	if cursor == "0" {
		start = 1
	} else if cursor == "1" {
		start = 2
	}
	out := []AccountEvent{}
	for i := start; i < len(c.events); i++ {
		out = append(out, c.events[i])
	}
	if len(out) == 0 {
		return nil, cursor, nil
	}
	return out, cursor, nil
}

func (c *r4FeedClient) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func r4P5Fixture(t *testing.T, events ...AccountEvent) (*usageFixture, *r4FeedClient) {
	t.Helper()
	f := newUsageFixture(t)
	client := &r4FeedClient{
		events: events,
		keys: map[string]Key{
			"key-1": {AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Products: []string{"sandbox"}},
		},
		verdicts: map[string]Verdict{
			"acc-1/pr-1/key-1": {Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1"}}},
		},
	}
	f.br.Accounts = client
	return f, client
}

func TestR4UnknownKeyEventAndVerdictEventBothApplyInOnePoll(t *testing.T) {
	f, _ := r4P5Fixture(t,
		AccountEvent{KeyID: "0xdead", Type: "key", Reason: "revoked"},
		AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"},
	)
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	var usable int64
	if err := f.store.db.QueryRow(`SELECT usable FROM key_states WHERE key_id='0xdead'`).Scan(&usable); err != nil {
		t.Fatalf("the unknown key was not looked at: %v", err)
	}
	if usable != 0 {
		t.Fatalf("the unknown key is marked usable=%d, want 0", usable)
	}
	var serve int64
	if err := f.store.db.QueryRow(`SELECT serve FROM triple_verdicts WHERE account_id='acc-1' AND principal_id='pr-1' AND key_id='key-1'`).Scan(&serve); err != nil {
		t.Fatalf("the verdict event was not applied after the key event: %v", err)
	}
	if serve != 1 {
		t.Fatalf("the refreshed triple serve=%d, want 1", serve)
	}
}

func TestR4FeedCursorSurvivesARestart(t *testing.T) {
	f, client := r4P5Fixture(t,
		AccountEvent{KeyID: "0xdead", Type: "key"},
	)
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := client.feedCursors.Load(); got != 1 {
		t.Fatalf("the second feed call did not pass the advanced cursor: %d", got)
	}
	third := &Broker{Store: f.store, Accounts: f.br.Accounts, Now: f.br.Now, AppID: "broker-1"}
	if err := third.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := client.feedCursors.Load(); got != 2 {
		t.Fatalf("a restart replayed the feed: cursor calls=%d", got)
	}
}

func TestR4VerdictEventWithoutAnAccountIsIgnored(t *testing.T) {
	f, client := r4P5Fixture(t,
		AccountEvent{KeyID: "key-1", Type: "verdict"},
	)
	before := client.verdictCalls.Load()
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if after := client.verdictCalls.Load(); after != before {
		t.Fatalf("a verdict event without an account was re-read: %d calls", after-before)
	}
}

func TestR4StuckFeedEventIsSkippedAfterTenMinutesWithAnAlert(t *testing.T) {
	f, client := r4P5Fixture(t,
		AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"},
		AccountEvent{KeyID: "key-1", Type: "key"},
	)
	client.failVerdict.Store(1)
	t0 := time.Unix(1800000000, 0)
	f.br.Now = func() time.Time { return t0 }
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	var serve int64
	if err := f.store.db.QueryRow(`SELECT serve FROM triple_verdicts WHERE account_id='acc-1' AND principal_id='pr-1' AND key_id='key-1'`).Scan(&serve); err != nil {
		t.Fatalf("the failed poll should not have refreshed anything: %v", err)
	}
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.br.Now = func() time.Time { return t0.Add(11 * time.Minute) }
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rec.alerts) == 0 {
		t.Fatal("a feed event stuck for 10 minutes raised no alert")
	}
	if f.br.feedCursor != "1" {
		t.Fatalf("the stuck event was not skipped: cursor=%q", f.br.feedCursor)
	}
}
