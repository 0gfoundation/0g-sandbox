package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"database/sql"
	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"path/filepath"
	"sync/atomic"
)

func g1StoreHasTable(t *testing.T, s *SQLiteStore, name string) bool {
	t.Helper()
	var found string
	err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&found)
	return err == nil
}

type feedAccount struct {
	*stubAccount
	mu         sync.Mutex
	feedMu     sync.Mutex
	events     []AccountEvent
	verdictErr atomic.Int64
}

func g1Columns(t *testing.T, s *SQLiteStore, table string) map[string]bool {
	t.Helper()
	rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		t.Fatalf("pragma %s: %v", table, err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt any
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		out[name] = true
	}
	return out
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
	br := &Broker{Store: store,
		AppID:      "broker-1",
		Accounts:   acct,
		MaxItemAge: 3600,
		Now:        func() time.Time { return time.Unix(1800000000, 0) }}
	now := br.Now().Unix()
	l := &Listing{AppID: "prov-1",
		URL:           "https://p.example",
		Owner:         "0xowner",
		State:         ListingListed,
		BrokerAppID:   "broker-1",
		FirstListedAt: now - 7200,
		CreatedAt:     now,
		UpdatedAt:     now,
		Rate:          appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 1000, DiskGBKMinMicros: 1000}}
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

func g1IndexSQL(t *testing.T, s *SQLiteStore, index string) string {
	t.Helper()
	var sql string
	err := s.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='index' AND name=?`, index).Scan(&sql)
	if err != nil {
		return ""
	}
	return sql
}

func g1InsertOrders(t *testing.T, s *SQLiteStore, n int, orderer string) {
	t.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO orders (id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,ordered_by,ordered_by_app,for_key)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, err := stmt.Exec(fmt.Sprintf("ord-f-%06d", i), "prov-1", fmt.Sprintf("sbx-f-%06d", i),
			"acc-1", "pr-1", "key-1", 1, 1, 1, 1, 1, 1, "open", 1, 1, orderer, "app-1", "key-1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func k1Order(keyID, accountID string) *Order {
	id := "ord-" + keyID
	return &Order{ID: id, ProviderAppID: "prov-1", SandboxID: "sbx-" + keyID, AccountID: accountID,
		PrincipalID: "pr-1", KeyID: keyID, CPU: 2, MemGB: 4, DiskGB: 10,
		Rate:  appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 1000, DiskGBKMinMicros: 1000},
		State: OrderOpen, CreatedAt: 1, UpdatedAt: 1, OpenedAt: 1}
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

func TestD10DuplicateIDsAcrossProvidersMigrateClean(t *testing.T) {
	f := newUserFixture(t)
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-dup-1", "prov-1", "sbx-dup", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-dup-2", "prov-2", "sbx-dup", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE orders SET state='closed', closed_at=1 WHERE id='ord-dup-2'`); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Migrate(); err != nil {
		t.Fatalf("migrate on a database with duplicate sandbox ids: %v", err)
	}
}

func TestOldDatabaseBecomesPendingOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	oldSchema := `CREATE TABLE listings (
		app_id TEXT PRIMARY KEY,
		url TEXT NOT NULL,
		registry TEXT NOT NULL,
		payout TEXT NOT NULL DEFAULT '',
		chain_id INTEGER NOT NULL,
		owner TEXT NOT NULL,
		nonce TEXT NOT NULL,
		expires_at INTEGER NOT NULL,
		state TEXT NOT NULL,
		cpu_ksec_micros INTEGER NOT NULL DEFAULT 0,
		mem_gb_ksec_micros INTEGER NOT NULL DEFAULT 0,
		disk_gb_kmin_micros INTEGER NOT NULL DEFAULT 0,
		sealed_only INTEGER NOT NULL DEFAULT 0,
		broker_app_id TEXT NOT NULL DEFAULT '',
		first_listed_at INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		refresh_note TEXT NOT NULL DEFAULT ''
	)`
	if _, err := db.Exec(oldSchema); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ appID, state string }{
		{"old-listed", "listed"}, {"old-suspended", "suspended"}, {"old-removed", "removed"},
	} {
		if _, err := db.Exec(`INSERT INTO listings
			(app_id,url,registry,chain_id,owner,nonce,expires_at,state,created_at,updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?)`,
			row.appID, "https://x.example", "reg", 1, "0xowner", "n-"+row.appID, 9, row.state, 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := ordersSchema(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO orders
		(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,state,created_at,updated_at)
		VALUES ('ord-1','old-listed','sbx-1','acc-1','pr-1','k-1','open',1,1)`); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 2; pass++ {
		s, err := OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(); err != nil {
			t.Fatal(err)
		}
		var suspended [3]string
		var states [3]string
		rows, err := s.query(context.Background(), `SELECT app_id,state FROM listings ORDER BY app_id`)
		if err != nil {
			t.Fatal(err)
		}
		i := 0
		for rows.Next() {
			if err := rows.Scan(&suspended[i], &states[i]); err != nil {
				t.Fatal(err)
			}
			i++
		}
		rows.Close()
		if i != 3 {
			t.Fatalf("pass %d: %d rows, want 3 (the removed one stays)", pass, i)
		}
		wantApps := [3]string{"old-listed", "old-removed", "old-suspended"}
		wantStates := [3]string{string(ListingPending), string(ListingPending), string(ListingPending)}
		for j := range wantApps {
			if suspended[j] != wantApps[j] || states[j] != wantStates[j] {
				t.Fatalf("pass %d row %d = (%s,%s), want (%s,%s)",
					pass, j, suspended[j], states[j], wantApps[j], wantStates[j])
			}
		}
		l, err := s.GetListing(context.Background(), "old-listed")
		if err != nil {
			t.Fatal(err)
		}
		if l.Admission != AdmissionPending {
			t.Fatalf("pass %d: admission %s, want pending", pass, l.Admission)
		}
		if l.Suspended {
			t.Fatal("an old row must not be suspended")
		}
		open, err := s.ProviderHasOpenOrders(context.Background(), "old-listed")
		if err != nil || !open {
			t.Fatalf("the open order was lost in pass %d: open=%v err=%v", pass, open, err)
		}
		s.Close()
	}
}

func TestG1OldDatabaseMigratesAndOrdersWereOrderedByNobody(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "old.db")
	old, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.db.Exec(`CREATE TABLE orders (
		id TEXT PRIMARY KEY,
		provider_app_id TEXT NOT NULL,
		sandbox_id TEXT NOT NULL DEFAULT '',
		account_id TEXT NOT NULL,
		principal_id TEXT NOT NULL,
		key_id TEXT NOT NULL DEFAULT '',
		cpu INTEGER NOT NULL DEFAULT 0,
		mem_gb INTEGER NOT NULL DEFAULT 0,
		disk_gb INTEGER NOT NULL DEFAULT 0,
		cpu_ksec_micros INTEGER NOT NULL DEFAULT 0,
		mem_gb_ksec_micros INTEGER NOT NULL DEFAULT 0,
		disk_gb_kmin_micros INTEGER NOT NULL DEFAULT 0,
		state TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		opened_at INTEGER NOT NULL DEFAULT 0,
		closed_at INTEGER NOT NULL DEFAULT 0,
		stop_count INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := old.db.Exec(`INSERT INTO orders (id,provider_app_id,sandbox_id,account_id,principal_id,key_id,state,created_at,updated_at)
		VALUES ('g1-old','prov-1','sbx-old','acc-1','pr-1','key-1','open',1799990000,1799990000)`); err != nil {
		t.Fatal(err)
	}
	if g1StoreHasTable(t, old, "grants") {
		t.Fatal("grants existed before the migration ran")
	}
	var probe string
	if err := old.db.QueryRow(`SELECT ordered_by FROM orders LIMIT 1`).Scan(&probe); err == nil || !strings.Contains(err.Error(), "no such column") {
		t.Fatalf("ordered_by existed before the migration ran: %v", err)
	}
	if err := old.Migrate(); err != nil {
		t.Fatalf("a database of the version before does not migrate: %v", err)
	}
	var orderedBy, orderedByApp, forKey string
	if err := old.db.QueryRow(`SELECT ordered_by, ordered_by_app, for_key FROM orders WHERE id='g1-old'`).Scan(&orderedBy, &orderedByApp, &forKey); err != nil {
		t.Fatalf("reading an old order after the migration: %v", err)
	}
	if orderedBy != "" || orderedByApp != "" || forKey != "" {
		t.Fatalf("an old order was ordered by %q %q for %q", orderedBy, orderedByApp, forKey)
	}
	if err := old.Migrate(); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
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

func (a *feedAccount) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, entries)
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
	if got := f.acct.stubAccount.verdictCalls.Load(); got != 1 {
		t.Fatalf("the second poll re-delivered the failed payer: verdict calls = %d, want 1", got)
	}
	f.acct.verdictErr.Store(0)
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatalf("the pass: %v", err)
	}
	if got := f.acct.stubAccount.verdictCalls.Load(); got < 2 {
		t.Fatalf("the pass did not read the payer that failed in the feed: verdict calls = %d", got)
	}
	if a := f.report(t, 1800000000-60, "key-1"); a["sbx-key-1"].Verdict != "stop" {
		t.Fatalf("the retry did not apply the verdict: %+v", a["sbx-key-1"])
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
	third := &Broker{Store: f.store,
		Accounts: f.br.Accounts,
		Now:      f.br.Now,
		AppID:    "broker-1"}
	if err := third.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := client.feedCursors.Load(); got != 2 {
		t.Fatalf("a restart replayed the feed: cursor calls=%d", got)
	}
}

func TestR5AppliedFeedEventsAreNotAppliedAgainNextPoll(t *testing.T) {
	f, client := r5FeedFixture(t,
		AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"},
		AccountEvent{KeyID: "key-fail", Type: "key"},
	)
	now := f.br.Now().Unix()
	seedOrderTriple(t, f, "ord-kf", "prov-1", "sbx-kf", "acc-3", "pr-3", "key-fail", OrderOpen, now)
	if _, err := f.store.db.Exec(`UPDATE orders SET key_address='0xwallet-kf' WHERE id='ord-kf'`); err != nil {
		t.Fatal(err)
	}
	client.keys["0xwallet-kf"] = Key{AccountID: "acc-3", PrincipalID: "pr-3", KeyID: "key-fail", Products: []string{"sandbox"}}
	if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: "key-fail"}); err != nil {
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
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	var usable int64
	if err := f.store.db.QueryRow(`SELECT usable FROM key_states WHERE key_id='key-fail'`).Scan(&usable); err != nil {
		t.Fatal(err)
	}
	if usable != 1 {
		t.Fatalf("the failing event was not retried: key-fail marked usable=%d, want 1", usable)
	}
}

func TestG1OrdererIndexOnOrderedByAndSandbox(t *testing.T) {
	s := openTestStore(t)
	sql := g1IndexSQL(t, s, "orders_by_orderer")
	if sql == "" {
		t.Fatal("no orders_by_orderer index")
	}
	if !strings.Contains(sql, "ordered_by") || !strings.Contains(sql, "sandbox_id") || !strings.Contains(sql, "ordered_by != ''") {
		t.Fatalf("index does not cover (ordered_by, sandbox_id) partially: %s", sql)
	}
}

func TestG1FindOrderByOrdererFastOnTwentyThousandOpenOrders(t *testing.T) {
	s := openTestStore(t)
	g1InsertOrders(t, s, 20000, "app-signer-1")
	if _, err := s.db.Exec(`INSERT INTO orders (id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,ordered_by,ordered_by_app,for_key)
		VALUES ('ord-hit','prov-1','sbx-hit','acc-1','pr-1','key-1',1,1,1,1,1,1,'open',1,1,'app-signer-1','app-1','key-1')`); err != nil {
		t.Fatal(err)
	}
	var plan string
	if err := s.db.QueryRow(`EXPLAIN QUERY PLAN SELECT id FROM orders INDEXED BY orders_by_orderer WHERE ordered_by != '' AND ordered_by=? AND sandbox_id=? AND state='open'`, "app-signer-1", "sbx-hit").Scan(new(any), new(any), new(any), &plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "orders_by_orderer") {
		t.Fatalf("the lookup does not use the orderer index: %s", plan)
	}
	rows, err := s.db.Query(`SELECT id FROM orders INDEXED BY orders_by_orderer WHERE ordered_by != '' AND ordered_by=? AND sandbox_id=? AND state='open'`, "app-signer-1", "sbx-hit")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	found := ""
	for rows.Next() {
		if err := rows.Scan(&found); err != nil {
			t.Fatal(err)
		}
	}
	if rows.Err() != nil {
		t.Fatal(rows.Err())
	}
	if found != "ord-hit" {
		t.Fatalf("order found = %q", found)
	}
	start := time.Now()
	o, err := s.FindOrderByOrderer(context.Background(), "app-signer-1", "sbx-hit")
	if err != nil {
		t.Fatal(err)
	}
	if o.ID != "ord-hit" {
		t.Fatalf("FindOrderByOrderer returned %q", o.ID)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Millisecond {
		t.Fatalf("finding one order among 20000 took %s", elapsed)
	}
}
