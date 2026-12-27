package acctbroker_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	acctbroker "github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

type k2Account struct {
	mu sync.Mutex

	perCall    [][]acctbroker.UsageItemReport
	seenCount  map[string]int
	itemsSeen  int
	latency    time.Duration
	outcomeFor map[string]string
	failFor    map[string]bool
	blockUntil func(ctx context.Context) error
	onCall     func(ctx context.Context)
}

func (a *k2Account) ReportUsage(ctx context.Context, items []acctbroker.UsageItemReport) ([]acctbroker.ItemOutcome, []acctbroker.Verdict, error) {
	if a.blockUntil != nil {
		if err := a.blockUntil(ctx); err != nil {
			return nil, nil, err
		}
	}
	if a.onCall != nil {
		a.onCall(ctx)
	}
	if a.latency > 0 {
		select {
		case <-time.After(a.latency):
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(items) > 0 && a.failFor[items[0].AccountID] {
		return nil, nil, errAccountDown{}
	}
	if a.seenCount == nil {
		a.seenCount = map[string]int{}
	}
	a.perCall = append(a.perCall, items)
	a.itemsSeen += len(items)
	for _, it := range items {
		a.seenCount[it.EventID]++
	}
	outcomes := []acctbroker.ItemOutcome{}
	for _, it := range items {
		oc, ok := a.outcomeFor[it.EventID]
		if !ok {
			oc = "applied"
		}
		if oc == "" {
			continue
		}
		outcomes = append(outcomes, acctbroker.ItemOutcome{EventID: it.EventID, Outcome: oc})
	}
	return outcomes, nil, nil
}

func (a *k2Account) LookupKey(ctx context.Context, address string) (acctbroker.Key, error) {
	return acctbroker.Key{}, errAccountDown{}
}

func (a *k2Account) Verdict(ctx context.Context, accountID, principalID, keyID string) (acctbroker.Verdict, error) {
	return acctbroker.Verdict{}, nil
}

func (a *k2Account) Verdicts(ctx context.Context, entries []acctbroker.VerdictEntry) ([]acctbroker.VerdictAnswer, error) {
	return acctbroker.VerdictsOneByOne(ctx, a.Verdict, entries)
}

func (a *k2Account) Feed(ctx context.Context, cursor string) ([]acctbroker.AccountEvent, string, error) {
	return nil, "", nil
}

func (a *k2Account) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func (a *k2Account) calls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.perCall)
}

func (a *k2Account) maxCallItems() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	max := 0
	for _, c := range a.perCall {
		if len(c) > max {
			max = len(c)
		}
	}
	return max
}

func (a *k2Account) sentTwice() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var twice []string
	for id, n := range a.seenCount {
		if n > 1 {
			twice = append(twice, id)
		}
	}
	return twice
}

