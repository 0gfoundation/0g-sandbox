package acctbroker

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

type r5FeedClient struct {
	mu           sync.Mutex
	events       []AccountEvent
	keyFails     atomic.Bool
	verdictCalls atomic.Int64
	verdicts     map[string]Verdict
}

func (c *r5FeedClient) LookupKey(ctx context.Context, address string) (Key, error) {
	if c.keyFails.Load() {
		return Key{}, errors.New("key lookup down")
	}
	return Key{AccountID: address, KeyID: address, Products: []string{"sandbox"}}, nil
}

func (c *r5FeedClient) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	c.verdictCalls.Add(1)
	return c.verdicts[accountID+"/"+principalID+"/"+keyID], nil
}

func (c *r5FeedClient) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (c *r5FeedClient) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	start := 0
	if cursor != "" {
		n, err := strconv.Atoi(cursor)
		if err == nil {
			start = n + 1
		}
	}
	if start >= len(c.events) {
		return nil, cursor, nil
	}
	out := []AccountEvent{}
	for i := start; i < len(c.events); i++ {
		out = append(out, c.events[i])
	}
	return out, strconv.Itoa(len(c.events) - 1), nil
}

func (c *r5FeedClient) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func r5FeedFixture(t *testing.T, events ...AccountEvent) (*usageFixture, *r5FeedClient) {
	t.Helper()
	f := newUsageFixture(t)
	client := &r5FeedClient{
		events: events,
		verdicts: map[string]Verdict{
			"acc-1/pr-1/key-1": {Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1"}}},
		},
	}
	f.br.Accounts = client
	return f, client
}

func TestR5AppliedFeedEventsAreNotAppliedAgainNextPoll(t *testing.T) {
	f, client := r5FeedFixture(t,
		AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"},
		AccountEvent{KeyID: "key-fail", Type: "key"},
	)
	if err := f.store.SetKeyUsable(context.Background(), "key-fail", false, 0); err != nil {
		t.Fatal(err)
	}
	client.keyFails.Store(true)
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := client.verdictCalls.Load(); got != 1 {
		t.Fatalf("the first poll read the verdict %d times, want 1", got)
	}
	client.keyFails.Store(false)
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := client.verdictCalls.Load(); got != 1 {
		t.Fatalf("the second poll re-applied an already applied event: %d verdict reads, want 1", got)
	}
	var usable int64
	if err := f.store.db.QueryRow(`SELECT usable FROM key_states WHERE key_id='key-fail'`).Scan(&usable); err != nil {
		t.Fatal(err)
	}
	if usable != 1 {
		t.Fatalf("the failing event was not retried: key-fail marked usable=%d, want 1", usable)
	}
}

func TestR5FeedSkipIsPerEventAndTheAlertNamesIt(t *testing.T) {
	f, client := r5FeedFixture(t,
		AccountEvent{KeyID: "key-fail", Type: "key"},
		AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"},
	)
	client.keyFails.Store(true)
	t0 := time.Unix(1800000000, 0)
	f.br.Now = func() time.Time { return t0 }
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.br.Now = func() time.Time { return t0.Add(11 * time.Minute) }
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	alerts := rec.ofKind(alert.KindFeedEventStuck)
	if len(alerts) != 1 {
		t.Fatalf("skip alerts = %d, want 1", len(alerts))
	}
	if _, named := alerts[0].details["event"]; !named {
		t.Fatalf("the stuck alert does not name the event: %v", alerts[0].details)
	}
	if got := client.verdictCalls.Load(); got != 1 {
		t.Fatalf("the healthy event behind the stuck one was applied %d times, want 1", got)
	}
	if f.br.feedCursor != "1" {
		t.Fatalf("the cursor did not advance past the skipped event: %q", f.br.feedCursor)
	}
}

func TestR5PrincipalEventRereadsThatPrincipalsTriples(t *testing.T) {
	f, _ := r5FeedFixture(t,
		AccountEvent{PrincipalID: "pr-1", Type: "principal"},
	)
	now := f.br.Now().Unix()
	seedOrderTriple(t, f, "ord-r5b-1", "prov-1", "sbx-r5b-1", "acc-1", "pr-1", "key-1", OrderOpen, now)
	seedOrderTriple(t, f, "ord-r5b-2", "prov-1", "sbx-r5b-2", "acc-2", "pr-2", "key-2", OrderOpen, now)
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: false, Reason: "old", RefreshedAt: now - 30*60}); err != nil {
		t.Fatal(err)
	}
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	cached, err := f.store.TripleVerdicts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	refreshed := false
	for _, tv := range cached {
		if tv.PrincipalID != "pr-1" {
			continue
		}
		if tv.Serve && tv.RefreshedAt >= now {
			refreshed = true
		}
	}
	if !refreshed {
		t.Fatal("a principal event did not re-read that principal's triples")
	}
}
