package acctbroker

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

type historyStore struct {
	*SQLiteStore
	orderIDs, sandboxIDs []string
	next                 int64
	opened               int
}

func newHistoryStore(t *testing.T, minutes, others int) *historyStore {
	t.Helper()
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	const began = 1_700_000_000
	h := &historyStore{SQLiteStore: store, next: began + int64(minutes+1)*60}
	for i := 0; i < 40; i++ {
		o := &Order{ID: fmt.Sprintf("order-%d", i), SandboxID: fmt.Sprintf("sbx-%d", i), ProviderAppID: "prov-1",
			AccountID: fmt.Sprintf("acc-%d", i%4), PrincipalID: "pr", KeyID: "key", CPU: 2, MemGB: 4, DiskGB: 10,
			Rate:  appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
			State: OrderOpen, CreatedAt: 1, UpdatedAt: 1, OpenedAt: 1}
		if err := store.CreateOrder(context.Background(), o); err != nil {
			t.Fatal(err)
		}
		h.orderIDs, h.sandboxIDs = append(h.orderIDs, o.ID), append(h.sandboxIDs, o.SandboxID)
	}
	for _, fill := range []struct {
		stmt string
		n    int
	}{
		{`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
			INSERT INTO usage_windows (provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at,run_secs)
			SELECT o.provider_app_id, o.sandbox_id, 1700000000+n.i*60, '{}', '{}', '[]', 1, 60 FROM n, orders o`, minutes},
		{`INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,items_json,created_at,sent_at)
			SELECT w.provider_app_id, w.sandbox_id, w.window_start, o.account_id, '[]', w.window_start, w.window_start+60
			FROM usage_windows w JOIN orders o ON o.sandbox_id=w.sandbox_id WHERE ?>0`, minutes},
		{`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
			INSERT INTO orders (id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at)
			SELECT 'old-'||i, 'prov-1', 'old-'||i, 'acc-'||(i%4), 'pr', 'key', 2, 4, 10, 1, 1, 1, 'closed', 1, 1 FROM n`, others},
		{`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
			INSERT INTO usage_windows (provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at,run_secs,item_closed)
			SELECT 'prov-1', 'old-'||i, 1600000000+i*60, '{}', '{}', '[]', 1, 60, 1 FROM n`, others},
		{`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
			INSERT INTO triple_verdicts (account_id,principal_id,key_id,serve,refreshed_at) SELECT 'user-'||i, 'pr', 'key-'||i, 1, 1 FROM n`, others},
		{`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
			INSERT INTO key_states (key_id,usable,refreshed_at) SELECT 'key-'||i, 0, 1 FROM n`, others / 4},
		{`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
			INSERT INTO provider_deletes (order_id,provider_app_id,sandbox_id,payload,created_at,next_try_at,done) SELECT 'old-'||i, 'prov-1', 'old-'||i, '{}', 1, 1, 1 FROM n`, others},
	} {
		if _, err := store.db.Exec(fill.stmt, fill.n); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func fastestOf(t *testing.T, runs int, op func() error) time.Duration {
	t.Helper()
	best := time.Hour
	for i := 0; i < runs; i++ {
		began := time.Now()
		if err := op(); err != nil {
			t.Fatal(err)
		}
		best = min(best, time.Since(began))
	}
	return best
}

func TestAMinuteCostsTheSameHoweverLongTheHistory(t *testing.T) {
	young, old := newHistoryStore(t, 1, 1), newHistoryStore(t, 1000, 20_000)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		op   func(h *historyStore) error
	}{
		{"read what a report needs", func(h *historyStore) error {
			_, err := h.UsageSnapshot(ctx, "prov-1", h.next, h.orderIDs, h.sandboxIDs)
			return err
		}},
		{"store a report answered with stops", func(h *historyStore) error {
			rows := make([]windowRow, len(h.sandboxIDs))
			for i, id := range h.sandboxIDs {
				rows[i] = windowRow{SandboxID: id, WindowStart: h.next, ItemJSON: []byte(`{}`), AnswerJSON: []byte(`{}`),
					AccountItems: []byte(`[]`), StopOrderID: h.orderIDs[i], AnsweredStop: true, RunSecs: 60}
			}
			h.next += 60
			_, err := h.InsertUsageWindowsBatch(ctx, "prov-1", rows)
			return err
		}},
		{"find the accounts with charges to send", func(h *historyStore) error {
			_, err := h.PendingOutboxAccounts(ctx, h.next-3600, h.next)
			return err
		}},
		{"count the charges that wait", func(h *historyStore) error {
			_, err := h.PendingOutboxWaiting(ctx)
			return err
		}},
		{"find an account's charges to send", func(h *historyStore) error {
			_, err := h.PendingOutboxForAccount(ctx, "acc-1", OutboxPlace{}, math.MaxInt64, h.next, 201)
			return err
		}},
		{"find each sandbox's newest minute", func(h *historyStore) error {
			_, err := h.NewestOrderWindowsByAccount(ctx, "acc-1")
			return err
		}},
		{"list whose verdict to renew", func(h *historyStore) error {
			_, err := h.OpenOrderPayers(ctx, 2)
			return err
		}},
		{"look for a provider's open orders", func(h *historyStore) error {
			_, err := h.ProviderHasOpenOrders(ctx, "prov-2")
			return err
		}},
		{"look for creates left unanswered", func(h *historyStore) error {
			_, err := h.StuckPlacingOrders(ctx, 2, 2, 100)
			return err
		}},
		{"a cleanup pass with nothing to delete", func(h *historyStore) error {
			_, err := h.CleanOldRows(ctx, 30, h.next)
			return err
		}},
		{"open an order", func(h *historyStore) error {
			h.opened++
			id := fmt.Sprintf("new-%d", h.opened)
			o := &Order{ID: id, ProviderAppID: "prov-1", AccountID: "acc-1", PrincipalID: "pr", KeyID: "key", CPU: 2, MemGB: 4, DiskGB: 10,
				Rate: appauth.Rate{CPUKSecMicros: 1, MemGBKSecMicros: 1, DiskGBKMinMicros: 1}, State: OrderPlacing, CreatedAt: 1, UpdatedAt: 1}
			if err := h.CreateOrder(ctx, o); err != nil {
				return err
			}
			return h.SetOrderOpen(ctx, id, id, o.CPU, o.MemGB, o.DiskGB, o.Rate, o.CreatedAt)
		}},
		{"find an order by its sandbox", func(h *historyStore) error {
			_, err := h.FindOrderBySandbox(ctx, "prov-1", "sbx-1")
			return err
		}},
		{"look who else holds a sandbox", func(h *historyStore) error {
			_, err := h.OpenOrderHoldingSandbox(ctx, "prov-1", "sbx-1", "order-1")
			return err
		}},
		{"list deletes that are due", func(h *historyStore) error {
			_, err := h.DueProviderDeletes(ctx, 2)
			return err
		}},
		{"list creates under way", func(h *historyStore) error {
			_, err := h.ListPlacingForwards(ctx)
			return err
		}},
	} {
		short := fastestOf(t, 10, func() error { return tc.op(young) })
		long := fastestOf(t, 10, func() error { return tc.op(old) })
		t.Logf("%-40s %10s young %10s old", tc.name, short.Round(time.Microsecond), long.Round(time.Microsecond))
		if long > 10*short+500*time.Microsecond {
			t.Errorf("%s: %s with a minute of history, %s with 1000 minutes and 20000 other users and closed orders", tc.name, short, long)
		}
	}
}
