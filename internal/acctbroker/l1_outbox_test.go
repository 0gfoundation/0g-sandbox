package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type l1Accounts struct {
	maxItemAge int64
	now        func() time.Time
	hang       map[string]bool
	fail       map[string]bool
	drop       map[string]bool
	unknown    map[string]bool
	reject     map[string]bool
	applied    map[string]bool
	mu         sync.Mutex
	perCall    [][]UsageItemReport
}

func (a *l1Accounts) LookupKey(ctx context.Context, address string) (Key, error) {
	return Key{}, ErrKeyUnknown
}

func (a *l1Accounts) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	left := int64(1)
	return Verdict{Serve: true, PrincipalID: principalID, KeyID: keyID,
		Scopes: []Scope{{Kind: "account", ID: accountID, LeftMicros: &left}}}, nil
}

func (a *l1Accounts) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func (a *l1Accounts) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func (a *l1Accounts) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	account := ""
	if len(items) > 0 {
		account = items[0].AccountID
	}
	a.mu.Lock()
	a.perCall = append(a.perCall, items)
	hang := a.hang[account]
	fail := a.fail[account]
	a.mu.Unlock()
	if hang {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	if fail {
		return nil, nil, fmt.Errorf("l1: injected report failure")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	outcomes := make([]ItemOutcome, 0, len(items))
	verdicts := map[UsageItemReport]bool{}
	for _, it := range items {
		verdicts[it] = true
		now := a.now().Unix()
		switch {
		case a.drop[it.EventID]:
			continue
		case a.unknown[it.EventID]:
			outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "deferred"})
		case a.reject[it.EventID]:
			outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "rejected", Reason: "policy"})
		case a.maxItemAge > 0 && it.WindowStart < now-a.maxItemAge:
			outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "rejected", Reason: "too_old"})
		case a.applied[it.EventID]:
			outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "duplicate", Reason: "seen"})
		default:
			a.applied[it.EventID] = true
			outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
		}
	}
	outs := []Verdict{}
	for it := range verdicts {
		left := int64(1)
		outs = append(outs, Verdict{Serve: true, PrincipalID: it.PrincipalID, KeyID: it.KeyID,
			Scopes: []Scope{{Kind: "account", ID: it.AccountID, LeftMicros: &left}}})
	}
	return outcomes, outs, nil
}

func (a *l1Accounts) calls() [][]UsageItemReport {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([][]UsageItemReport, len(a.perCall))
	copy(out, a.perCall)
	return out
}

func (a *l1Accounts) resetCalls() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.perCall = nil
}

func (a *l1Accounts) callEventCount() map[string]int {
	out := map[string]int{}
	for _, call := range a.calls() {
		for _, it := range call {
			out[it.EventID]++
		}
	}
	return out
}

func (a *l1Accounts) appliedIDs() map[string]bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]bool{}
	for k, v := range a.applied {
		out[k] = v
	}
	return out
}

type l1Alerter struct {
	mu      sync.Mutex
	entries []alert.Entry
}

func (a *l1Alerter) Notify(_ context.Context, kind alert.Kind, sev alert.Severity, message string, details map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, alert.Entry{Kind: kind, Severity: sev, Message: message, Details: details})
}

func (a *l1Alerter) ofKind(kind alert.Kind) []alert.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []alert.Entry{}
	for _, e := range a.entries {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func l1Service(now func() time.Time) *l1Accounts {
	return &l1Accounts{
		maxItemAge: 3600,
		now:        now,
		hang:       map[string]bool{},
		fail:       map[string]bool{},
		drop:       map[string]bool{},
		unknown:    map[string]bool{},
		reject:     map[string]bool{},
		applied:    map[string]bool{},
	}
}

func l1Broker(t *testing.T, accounts []string, svc *l1Accounts, alerter alert.Alerter, now func() time.Time) (*SQLiteStore, *Broker) {
	t.Helper()
	dir := t.TempDir()
	store, err := OpenSQLite(dir + "/l1.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	br := &Broker{
		Store: store, AppID: "broker-1", ChainID: 16602, Registry: "0x1234567890123456789012345678901234567890",
		Accounts: svc, MaxItemAge: 3600, Now: now, Alerter: alerter,
	}
	ts := now().Unix()
	if err := store.UpsertListing(context.Background(), &Listing{AppID: "prov-1", URL: "https://p.example",
		Registry: br.Registry, ChainID: br.ChainID, Owner: "0xowner", Nonce: "n", ExpiresAt: ts + 7200,
		State: ListingListed, BrokerAppID: "broker-1", FirstListedAt: ts - 7200, CreatedAt: ts, UpdatedAt: ts,
		Rate: appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000}}); err != nil {
		t.Fatal(err)
	}
	for _, acc := range accounts {
		sbx := "sbx-" + acc
		if err := store.CreateOrder(context.Background(), openOrder("ord-"+acc, "prov-1", sbx, acc, "pr-"+acc, "key-"+acc)); err != nil {
			t.Fatal(err)
		}
		if err := store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: acc, PrincipalID: "pr-" + acc,
			KeyID: "key-" + acc, Serve: true, RefreshedAt: ts}); err != nil {
			t.Fatal(err)
		}
	}
	return store, br
}