func newK2Fixture(t *testing.T, sandboxes int, account string) (*acctbroker.SQLiteStore, *acctbroker.Broker, *k2Account) {
	t.Helper()
	dir := t.TempDir()
	store, err := acctbroker.OpenSQLite(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	acct := &k2Account{outcomeFor: map[string]string{}, failFor: map[string]bool{}}
	br := &acctbroker.Broker{Store: store,
		AppID:              "broker-1",
		Accounts:           acct,
		MaxItemAge:         86400,
		ReportItemsPerCall: 200,
		Now:                func() time.Time { return time.Unix(1800000000, 0) }}
	now := br.Now().Unix()
	if err := store.UpsertListing(context.Background(), &acctbroker.Listing{AppID: "prov-1",
		URL:           "https://p.example",
		Owner:         "0xowner",
		State:         acctbroker.ListingListed,
		BrokerAppID:   "broker-1",
		FirstListedAt: now - 86400,
		CreatedAt:     now,
		UpdatedAt:     now,
		Rate:          appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 1000, DiskGBKMinMicros: 1000}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < sandboxes; i++ {
		sbx := fmt.Sprintf("sbx-a-%03d", i)
		if err := store.CreateOrder(context.Background(), tbOpenOrder("ord-"+sbx, "prov-1", sbx, account, "pr-1", "key-1")); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetTripleVerdict(context.Background(), acctbroker.TripleVerdict{
		AccountID: account, PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now}); err != nil {
		t.Fatal(err)
	}
	return store, br, acct
}

func k2ReportWindow(t *testing.T, br *acctbroker.Broker, windowStart int64, sandboxes int, account string) []string {
	t.Helper()
	items := []map[string]any{}
	for i := 0; i < sandboxes; i++ {
		sbx := fmt.Sprintf("sbx-a-%03d", i)
		items = append(items, map[string]any{
			"sandbox_id": sbx, "order_id": "ord-" + sbx, "account_id": account,
			"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false})
	}
	raw, _ := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": items})
	code, _, _, billed, err := br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	ids := []string{}
	for _, it := range billed {
		ids = append(ids, it.EventID)
	}
	return ids
}

func TestOneCallCarriesManyWindowsAndABacklogDrains(t *testing.T) {
	store, br, acct := newK2Fixture(t, 1, "acc-1")
	const windows = 360
	base := int64(1800000000 / 60 * 60)
	for w := 0; w < windows; w++ {
		k2ReportWindow(t, br, base-60*int64(windows-w), 1, "acc-1")
	}
	acct.latency = 16 * time.Millisecond
	passes := 0
	for passes < 30 {
		passes++
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		err := br.DrainOutbox(ctx, 1000)
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("drain %d: %v", passes, err)
		}
		pending, perr := store.PendingOutbox(context.Background(), 1_000_000)
		if perr != nil {
			t.Fatal(perr)
		}
		if len(pending) == 0 {
			break
		}
	}
	pending, _ := store.PendingOutbox(context.Background(), 1_000_000)
	if len(pending) != 0 {
		t.Fatalf("backlog = %d after %d passes", len(pending), passes)
	}
	if passes > 24 {
		t.Fatalf("drained only after %d passes", passes)
	}
	if twice := acct.sentTwice(); len(twice) != 0 {
		t.Fatalf("%d windows sent twice, first %s", len(twice), twice[0])
	}
	if acct.maxCallItems() == 3 {
		t.Fatalf("every call carried a single window: max call items = %d", acct.maxCallItems())
	}
	if acct.maxCallItems() > br.ReportItemsPerCall {
		t.Fatalf("a call carried %d items, over the cap %d", acct.maxCallItems(), br.ReportItemsPerCall)
	}
	if got := acct.calls(); got > windows {
		t.Fatalf("%d calls for %d windows", got, windows)
	}
}

func TestRefusedWindowDoesNotHoldUpTheSameCall(t *testing.T) {
	store, br, acct := newK2Fixture(t, 1, "acc-1")
	base := int64(1800000000 / 60 * 60)
	w1 := k2ReportWindow(t, br, base-180, 1, "acc-1")
	w2 := k2ReportWindow(t, br, base-120, 1, "acc-1")
	w3 := k2ReportWindow(t, br, base-60, 1, "acc-1")
	for _, id := range w2 {
		acct.outcomeFor[id] = "rejected"
	}
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	pending, _ := store.PendingOutbox(context.Background(), 100)
	if len(pending) != 0 {
		t.Fatalf("the refused window held up its account: %d pending", len(pending))
	}
	for _, ids := range [][]string{w1, w3} {
		for _, id := range ids {
			if acct.seenCount[id] != 1 {
				t.Fatalf("event %s sent %d times", id, acct.seenCount[id])
			}
		}
	}
	callsAfterFirst := acct.calls()
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if acct.calls() != callsAfterFirst {
		t.Fatal("the refused window was re-sent on a later pass")
	}
}

func TestPassEndDuringACallMarksNothingAndMovesOn(t *testing.T) {
	_, br, acct := newK2Fixture(t, 1, "acc-1")
	base := int64(1800000000 / 60 * 60)
	k2ReportWindow(t, br, base-60, 1, "acc-1")
	acct.blockUntil = func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := br.DrainOutbox(ctx, 100); err == nil {
		t.Fatal("a call cut off by the pass's end should error")
	}
	if acct.itemsSeen != 0 {
		t.Fatalf("the account reported %d items from a failed call", acct.itemsSeen)
	}
}

func TestCallAnswerIsWrittenWhenThePassEnds(t *testing.T) {
	store, br, acct := newK2Fixture(t, 1, "acc-1")
	base := int64(1800000000 / 60 * 60)
	k2ReportWindow(t, br, base-60, 1, "acc-1")
	passCtx, endPass := context.WithCancel(context.Background())
	acct.onCall = func(ctx context.Context) { endPass() }
	if err := br.DrainOutbox(passCtx, 100); err != nil {
		t.Fatalf("drain: %v", err)
	}
	pending, _ := store.PendingOutbox(context.Background(), 100)
	if len(pending) != 0 {
		t.Fatalf("the answer was not written when the pass ended: %d pending", len(pending))
	}
}

func TestALargeWindowGoesAlone(t *testing.T) {
	_, br, acct := newK2Fixture(t, 1, "acc-1")
	base := int64(1800000000 / 60 * 60)
	big := k2ReportWindow(t, br, base-120, 1, "acc-1")
	_ = big
	k2ReportWindow(t, br, base-60, 1, "acc-1")
	br.ReportItemsPerCall = 2
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if acct.maxCallItems() != 3 {
		t.Fatalf("max call items = %d, a window of 3 should have gone alone under a cap of 2", acct.maxCallItems())
	}
	if acct.calls() < 2 {
		t.Fatalf("%d calls, each window should still have gone out", acct.calls())
	}
}

func TestALongBacklogIsSentInOnePassAndNobodyWaitsForAllOfIt(t *testing.T) {
	store, br, acct := newK2Fixture(t, 1, "acc-1")
	const windows = 360
	base := int64(1800000000 / 60 * 60)
	for w := 0; w < windows; w++ {
		k2ReportWindow(t, br, base-60*int64(windows-w), 1, "acc-1")
	}
	if err := store.CreateOrder(context.Background(), tbOpenOrder("ord-b", "prov-1", "sbx-b", "acc-2", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"window_start": base - 60, "window_end": base, "items": []map[string]any{{
		"sandbox_id": "sbx-b", "order_id": "ord-b", "account_id": "acc-2",
		"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false}}})
	if code, _, _, _, err := br.HandleUsage(context.Background(), "prov-1", raw); err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	if err := br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	pending, err := store.PendingOutbox(context.Background(), 1_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("%d of %d minutes are left after a pass that had time for all: an account with this many sandboxes never catches up", len(pending), windows)
	}
	before, turn := 0, -1
	for i, call := range acct.perCall {
		if call[0].AccountID == "acc-2" {
			turn = i
			break
		}
		before += len(call)
	}
	if turn < 0 || before > 1000 {
		t.Fatalf("the second account was served in call %d, after %d items of the first; its turn comes after 1000 at the latest", turn+1, before)
	}
}
