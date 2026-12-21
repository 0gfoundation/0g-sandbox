package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

type feedAccount struct {
	*stubAccount
	mu         sync.Mutex
	feedMu     sync.Mutex
	events     []AccountEvent
	verdictErr atomic.Int64
}

func (a *feedAccount) push(ev AccountEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, ev)
}

func (a *feedAccount) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	a.stubAccount.verdictCalls.Add(1)
	if a.verdictErr.Add(-1) >= 0 {
		return Verdict{}, errors.New("verdict read failed")
	}
	return a.stubAccount.verdicts[accountID+"/"+principalID+"/"+keyID], nil
}

func (a *feedAccount) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	start := 0
	if cursor != "" {
		for i := range a.events {
			if strings.EqualFold(cursor, indexCursor(i)) {
				start = i + 1
			}
		}
	}
	out := []AccountEvent{}
	for i := start; i < len(a.events); i++ {
		out = append(out, a.events[i])
	}
	if len(out) == 0 {
		return nil, "", nil
	}
	return out, indexCursor(start + len(out) - 1), nil
}

func indexCursor(i int) string {
	return "c" + itoa(int64(i))
}

func (a *feedAccount) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	outcomes := make([]ItemOutcome, 0, len(items))
	triples := map[UsageItemReport]bool{}
	for _, it := range items {
		triples[it] = true
		outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
	}
	verdicts := []Verdict{}
	for it := range triples {
		verdicts = append(verdicts, Verdict{Serve: false, Reason: "drained",
			PrincipalID: it.PrincipalID, KeyID: it.KeyID,
			Scopes: []Scope{{Kind: "account", ID: it.AccountID}}})
	}
	return outcomes, verdicts, nil
}

type k1Fixture struct {
	store *SQLiteStore
	br    *Broker
	acct  *feedAccount
}

