package acctbroker_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	acctbroker "github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

type k4Account struct {
	failingAccounts map[string]bool
	dropOutcomeFor  map[string]bool
	seen            []acctbroker.UsageItemReport
	perCall         [][]acctbroker.UsageItemReport
}

func (a *k4Account) ReportUsage(ctx context.Context, items []acctbroker.UsageItemReport) ([]acctbroker.ItemOutcome, []acctbroker.Verdict, error) {
	if len(items) > 0 && a.failingAccounts[items[0].AccountID] {
		return nil, nil, errAccountDown{}
	}
	a.seen = append(a.seen, items...)
	a.perCall = append(a.perCall, items)
	outcomes := []acctbroker.ItemOutcome{}
	for _, it := range items {
		if a.dropOutcomeFor[it.EventID] {
			continue
		}
		outcomes = append(outcomes, acctbroker.ItemOutcome{EventID: it.EventID, Outcome: "applied"})
	}
	return outcomes, nil, nil
}

func (a *k4Account) LookupKey(ctx context.Context, address string) (acctbroker.Key, error) {
	return acctbroker.Key{}, errAccountDown{}
}

func (a *k4Account) Verdict(ctx context.Context, accountID, principalID, keyID string) (acctbroker.Verdict, error) {
	return acctbroker.Verdict{}, nil
}

func (a *k4Account) Verdicts(ctx context.Context, entries []acctbroker.VerdictEntry) ([]acctbroker.VerdictAnswer, error) {
	return acctbroker.VerdictsOneByOne(ctx, a.Verdict, entries)
}

func (a *k4Account) Feed(ctx context.Context, cursor string) ([]acctbroker.AccountEvent, string, error) {
	return nil, "", nil
}

func (a *k4Account) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func (a *k4Account) eventIDs() []string {
	out := []string{}
	for _, it := range a.seen {
		out = append(out, it.EventID)
	}
	return out
}

func (a *k4Account) callEventIDs(call int) []string {
	out := []string{}
	for _, it := range a.perCall[call] {
		out = append(out, it.EventID)
	}
	return out
}