func l1ReportMinute(t *testing.T, br *Broker, windowStart int64, accounts ...string) []AccountItem {
	t.Helper()
	items := []map[string]any{}
	for _, acc := range accounts {
		items = append(items, map[string]any{
			"sandbox_id": "sbx-" + acc, "order_id": "ord-" + acc, "account_id": acc,
			"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false})
	}
	raw, _ := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": items})
	code, _, _, billed, err := br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	return billed
}

func l1Pending(t *testing.T, store *SQLiteStore, account string) int {
	t.Helper()
	pending, err := store.PendingOutbox(context.Background(), 1_000_000)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range pending {
		if e.Items[0].AccountID == account {
			n++
		}
	}
	return n
}

func l1PassCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 2*time.Second)
}

func TestL1AHangingAccountCannotStarveTheOthers(t *testing.T) {
	reportCallTimeout = 30 * time.Millisecond
	t.Cleanup(func() { reportCallTimeout = 15 * time.Second })
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	svc := l1Service(clock)
	store, br := l1Broker(t, []string{"acc-1", "acc-2"}, svc, alert.Nop{}, clock)
	svc.hang["acc-1"] = true
	const minutes = 10
	acc2Events := map[string]bool{}
	acc1Fresh := map[string]bool{}
	for hour := 0; hour < 4; hour++ {
		now += 3600
		for m := 0; m < minutes; m++ {
			billed := l1ReportMinute(t, br, now-60-int64(m)*60, "acc-1", "acc-2")
			for _, it := range billed {
				if it.AccountID == "acc-2" {
					acc2Events[it.EventID] = true
				}
				if it.AccountID == "acc-1" && hour == 3 {
					acc1Fresh[it.EventID] = true
				}
			}
		}
		ctx, cancel := l1PassCtx()
		err := br.DrainOutbox(ctx, 100)
		cancel()
		if hour < 3 && err == nil {
			t.Fatal("a pass with a hanging account should report the failure")
		}
		if got := l1Pending(t, store, "acc-2"); got != 0 {
			t.Fatalf("hour %d: acc-2 backlog = %d, the healthy account lost its turn", hour, got)
		}
	}
	svc.hang["acc-1"] = false
	ctx, cancel := l1PassCtx()
	defer cancel()
	if err := br.DrainOutbox(ctx, 100); err != nil {
		t.Fatal(err)
	}
	applied := svc.appliedIDs()
	lost2 := 0
	for ev := range acc2Events {
		if !applied[ev] {
			lost2++
		}
	}
	if lost2 != 0 {
		t.Fatalf("%d of acc-2's %d items were never charged", lost2, len(acc2Events))
	}
	for ev := range acc1Fresh {
		if !applied[ev] {
			t.Fatalf("acc-1's fresh item %s was not charged after the hang ended", ev)
		}
	}
	if got := l1Pending(t, store, "acc-1"); got > minutes {
		t.Fatalf("acc-1 backlog = %d, the too-old minutes stay pending", got)
	}
}

