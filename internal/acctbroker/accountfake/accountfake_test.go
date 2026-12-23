package accountfake

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

func item(eventID string, qty, rate, amount int64, windowStart int64) acctbroker.UsageItemReport {
	return acctbroker.UsageItemReport{EventID: eventID, AccountID: "acc-1", QuantityMicros: qty,
		RateMicros: rate, AmountMicros: amount, WindowStart: windowStart}
}

func TestClientBehavesLikeAccount(t *testing.T) {
	now := int64(1800000000)
	c := NewFromAt(File{
		Keys: map[string]KeyEntry{
			"0xabc": {AccountID: "acc-1", PrincipalID: "pr-1", Products: []string{"sandbox"}},
		},
		Balances: map[string]int64{"acc-1": 5000},
	}, func() int64 { return now })
	ctx := context.Background()
	key, err := c.LookupKey(ctx, "0xabc")
	if err != nil || key.AccountID != "acc-1" || key.KeyID != "0xabc" || len(key.Products) != 1 {
		t.Fatalf("key = %+v %v", key, err)
	}
	if _, err := c.LookupKey(ctx, "0xdef"); err == nil {
		t.Fatal("unknown key accepted")
	}
	outcomes, verdicts, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{item("ev-1", 1000, 100000, 100, now-60)})
	if err != nil || len(outcomes) != 1 || outcomes[0].Outcome != "applied" {
		t.Fatalf("applied = %v %v", outcomes, err)
	}
	if len(verdicts) != 1 || !verdicts[0].Serve {
		t.Fatalf("verdicts = %+v", verdicts)
	}
	if bal := c.Balance("acc-1"); bal != 4900 {
		t.Fatalf("balance = %d", bal)
	}
	outcomes, _, err = c.ReportUsage(ctx, []acctbroker.UsageItemReport{item("ev-1", 1000, 100000, 100, now-60)})
	if err != nil || outcomes[0].Outcome != "duplicate" {
		t.Fatalf("repeat = %v %v", outcomes, err)
	}
	if bal := c.Balance("acc-1"); bal != 4900 {
		t.Fatalf("double-send reduced twice: %d", bal)
	}
	c.SetStopped("acc-1", true, "non_payment")
	v, _ := c.Verdict(ctx, "acc-1", "pr-1", "0xabc")
	if v.Serve || v.Reason != "non_payment" {
		t.Fatalf("verdict after stop = %+v", v)
	}
	c.SetStopped("acc-1", false, "")
	if v2, _ := c.Verdict(ctx, "acc-1", "pr-1", "0xabc"); !v2.Serve {
		t.Fatal("resume failed")
	}
	c.SetReclaim("acc-1", true)
	if ok, _ := c.ReclaimCheck(ctx, "acc-1"); !ok {
		t.Fatal("reclaim false")
	}
	if ids := c.AppliedEventIDs(); !ids["ev-1"] || len(ids) != 1 {
		t.Fatalf("applied = %v", ids)
	}
}

func TestClientChecksArithmetic(t *testing.T) {
	c := NewFrom(File{Balances: map[string]int64{"acc-1": 1_000_000}})
	ctx := context.Background()
	cases := []struct {
		eventID           string
		qty, rate, amount int64
		want              string
	}{
		{"ev-ok", 1000, 100000, 100, "applied"},
		{"ev-ok-half", 1500, 1000, 2, "applied"},
		{"ev-ok-off-by-one", 1000, 100000, 101, "applied"},
		{"ev-bad", 1000, 100000, 900, "rejected"},
		{"ev-bad-half", 1500, 1000, 0, "rejected"},
	}
	for _, tc := range cases {
		outcomes, _, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{item(tc.eventID, tc.qty, tc.rate, tc.amount, 0)})
		if err != nil {
			t.Fatal(err)
		}
		if outcomes[0].Outcome != tc.want {
			t.Fatalf("%s: outcome = %s, want %s", tc.eventID, outcomes[0].Outcome, tc.want)
		}
	}
}

func TestClientRefusesOldAndLargeItems(t *testing.T) {
	now := int64(1800000000)
	c := NewFromAt(File{Balances: map[string]int64{"acc-1": 1_000_000_000}, MaxItemAgeSecs: 3600, MaxItemMicros: 1000},
		func() int64 { return now })
	ctx := context.Background()
	outcomes, _, _ := c.ReportUsage(ctx, []acctbroker.UsageItemReport{item("ev-old", 1000, 100000, 100, now-7200)})
	if outcomes[0].Outcome != "rejected" || outcomes[0].Reason != "too_old" {
		t.Fatalf("old item = %+v", outcomes[0])
	}
	outcomes, _, _ = c.ReportUsage(ctx, []acctbroker.UsageItemReport{item("ev-big", 100000, 100000, 10000, now-60)})
	if outcomes[0].Outcome != "rejected" || outcomes[0].Reason != "too_large" {
		t.Fatalf("large item = %+v", outcomes[0])
	}
	outcomes, _, _ = c.ReportUsage(ctx, []acctbroker.UsageItemReport{item("ev-fresh", 1000, 100000, 100, now-60)})
	if outcomes[0].Outcome != "applied" {
		t.Fatalf("fresh item = %+v", outcomes[0])
	}
}

