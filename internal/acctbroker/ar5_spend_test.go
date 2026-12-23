package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func ar5SpendRows(t *testing.T, s *SQLiteStore) map[string]map[string]int64 {
	t.Helper()
	rows, err := s.query(context.Background(), `SELECT account_id, day, micros FROM account_spend`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]map[string]int64{}
	for rows.Next() {
		var account, day string
		var micros int64
		if err := rows.Scan(&account, &day, &micros); err != nil {
			t.Fatal(err)
		}
		if out[account] == nil {
			out[account] = map[string]int64{}
		}
		out[account][day] = micros
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func ar5Total(s map[string]map[string]int64) int64 {
	total := int64(0)
	for _, days := range s {
		for _, m := range days {
			total += m
		}
	}
	return total
}

func ar5Day(unix int64) string {
	return time.Unix(unix, 0).UTC().Format("2006-01-02")
}

func TestAR5ReportTwiceCountsOnce(t *testing.T) {
	f := newUsageFixture(t)
	_, items, code, _ := f.report(t, nil)
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	after := ar5Total(ar5SpendRows(t, f.store))
	if after == 0 {
		t.Fatalf("nothing was spent: %+v", items)
	}
	_, _, code2, _ := f.report(t, nil)
	if code2 != 200 {
		t.Fatalf("repeat report: %d", code2)
	}
	if again := ar5Total(ar5SpendRows(t, f.store)); again != after {
		t.Fatalf("a report twice counted twice: %d then %d", after, again)
	}
}

type ar5Accounts struct {
	*stubAccount
	mu          sync.Mutex
	decided     map[string]string
	expected    int64
	rng         *rand.Rand
	rejectFirst bool
}

func (a *ar5Accounts) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	outcomes := make([]ItemOutcome, 0, len(items))
	for n, it := range items {
		kind, ok := a.decided[it.EventID]
		if !ok {
			kind = "applied"
			if (a.rejectFirst && n == 0) || (a.rng != nil && a.rng.Intn(5) == 0) {
				kind = "rejected"
			}
			a.decided[it.EventID] = kind
		}
		if kind == "applied" {
			a.expected += it.AmountMicros
		}
		outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: kind})
	}
	return outcomes, nil, nil
}

func TestAR5RefusedItemIsTakenOutAgain(t *testing.T) {
	f := newUsageFixture(t)
	acc := &ar5Accounts{stubAccount: &stubAccount{}, decided: map[string]string{}, rejectFirst: true}
	f.br.Accounts = acc
	_, _, code, _ := f.report(t, nil)
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	before := ar5Total(ar5SpendRows(t, f.store))
	if before == 0 {
		t.Fatal("nothing was spent")
	}
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	after := ar5Total(ar5SpendRows(t, f.store))
	if after != acc.expectedLocked() {
		t.Fatalf("spend %d, settled %d", after, acc.expectedLocked())
	}
	if after >= before {
		t.Fatalf("the refused item was not taken out: %d then %d", before, after)
	}
}

func (a *ar5Accounts) expectedLocked() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.expected
}

