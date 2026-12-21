package acctbroker_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	acctbroker "github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

type errAccountDown struct{}

func (errAccountDown) Error() string { return "account down" }

type recordingAccount struct {
	mu              sync.Mutex
	applied         []acctbroker.UsageItemReport
	failAccountOnce map[string]bool
	failed          map[string]bool
}

func (c *recordingAccount) ReportUsage(ctx context.Context, items []acctbroker.UsageItemReport) ([]acctbroker.ItemOutcome, []acctbroker.Verdict, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(items) == 0 {
		return nil, nil, nil
	}
	account := items[0].AccountID
	if c.failAccountOnce[account] && !c.failed[account] {
		c.failed[account] = true
		return nil, nil, errAccountDown{}
	}
	c.applied = append(c.applied, items...)
	outcomes := make([]acctbroker.ItemOutcome, 0, len(items))
	for _, it := range items {
		outcomes = append(outcomes, acctbroker.ItemOutcome{EventID: it.EventID, Outcome: "applied"})
	}
	return outcomes, nil, nil
}

func (c *recordingAccount) appliedFor(resource string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, it := range c.applied {
		if it.Resource == resource {
			n++
		}
	}
	return n
}

func (c *recordingAccount) windowOrder(resource string) []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []int64
	for _, it := range c.applied {
		if it.Resource == resource {
			out = append(out, it.WindowStart)
		}
	}
	return out
}

func (c *recordingAccount) LookupKey(ctx context.Context, address string) (acctbroker.Key, error) {
	return acctbroker.Key{}, errAccountDown{}
}

func (c *recordingAccount) Verdict(ctx context.Context, accountID, principalID, keyID string) (acctbroker.Verdict, error) {
	return acctbroker.Verdict{}, nil
}

func (c *recordingAccount) Feed(ctx context.Context, cursor string) ([]acctbroker.AccountEvent, string, error) {
	return nil, "", nil
}

func (c *recordingAccount) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

type outboxScaleFixture struct {
	store *acctbroker.SQLiteStore
	br    *acctbroker.Broker
	rec   *recordingAccount
}