func TestL1BTimedOutAccountsGoLastAndTheSeventhIsServed(t *testing.T) {
	reportCallTimeout = 30 * time.Millisecond
	t.Cleanup(func() { reportCallTimeout = 15 * time.Second })
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	accounts := []string{"acc-1", "acc-2", "acc-3", "acc-4", "acc-5", "acc-6", "acc-7"}
	svc := l1Service(clock)
	store, br := l1Broker(t, accounts, svc, alert.Nop{}, clock)
	for _, acc := range accounts[:6] {
		svc.hang[acc] = true
	}
	for pass := 1; pass <= 3; pass++ {
		now += 60
		l1ReportMinute(t, br, now-60, accounts...)
		svc.resetCalls()
		ctx, cancel := l1PassCtx()
		err := br.DrainOutbox(ctx, 100)
		cancel()
		if err == nil {
			t.Fatalf("pass %d: calls that time out should surface the failure", pass)
		}
		if got := l1Pending(t, store, "acc-7"); got != 0 {
			t.Fatalf("pass %d: acc-7 backlog = %d, the healthy account lost its turn", pass, got)
		}
		calls := svc.calls()
		if pass == 1 {
			if len(calls) == 0 || calls[0][0].AccountID != "acc-1" {
				t.Fatalf("pass 1 should start with the oldest account, started with %+v", calls[0][0])
			}
			continue
		}
		if calls[0][0].AccountID != "acc-7" {
			t.Fatalf("pass %d started with %s; the failed accounts come after the healthy one", pass, calls[0][0].AccountID)
		}
		acc7Calls := 0
		for _, call := range calls {
			for _, it := range call {
				if it.AccountID == "acc-7" {
					acc7Calls++
					break
				}
			}
		}
		if acc7Calls != 1 {
			t.Fatalf("pass %d: acc-7 was called %d times, want 1", pass, acc7Calls)
		}
	}
}

func TestL1CAnItemWithoutOutcomeLeavesOnlyItsWindowPending(t *testing.T) {
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	svc := l1Service(clock)
	store, br := l1Broker(t, []string{"acc-1", "acc-2"}, svc, alert.Nop{}, clock)
	first := l1ReportMinute(t, br, now-120, "acc-1", "acc-2")
	second := l1ReportMinute(t, br, now-60, "acc-1", "acc-2")
	svc.drop[first[0].EventID] = true
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := l1Pending(t, store, "acc-1"); got != 1 {
		t.Fatalf("acc-1 pending = %d, want 1: only the unanswered window waits", got)
	}
	if got := l1Pending(t, store, "acc-2"); got != 0 {
		t.Fatalf("acc-2 pending = %d, want 0", got)
	}
	ctx := context.Background()
	var charged int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM usage_windows WHERE charged=1 AND sandbox_id='sbx-acc-1' AND window_start=?`, now-60).Scan(&charged); err != nil {
		t.Fatal(err)
	}
	if charged != 1 {
		t.Fatalf("the window after the unanswered one was not charged: %d", charged)
	}
	sent := svc.callEventCount()
	if sent[first[0].EventID] != 1 {
		t.Fatalf("the unanswered item was sent %d times in pass 1, want 1", sent[first[0].EventID])
	}
	for _, it := range second {
		if it.AccountID != "acc-1" {
			continue
		}
		if n := sent[it.EventID]; n == 0 {
			t.Fatal("a window after the unanswered one was not sent in the same pass")
		}
	}
	svc.resetCalls()
	if err := br.DrainOutbox(ctx, 100); err != nil {
		t.Fatal(err)
	}
	sent = svc.callEventCount()
	if sent[first[0].EventID] != 1 {
		t.Fatalf("the unanswered item was sent %d times in pass 2, want 1 per pass", sent[first[0].EventID])
	}
	for _, it := range second {
		if it.AccountID != "acc-1" {
			continue
		}
		if n := sent[it.EventID]; n != 0 {
			t.Fatalf("an already charged window was sent again in pass 2")
		}
	}
	svc.drop[first[0].EventID] = false
	if err := br.DrainOutbox(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if got := l1Pending(t, store, "acc-1"); got != 0 {
		t.Fatalf("after the outcome returns: acc-1 pending = %d", got)
	}
}

func TestL1DAnUnknownOutcomeLeavesOnlyItsWindowPending(t *testing.T) {
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	svc := l1Service(clock)
	store, br := l1Broker(t, []string{"acc-1", "acc-2"}, svc, alert.Nop{}, clock)
	first := l1ReportMinute(t, br, now-120, "acc-1", "acc-2")
	l1ReportMinute(t, br, now-60, "acc-1", "acc-2")
	svc.unknown[first[0].EventID] = true
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := l1Pending(t, store, "acc-1"); got != 1 {
		t.Fatalf("acc-1 pending = %d, want 1: only the unknown-outcome window waits", got)
	}
	if got := l1Pending(t, store, "acc-2"); got != 0 {
		t.Fatalf("acc-2 pending = %d, want 0", got)
	}
	var charged int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM usage_windows WHERE charged=1 AND sandbox_id='sbx-acc-1' AND window_start=?`, now-60).Scan(&charged); err != nil {
		t.Fatal(err)
	}
	if charged != 1 {
		t.Fatalf("the window after the unknown outcome was not charged: %d", charged)
	}
}