func TestClientReturnsEachOutcome(t *testing.T) {
	c := NewFrom(File{Balances: map[string]int64{"acc-1": 1_000_000}})
	ctx := context.Background()
	for _, outcome := range []string{"applied", "duplicate", "held", "rejected", "event_id_collision"} {
		eventID := "ev-" + outcome
		c.ForceOutcome(eventID, outcome)
		got, _, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{item(eventID, 1000, 100000, 100, 0)})
		if err != nil {
			t.Fatal(err)
		}
		if got[0].Outcome != outcome {
			t.Fatalf("forced %s = %s", outcome, got[0].Outcome)
		}
	}
}

func TestClientSuspendedAndExpiredKeys(t *testing.T) {
	now := int64(1800000000)
	c := NewFromAt(File{Keys: map[string]KeyEntry{
		"0xsusp": {AccountID: "acc-1", PrincipalID: "pr-1", Products: []string{"sandbox"}, Suspended: true},
		"0xexp":  {AccountID: "acc-2", PrincipalID: "pr-2", Products: []string{"sandbox"}, ExpiresAt: now - 1},
		"0xfine": {AccountID: "acc-3", PrincipalID: "pr-3", Products: []string{"sandbox"}, ExpiresAt: now + 3600},
	}, Balances: map[string]int64{"acc-3": 1}}, func() int64 { return now })
	ctx := context.Background()
	k, err := c.LookupKey(ctx, "0xsusp")
	if err != nil || !k.Suspended {
		t.Fatalf("suspended key = %+v %v", k, err)
	}
	if v, _ := c.Verdict(ctx, "acc-1", "pr-1", "0xsusp"); v.Serve || v.Reason != "key_suspended" {
		t.Fatalf("suspended verdict = %+v", v)
	}
	if v, _ := c.Verdict(ctx, "acc-2", "pr-2", "0xexp"); v.Serve || v.Reason != "key_expired" {
		t.Fatalf("expired verdict = %+v", v)
	}
	if v, _ := c.Verdict(ctx, "acc-3", "pr-3", "0xfine"); !v.Serve {
		t.Fatalf("valid verdict = %+v", v)
	}
}

func TestClientEmitsFourFeedKinds(t *testing.T) {
	c := NewFrom(File{})
	c.PushEvent(FeedEvent{AccountID: "acc-1", Type: "suspension", Reason: "non_payment"})
	c.PushEvent(FeedEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "0xk", Type: "verdict", Reason: "over_budget"})
	c.PushEvent(FeedEvent{AccountID: "acc-1", KeyID: "0xk", Type: "key", Reason: "rotated"})
	c.PushEvent(FeedEvent{AccountID: "acc-2", Type: "account", Reason: "resumed"})
	ctx := context.Background()
	events, cursor, err := c.Feed(ctx, "")
	if err != nil || len(events) != 4 || cursor != "3" {
		t.Fatalf("feed = %v %s %v", events, cursor, err)
	}
	kinds := map[string]bool{}
	for _, ev := range events {
		kinds[ev.Type] = true
	}
	for _, kind := range []string{"verdict", "suspension", "key", "account"} {
		if !kinds[kind] {
			t.Fatalf("kind %s missing: %+v", kind, events)
		}
	}
	more, next, err := c.Feed(ctx, cursor)
	if err != nil || len(more) != 0 {
		t.Fatalf("second feed = %v %s %v", more, next, err)
	}
}

func TestLoadFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "account.json")
	raw, _ := json.Marshal(File{
		Keys:        map[string]KeyEntry{"0xabc": {AccountID: "acc-1", Products: []string{"sandbox"}}},
		Balances:    map[string]int64{"acc-1": 5000},
		FailReports: 1,
	})
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := LoadAt(path, func() int64 { return time.Now().Unix() })
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, _, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{item("ev-1", 1000, 100000, 100, 0)}); err == nil {
		t.Fatal("injected failure missing")
	}
	if bal := c.Balance("acc-1"); bal != 5000 {
		t.Fatalf("balance after failed report = %d", bal)
	}
	if _, _, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{item("ev-1", 1000, 100000, 100, 0)}); err != nil {
		t.Fatal(err)
	}
	if bal := c.Balance("acc-1"); bal != 4900 {
		t.Fatalf("balance = %d", bal)
	}
}