func newOutboxScaleFixture(t *testing.T, sandboxes, accounts int) *outboxScaleFixture {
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
	rec := &recordingAccount{failAccountOnce: map[string]bool{}, failed: map[string]bool{}}
	br := &acctbroker.Broker{
		Store: store, AppID: "broker-1", ChainID: 16602, Registry: "0x1234567890123456789012345678901234567890",
		Accounts: rec,
		Now:      func() time.Time { return time.Unix(1800000000, 0) },
	}
	now := br.Now().Unix()
	if err := store.UpsertListing(context.Background(), &acctbroker.Listing{AppID: "prov-1", URL: "https://p.example",
		Registry: br.Registry, ChainID: br.ChainID, Owner: "0xowner", Nonce: "n", ExpiresAt: now + 3600,
		State: acctbroker.ListingListed, BrokerAppID: "broker-1", FirstListedAt: now - 7200, CreatedAt: now, UpdatedAt: now,
		Rate: appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 1000, DiskGBKMinMicros: 1000}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < sandboxes; i++ {
		account := "acc-1"
		if accounts > 1 && i%2 == 1 {
			account = "acc-2"
		}
		sbx := fmt.Sprintf("sbx-x-%c%c%c", 'a'+i/676, 'a'+(i/26)%26, 'a'+i%26)
		o := &acctbroker.Order{ID: "ord-" + sbx, ProviderAppID: "prov-1", SandboxID: sbx,
			AccountID: account, PrincipalID: "pr-1", KeyID: "key-1",
			CPU: 2, MemGB: 4, DiskGB: 10,
			Rate:  appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 1000, DiskGBKMinMicros: 1000},
			State: acctbroker.OrderOpen, CreatedAt: 1, UpdatedAt: 1, OpenedAt: 1}
		if err := store.CreateOrder(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	return &outboxScaleFixture{store: store, br: br, rec: rec}
}

func (f *outboxScaleFixture) reportWindow(t *testing.T, windowStart int64, sandboxes int, accounts int) []acctbroker.AccountItem {
	t.Helper()
	items := make([]map[string]any, 0, sandboxes)
	for i := 0; i < sandboxes; i++ {
		account := "acc-1"
		if accounts > 1 && i%2 == 1 {
			account = "acc-2"
		}
		sbx := fmt.Sprintf("sbx-x-%c%c%c", 'a'+i/676, 'a'+(i/26)%26, 'a'+i%26)
		items = append(items, map[string]any{
			"sandbox_id": sbx, "order_id": "ord-" + sbx, "account_id": account, "cpu": 2, "mem_gb": 4, "disk_gb": 10,
			"run_secs": 60, "present": true, "closed": false,
		})
	}
	raw, _ := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": items})
	code, _, _, billed, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	return billed
}

func TestOutboxScaleDrainsToZeroEachMinute(t *testing.T) {
	f := newOutboxScaleFixture(t, 500, 2)
	totalBilled := 0
	for w := 0; w < 10; w++ {
		windowStart := int64(1800000000/60*60 - 60*(w+1))
		totalBilled += len(f.reportWindow(t, windowStart, 500, 2))
		if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatalf("drain %d: %v", w, err)
		}
		pending, err := f.store.PendingOutbox(context.Background(), 1_000_000)
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 0 {
			t.Fatalf("minute %d: backlog %d entries", w, len(pending))
		}
	}
	f.rec.mu.Lock()
	applied := len(f.rec.applied)
	f.rec.mu.Unlock()
	if applied != totalBilled {
		t.Fatalf("applied %d, billed %d", applied, totalBilled)
	}
}

func TestOutboxFailureKeepsPerAccountOrder(t *testing.T) {
	f := newOutboxScaleFixture(t, 2, 2)
	f.rec.failAccountOnce["acc-1"] = false
	f.rec.failAccountOnce["acc-2"] = true
	w1 := int64(1800000000/60*60 - 120)
	w2 := int64(1800000000/60*60 - 60)
	f.reportWindow(t, w1, 2, 2)
	f.reportWindow(t, w2, 2, 2)
	pending, _ := f.store.PendingOutbox(context.Background(), 100)
	if len(pending) != 4 {
		t.Fatalf("pending = %d", len(pending))
	}
	if err := f.br.DrainOutbox(context.Background(), 100); err == nil {
		t.Fatal("drain with a failing account should error")
	}
	pending, _ = f.store.PendingOutbox(context.Background(), 100)
	if len(pending) != 2 {
		t.Fatalf("entries for the failing account left the outbox: %d", len(pending))
	}
	for _, e := range pending {
		if e.Items[0].AccountID != "acc-2" {
			t.Fatalf("entry of another account kept: %+v", e)
		}
	}
	f.rec.mu.Lock()
	f.rec.failAccountOnce = map[string]bool{}
	f.rec.mu.Unlock()
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	pending, _ = f.store.PendingOutbox(context.Background(), 100)
	if len(pending) != 0 {
		t.Fatalf("backlog after recovery: %d", len(pending))
	}
	f.rec.mu.Lock()
	applied := len(f.rec.applied)
	acc1Order := append([]int64{}, f.rec.windowOrder("sbx-x-aaa")...)
	f.rec.mu.Unlock()
	if applied != 12 {
		t.Fatalf("applied = %d, want 12", applied)
	}
	if len(acc1Order) != 6 {
		t.Fatalf("acc-1 windows applied = %d (%v), want 6", len(acc1Order), acc1Order)
	}
	for i := 1; i < len(acc1Order); i++ {
		if acc1Order[i] <= acc1Order[i-1] {
			t.Fatalf("acc-1 entries left the outbox out of order: %v", acc1Order)
		}
	}
}

func TestUsageWindowWithNothingToBillCreatesNoOutboxEntry(t *testing.T) {
	f := newOutboxScaleFixture(t, 1, 1)
	windowStart := int64(1800000000/60*60 - 60)
	raw, _ := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": []map[string]any{
		{"sandbox_id": "sbx-x-aaa", "order_id": "ord-sbx-x-aaa", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
			"run_secs": 0, "present": false, "closed": false},
	}})
	code, _, _, billed, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	if len(billed) != 0 {
		t.Fatalf("billed = %+v", billed)
	}
	pending, err := f.store.PendingOutbox(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("empty outbox entry created: %+v", pending)
	}
}