func TestL1EChargesWaitingAlertAtMostOnceAnHour(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	defer zap.ReplaceGlobals(zap.New(core))()
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	svc := l1Service(clock)
	alerter := &l1Alerter{}
	store, br := l1Broker(t, []string{"acc-1", "acc-2"}, svc, alerter, clock)
	oldest := now - 2100
	l1ReportMinute(t, br, oldest, "acc-1", "acc-2")
	svc.fail["acc-1"] = true
	svc.fail["acc-2"] = true
	if err := br.DrainOutbox(context.Background(), 100); err == nil {
		t.Fatal("the drain should surface the injected failure")
	}
	logLines := logs.FilterMessage("usage minutes wait for the account service past half their lifetime").All()
	if len(logLines) != 1 {
		t.Fatalf("the waiting charges were logged %d times, want 1", len(logLines))
	}
	logLine := logLines[0].ContextMap()
	if logLine["accounts"] != int64(2) || logLine["minutes"] != int64(2) || logLine["oldest_minute"] != oldest {
		t.Fatalf("the log line = %v, want accounts=2 minutes=2 oldest_minute=%d", logLine, oldest)
	}
	const waiting = alert.Kind("account_charges_waiting")
	entries := alerter.ofKind(waiting)
	if len(entries) != 1 {
		t.Fatalf("charges-waiting alerts = %d, want 1", len(entries))
	}
	e := entries[0]
	if e.Severity != alert.SeverityCritical {
		t.Fatalf("severity = %s, want critical", e.Severity)
	}
	if e.Details["accounts"] != int64(2) || e.Details["minutes"] != int64(2) || e.Details["oldest_minute"].(int64) != oldest {
		t.Fatalf("alert details = %v, want accounts=2 minutes=2 oldest=%d", e.Details, oldest)
	}
	if err := br.DrainOutbox(context.Background(), 100); err == nil {
		t.Fatal("the drain should surface the injected failure")
	}
	if got := len(alerter.ofKind(waiting)); got != 1 {
		t.Fatalf("a second alert inside the hour: %d alerts", got)
	}
	now += 3601
	if err := br.DrainOutbox(context.Background(), 100); err == nil {
		t.Fatal("the drain should surface the injected failure")
	}
	if got := len(alerter.ofKind(waiting)); got != 2 {
		t.Fatalf("after an hour the alert should fire again: %d alerts", got)
	}
	second := alerter.ofKind(waiting)[1]
	if second.Details["oldest_minute"].(int64) != oldest {
		t.Fatalf("second alert oldest = %v, want %d", second.Details["oldest_minute"], oldest)
	}
	svc.fail["acc-1"] = false
	svc.fail["acc-2"] = false
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := l1Pending(t, store, "acc-1") + l1Pending(t, store, "acc-2"); got != 0 {
		t.Fatalf("backlog after recovery = %d", got)
	}
	now += 7200
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := len(alerter.ofKind(waiting)); got != 2 {
		t.Fatalf("an alert fired with everything sent: %d alerts", got)
	}
}

func TestL1FChargesWaitingKindConstant(t *testing.T) {
	if KindAccountChargesWaiting != alert.Kind("account_charges_waiting") {
		t.Fatalf("kind constant = %s, want account_charges_waiting", KindAccountChargesWaiting)
	}
}