func TestAR5MidnightSplitsTheDay(t *testing.T) {
	f := newUsageFixture(t)
	base := time.Unix(1800000000, 0).UTC()
	midnight := time.Date(base.Year(), base.Month(), base.Day(), 0, 0, 0, 0, time.UTC).Add(24 * time.Hour)
	f.br.Now = func() time.Time { return midnight.Add(2 * time.Minute) }
	for _, start := range []int64{midnight.Unix() - 60, midnight.Unix()} {
		body := map[string]any{"window_start": start, "window_end": start + 60,
			"items": []map[string]any{{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1",
				"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false}}}
		raw, _ := json.Marshal(body)
		code, _, _, _, _ := f.br.HandleUsage(context.Background(), "prov-1", raw)
		if code != 200 {
			t.Fatalf("report at %d: %d", start, code)
		}
	}
	rows := ar5SpendRows(t, f.store)["acc-1"]
	if len(rows) != 2 {
		t.Fatalf("days = %v", rows)
	}
	for day := range rows {
		if day != ar5Day(midnight.Unix()-60) && day != ar5Day(midnight.Unix()) {
			t.Fatalf("unexpected day %q", day)
		}
	}
}

func TestAR5OldDatabaseBackfillsOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")
	store, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DROP TABLE account_spend`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	thisMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	lastMonth := thisMonth.AddDate(0, -1, 0)
	twoMonths := thisMonth.AddDate(0, -2, 0)
	day := func(at time.Time, offset int) string {
		return at.AddDate(0, 0, offset).Format("2006-01-02")
	}
	for _, row := range []struct {
		day     string
		account string
		micros  int64
	}{
		{day(thisMonth, 2), "acc-old", 1000},
		{day(lastMonth, 3), "acc-old", 2000},
		{day(twoMonths, 4), "acc-old", 999999},
	} {
		if _, err := store.db.Exec(`INSERT INTO usage_days (provider_app_id,account_id,day,minutes,account_micros,provider_micros) VALUES ('prov-old',?,?,1,?,?)`,
			row.account, row.day, row.micros, row.micros); err != nil {
			t.Fatal(err)
		}
	}
	items := []AccountItem{{EventID: "ev-1", AccountID: "acc-old", AmountMicros: 700}, {EventID: "ev-2", AccountID: "acc-old", AmountMicros: 300}}
	itemsJSON, _ := json.Marshal(items)
	windowAt := thisMonth.Add(72 * time.Hour)
	if _, err := store.db.Exec(`INSERT INTO usage_windows (provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at) VALUES ('prov-old','sbx-old',?, '{}','{}',?,1)`,
		windowAt.Unix(), itemsJSON); err != nil {
		t.Fatal(err)
	}
	store.Close()

	store2, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store2.Close() })
	if err := store2.Migrate(); err != nil {
		t.Fatal(err)
	}
	first := ar5Total(ar5SpendRows(t, store2))
	if first != 1000+2000+1000 {
		t.Fatalf("backfill = %d, want 4000", first)
	}
	rows := ar5SpendRows(t, store2)["acc-old"]
	if rows[day(thisMonth, 2)] != 1000 || rows[day(lastMonth, 3)] != 2000 || rows[ar5Day(windowAt.Unix())] != 1000 {
		t.Fatalf("rows = %v", rows)
	}
	if err := store2.Migrate(); err != nil {
		t.Fatal(err)
	}
	if again := ar5Total(ar5SpendRows(t, store2)); again != first {
		t.Fatalf("the backfill ran twice: %d then %d", first, again)
	}
}

func TestAR5CleanDropsSpendOlderThan62Days(t *testing.T) {
	f := newUsageFixture(t)
	now := f.br.Now()
	old := now.Add(-63 * 24 * time.Hour)
	if _, err := f.store.db.Exec(`INSERT INTO account_spend (account_id,day,micros) VALUES ('acc-1',?,500),('acc-1',?,700)`,
		ar5Day(old.Unix()), ar5Day(now.Unix())); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CleanOldRows(context.Background(), 30, now.Unix()); err != nil {
		t.Fatal(err)
	}
	rows := ar5SpendRows(t, f.store)["acc-1"]
	if _, kept := rows[ar5Day(old.Unix())]; kept {
		t.Fatalf("a day older than 62 days stayed: %v", rows)
	}
	if rows[ar5Day(now.Unix())] == 0 {
		t.Fatalf("today's spend was dropped: %v", rows)
	}
}

func TestAR5SumEqualsTheChargeAfterRandomReports(t *testing.T) {
	f := newUsageFixture(t)
	acc := &ar5Accounts{stubAccount: &stubAccount{}, decided: map[string]string{}, rng: rand.New(rand.NewSource(7))}
	f.br.Accounts = acc
	f.br.MaxItemAge = 30 * 86400
	clock := time.Unix(1800000000, 0)
	f.br.Now = func() time.Time { return clock }
	rng := rand.New(rand.NewSource(11))
	for i := 0; i < 500; i++ {
		windowStart := clock.Unix() - 60
		items := []map[string]any{}
		pick := rng.Perm(2)
		for j := 0; j < 1+rng.Intn(2); j++ {
			which := pick[j]
			items = append(items, map[string]any{"sandbox_id": fmt.Sprintf("sbx-%d", which+1),
				"order_id": fmt.Sprintf("ord-%d", which+1), "account_id": fmt.Sprintf("acc-%d", which+1),
				"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 30 + rng.Intn(31), "present": true, "closed": false})
		}
		body, _ := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": items})
		code, _, _, _, _ := f.br.HandleUsage(context.Background(), "prov-1", body)
		if code != 200 {
			t.Fatalf("report %d: %d %s", i, code, body)
		}
		clock = clock.Add(time.Minute)
		if i%50 == 49 {
			if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	if got, want := ar5Total(ar5SpendRows(t, f.store)), acc.expectedLocked(); got != want {
		t.Fatalf("spent %d, charged %d", got, want)
	}
}

func TestAR5ReportOfAThousandItemsStaysWithinItsLimit(t *testing.T) {
	store, br, _, _, _, _ := newPerfFixture(t, false)
	br.MaxItemAge = 30 * 86400
	windowStart := time.Now().Unix()/60*60 - 60
	for i := 0; i < 1000; i++ {
		id := fmt.Sprintf("ord-prov-a-%04d", i)
		o := &Order{ID: id, ProviderAppID: "prov-a", SandboxID: fmt.Sprintf("sbx-prov-a-%04d", i),
			AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", CPU: 2, MemGB: 4, DiskGB: 10,
			Rate:  appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
			State: OrderOpen, CreatedAt: windowStart - 180, UpdatedAt: windowStart - 180, OpenedAt: windowStart - 180}
		if err := store.CreateOrder(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	items := []map[string]any{}
	for i := 0; i < 1000; i++ {
		items = append(items, map[string]any{
			"sandbox_id": fmt.Sprintf("sbx-prov-a-%04d", i), "order_id": fmt.Sprintf("ord-prov-a-%04d", i),
			"account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
			"run_secs": 45, "present": true, "closed": false})
	}
	report := map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": items}
	raw, _ := json.Marshal(report)
	store.QueryCountReset()
	start := time.Now()
	code, _, answers, billed, err := br.HandleUsage(context.Background(), "prov-a", raw)
	elapsed := time.Since(start)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	if len(answers) != 1000 || len(billed) != 3000 {
		t.Fatalf("answers = %d billed = %d", len(answers), len(billed))
	}
	if queries := store.QueryCount(); queries > 4 {
		t.Fatalf("report used %d queries, budget 4", queries)
	}
	if elapsed > 2*time.Second*raceSlowdown {
		t.Fatalf("report took %s, budget 2s", elapsed)
	}
	t.Logf("report: %d queries, %s, items billed: %d", store.QueryCount(), elapsed, len(billed))
}