func newK4Fixture(t *testing.T, sandboxesA int) (*acctbroker.SQLiteStore, *acctbroker.Broker, *k4Account) {
	t.Helper()
	dir := t.TempDir()
	store, err := acctbroker.OpenSQLite(dir + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	acct := &k4Account{failingAccounts: map[string]bool{}, dropOutcomeFor: map[string]bool{}}
	br := &acctbroker.Broker{Store: store,
		AppID:    "broker-1",
		Accounts: acct,
		Now:      func() time.Time { return time.Unix(atomic.LoadInt64(&k4TestClock), 0) }}
	now := br.Now().Unix()
	if err := store.UpsertListing(context.Background(), &acctbroker.Listing{AppID: "prov-1",
		URL:           "https://p.example",
		Owner:         "0xowner",
		State:         acctbroker.ListingListed,
		BrokerAppID:   "broker-1",
		FirstListedAt: now - 7200,
		CreatedAt:     now,
		UpdatedAt:     now,
		Rate:          appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 1000, DiskGBKMinMicros: 1000}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < sandboxesA; i++ {
		sbx := fmt.Sprintf("sbx-a-%02d", i)
		if err := store.CreateOrder(context.Background(), tbOpenOrder("ord-"+sbx, "prov-1", sbx, "acc-1", "pr-1", "key-1")); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CreateOrder(context.Background(), tbOpenOrder("ord-sbx-b", "prov-1", "sbx-b", "acc-2", "pr-2", "key-2")); err != nil {
		t.Fatal(err)
	}
	for _, tv := range []acctbroker.TripleVerdict{
		{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now},
		{AccountID: "acc-2", PrincipalID: "pr-2", KeyID: "key-2", Serve: true, RefreshedAt: now},
	} {
		if err := store.SetTripleVerdict(context.Background(), tv); err != nil {
			t.Fatal(err)
		}
	}
	return store, br, acct
}

func (f *k4Fixture) report(t *testing.T, br *acctbroker.Broker, windowStart int64, sandboxesA int) {
	t.Helper()
	items := []map[string]any{}
	for i := 0; i < sandboxesA; i++ {
		sbx := fmt.Sprintf("sbx-a-%02d", i)
		items = append(items, map[string]any{
			"sandbox_id": sbx, "order_id": "ord-" + sbx, "account_id": "acc-1",
			"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false})
	}
	items = append(items, map[string]any{
		"sandbox_id": "sbx-b", "order_id": "ord-sbx-b", "account_id": "acc-2",
		"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false})
	raw, _ := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": items})
	code, _, _, _, err := br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
}

type k4Fixture struct{}

func pendingFor(t *testing.T, store *acctbroker.SQLiteStore, accountID string) int {
	t.Helper()
	pending, err := store.PendingOutbox(context.Background(), 1_000_000)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range pending {
		if e.Items[0].AccountID == accountID {
			n++
		}
	}
	return n
}

func TestK4StuckAccountNeverDelaysTheHealthyOne(t *testing.T) {
	store, br, acct := newK4Fixture(t, 10)
	acct.failingAccounts["acc-1"] = true
	base := int64(1800000000 / 60 * 60)
	for w := 0; w < 12; w++ {
		windowStart := base - 60*int64(12-w)
		f := k4Fixture{}
		f.report(t, br, windowStart, 10)
		if err := br.DrainOutbox(context.Background(), 100); err == nil {
			t.Fatal("drain with a failing account should report the failure")
		}
		if got := pendingFor(t, store, "acc-2"); got != 0 {
			t.Fatalf("minute %d: healthy account backlog = %d, want 0", w, got)
		}
	}
	if got := pendingFor(t, store, "acc-1"); got != 120 {
		t.Fatalf("failing account backlog = %d, want 120", got)
	}
	acct.failingAccounts["acc-1"] = false
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := pendingFor(t, store, "acc-1"); got != 0 {
		t.Fatalf("after recovery: acc-1 backlog = %d, want 0", got)
	}
	if len(acct.seen) != 120*3+12*3 {
		t.Fatalf("applied items = %d, want %d", len(acct.seen), 120*3+12*3)
	}
	lastByResource := map[string]int64{}
	for _, it := range acct.seen {
		if it.AccountID != "acc-1" {
			continue
		}
		if prev, ok := lastByResource[it.Resource]; ok && it.WindowStart < prev {
			t.Fatalf("%s entries left out of order: window %d after %d", it.Resource, it.WindowStart, prev)
		}
		lastByResource[it.Resource] = it.WindowStart
	}
}

var k4TestClock int64 = 1800000000

func k4Advance(t *testing.T, br *acctbroker.Broker) {
	t.Helper()
	atomic.AddInt64(&k4TestClock, 700)
}

func TestK4MissingOutcomeLeavesOnlyItsOwnWindowPending(t *testing.T) {
	store, br, acct := newK4Fixture(t, 1)
	base := int64(1800000000 / 60 * 60)
	ids1 := reportBothAccounts(t, br, base-120)
	ids2 := reportBothAccounts(t, br, base-60)
	if len(ids1) == 0 {
		t.Fatal("no items for window 1")
	}
	acct.dropOutcomeFor[ids1[0]] = true
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := pendingFor(t, store, "acc-1"); got != 1 {
		t.Fatalf("acc-1 pending = %d, want 1: only the unanswered window waits", got)
	}
	if got := pendingFor(t, store, "acc-2"); got != 0 {
		t.Fatalf("acc-2 pending = %d, want 0", got)
	}
	judged := map[string]bool{}
	for _, call := range acct.perCall {
		for _, it := range call {
			judged[it.EventID] = true
		}
	}
	for _, it := range ids2 {
		if !judged[it] {
			t.Fatal("the window after the unanswered one was not judged in the same pass")
		}
	}
	acct.dropOutcomeFor[ids1[0]] = false
	k4Advance(t, br)
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := pendingFor(t, store, "acc-1"); got != 0 {
		t.Fatalf("after the outcome returns: acc-1 pending = %d, want 0", got)
	}
	sentTwice := map[string]int{}
	for _, call := range acct.perCall {
		for _, it := range call {
			sentTwice[it.EventID]++
		}
	}
	for ev, n := range sentTwice {
		if n > 2 {
			t.Fatalf("event %s was sent %d times over two passes, want at most one per pass", ev, n)
		}
	}
	_ = ids2
}

func reportBothAccounts(t *testing.T, br *acctbroker.Broker, windowStart int64) []string {
	t.Helper()
	items := []map[string]any{
		{"sandbox_id": "sbx-a-00", "order_id": "ord-sbx-a-00", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
			"run_secs": 60, "present": true, "closed": false},
		{"sandbox_id": "sbx-b", "order_id": "ord-sbx-b", "account_id": "acc-2", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
			"run_secs": 60, "present": true, "closed": false},
	}
	raw, _ := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": items})
	code, _, _, billed, err := br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	ids := []string{}
	for _, it := range billed {
		if it.AccountID == "acc-1" {
			ids = append(ids, it.EventID)
		}
	}
	return ids
}