func newK1Fixture(t *testing.T) *k1Fixture {
	t.Helper()
	dir := t.TempDir()
	store, err := OpenSQLite(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	inner := &stubAccount{
		keys: map[string]Key{
			"key-1": {AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Products: []string{"sandbox"}},
			"key-2": {AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-2", Products: []string{"sandbox"}},
			"key-3": {AccountID: "acc-2", PrincipalID: "pr-2", KeyID: "key-3", Products: []string{"sandbox"}},
		},
		verdicts: map[string]Verdict{},
	}
	inner.verdicts["acc-1/pr-1/key-1"] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1"}}}
	inner.verdicts["acc-1/pr-1/key-2"] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1"}}}
	inner.verdicts["acc-2/pr-2/key-3"] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-2"}}}
	acct := &feedAccount{stubAccount: inner}
	br := &Broker{
		Store: store, AppID: "broker-1", ChainID: 16602,
		Registry:   "0x1234567890123456789012345678901234567890",
		Accounts:   acct,
		MaxItemAge: 3600,
		Now:        func() time.Time { return time.Unix(1800000000, 0) },
	}
	now := br.Now().Unix()
	l := &Listing{AppID: "prov-1", URL: "https://p.example", Registry: br.Registry, ChainID: br.ChainID,
		Owner: "0xowner", Nonce: "n", ExpiresAt: now + 3600, State: ListingListed, BrokerAppID: "broker-1",
		FirstListedAt: now - 7200, CreatedAt: now, UpdatedAt: now, Rate: appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 1000, DiskGBKMinMicros: 1000}}
	if err := store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	for _, spec := range [][2]string{{"key-1", "acc-1"}, {"key-2", "acc-1"}, {"key-3", "acc-2"}} {
		o := k1Order(spec[0], spec[1])
		if err := store.CreateOrder(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	for _, tv := range []TripleVerdict{
		{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now},
		{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-2", Serve: true, RefreshedAt: now},
		{AccountID: "acc-2", PrincipalID: "pr-1", KeyID: "key-3", Serve: true, RefreshedAt: now},
	} {
		if err := store.SetTripleVerdict(context.Background(), tv); err != nil {
			t.Fatal(err)
		}
	}
	return &k1Fixture{store: store, br: br, acct: acct}
}

func k1Order(keyID, accountID string) *Order {
	id := "ord-" + keyID
	return &Order{ID: id, ProviderAppID: "prov-1", SandboxID: "sbx-" + keyID, AccountID: accountID,
		PrincipalID: "pr-1", KeyID: keyID, CPU: 2, MemGB: 4, DiskGB: 10,
		Rate:  appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 1000, DiskGBKMinMicros: 1000},
		State: OrderOpen, CreatedAt: 1, UpdatedAt: 1, OpenedAt: 1}
}

func (f *k1Fixture) report(t *testing.T, windowStart int64, keys ...string) map[string]ItemAnswer {
	t.Helper()
	items := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		account := "acc-1"
		if k == "key-3" {
			account = "acc-2"
		}
		items = append(items, map[string]any{
			"sandbox_id": "sbx-" + k, "order_id": "ord-" + k, "account_id": account,
			"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false,
		})
	}
	raw, _ := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": items})
	code, _, answers, _, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v for window %d", code, err, windowStart)
	}
	return answers
}

func (f *k1Fixture) setVerdict(keyID string, v Verdict) {
	f.acct.stubAccount.verdicts["acc-1/pr-1/"+keyID] = v
}

func TestK1KeyBudgetSpendsOnlyThatKey(t *testing.T) {
	f := newK1Fixture(t)
	w1 := int64(1800000000 - 120)
	answers := f.report(t, w1, "key-1", "key-2", "key-3")
	for _, k := range []string{"key-1", "key-2", "key-3"} {
		if answers["sbx-"+k].Verdict != "continue" {
			t.Fatalf("window 1 sbx-%s = %+v", k, answers["sbx-"+k])
		}
	}
	f.setVerdict("key-1", Verdict{Serve: false, Reason: "over_budget"})
	f.acct.push(AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict", Reason: "over_budget"})
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	answers = f.report(t, 1800000000-60, "key-1", "key-2", "key-3")
	if answers["sbx-key-1"].Verdict != "stop" || answers["sbx-key-1"].Reason != "over_budget" {
		t.Fatalf("key-1 = %+v", answers["sbx-key-1"])
	}
	if answers["sbx-key-2"].Verdict != "continue" {
		t.Fatalf("key-2 stopped by another key's budget: %+v", answers["sbx-key-2"])
	}
	if answers["sbx-key-3"].Verdict != "continue" {
		t.Fatalf("key-3 stopped by another key's budget: %+v", answers["sbx-key-3"])
	}
}

func TestK1TopUpServesAgainAfterFeedEvent(t *testing.T) {
	f := newK1Fixture(t)
	f.setVerdict("key-1", Verdict{Serve: false, Reason: "over_budget"})
	f.acct.push(AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"})
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a := f.report(t, 1800000000-120, "key-1"); a["sbx-key-1"].Verdict != "stop" {
		t.Fatalf("before top-up = %+v", a["sbx-key-1"])
	}
	f.setVerdict("key-1", Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1"}}})
	f.acct.push(AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"})
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a := f.report(t, 1800000000-60, "key-1"); a["sbx-key-1"].Verdict != "continue" {
		t.Fatalf("after top-up = %+v", a["sbx-key-1"])
	}
}

func TestK1ReportUsageVerdictsRefreshTriples(t *testing.T) {
	f := newK1Fixture(t)
	f.report(t, 1800000000-120, "key-1", "key-2")
	if err := f.br.DrainOutbox(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if a := f.report(t, 1800000000-60, "key-1", "key-2"); a["sbx-key-1"].Verdict != "stop" || a["sbx-key-2"].Verdict != "stop" {
		t.Fatalf("verdicts from ReportUsage were thrown away: %+v", a)
	}
}

func TestK1FailedRereadIsRetriedOnNextPoll(t *testing.T) {
	f := newK1Fixture(t)
	f.setVerdict("key-1", Verdict{Serve: false, Reason: "over_budget"})
	f.acct.verdictErr.Store(1)
	f.acct.push(AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"})
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatalf("first poll: %v", err)
	}
	if a := f.report(t, 1800000000-120, "key-1"); a["sbx-key-1"].Verdict != "continue" {
		t.Fatalf("a failed re-read must not leave a half-applied state: %+v", a["sbx-key-1"])
	}
	if got := f.acct.stubAccount.verdictCalls.Load(); got != 1 {
		t.Fatalf("verdict calls after first poll = %d, want 1", got)
	}
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatalf("second poll: %v", err)
	}
	if got := f.acct.stubAccount.verdictCalls.Load(); got != 2 {
		t.Fatalf("the failed event was not re-delivered on the next poll: verdict calls = %d, want 2", got)
	}
	if a := f.report(t, 1800000000-60, "key-1"); a["sbx-key-1"].Verdict != "stop" {
		t.Fatalf("retry did not apply the verdict: %+v", a["sbx-key-1"])
	}
}

func TestK1SuspensionSetThenCleared(t *testing.T) {
	f := newK1Fixture(t)
	stop := Verdict{Serve: false, Reason: "non_payment"}
	serve := Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1"}}}
	f.setVerdict("key-1", stop)
	f.setVerdict("key-2", stop)
	f.acct.push(AccountEvent{AccountID: "acc-1", Type: "suspension", Reason: "non_payment"})
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a := f.report(t, 1800000000-120, "key-1", "key-2"); a["sbx-key-1"].Verdict != "stop" || a["sbx-key-2"].Verdict != "stop" {
		t.Fatalf("suspension not applied: %+v", a)
	}
	f.setVerdict("key-1", serve)
	f.setVerdict("key-2", serve)
	f.acct.push(AccountEvent{AccountID: "acc-1", Type: "suspension", Reason: "cleared"})
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a := f.report(t, 1800000000-60, "key-1", "key-2"); a["sbx-key-1"].Verdict != "continue" || a["sbx-key-2"].Verdict != "continue" {
		t.Fatalf("cleared suspension not applied: %+v", a)
	}
}

func TestK1AccountEventWithUnknownReasonChangesNothing(t *testing.T) {
	f := newK1Fixture(t)
	f.acct.push(AccountEvent{AccountID: "acc-1", Type: "account", Reason: "something_new"})
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a := f.report(t, 1800000000-60, "key-1", "key-2"); a["sbx-key-1"].Verdict != "continue" || a["sbx-key-2"].Verdict != "continue" {
		t.Fatalf("an account event with an unknown reason changed the verdicts: %+v", a)
	}
}

func TestK1UnusableKeyStopsItsOpenOrders(t *testing.T) {
	f := newK1Fixture(t)
	if a := f.report(t, 1800000000-120, "key-1", "key-2"); a["sbx-key-1"].Verdict != "continue" {
		t.Fatalf("baseline = %+v", a)
	}
	k := f.acct.stubAccount.keys["key-1"]
	k.Suspended = true
	f.acct.stubAccount.keys["key-1"] = k
	f.acct.push(AccountEvent{AccountID: "acc-1", KeyID: "key-1", Type: "key", Reason: "suspended"})
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	answers := f.report(t, 1800000000-60, "key-1", "key-2")
	if answers["sbx-key-1"].Verdict != "stop" {
		t.Fatalf("an unusable key's open order was not stopped: %+v", answers["sbx-key-1"])
	}
	if answers["sbx-key-2"].Verdict != "continue" {
		t.Fatalf("another key affected: %+v", answers["sbx-key-2"])
	}
}
