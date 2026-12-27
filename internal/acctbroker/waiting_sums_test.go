package acctbroker

import (
	"context"
	"fmt"
	"maps"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const waitingSumsByHand = `SELECT account_id||'/'||principal_id||'/'||key_id, SUM(micros), COUNT(*) FROM account_outbox
	WHERE sent_at=0 AND never_resend=0 AND resend=0 GROUP BY account_id, principal_id, key_id`

const aWaitingRow = `SELECT seq FROM account_outbox WHERE sent_at=0 AND never_resend=0 AND resend=0 ORDER BY seq LIMIT 1`

func waitingSumsOf(t *testing.T, s *SQLiteStore, query string) map[string]string {
	t.Helper()
	rows, err := s.db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var who string
		var micros, minutes int64
		if err := rows.Scan(&who, &micros, &minutes); err != nil {
			t.Fatal(err)
		}
		out[who] = fmt.Sprintf("%d micros in %d minutes", micros, minutes)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func wantKeptSums(t *testing.T, s *SQLiteStore, after string) {
	t.Helper()
	kept := waitingSumsOf(t, s, `SELECT account_id||'/'||principal_id||'/'||key_id, micros, minutes FROM waiting_sums`)
	byHand := waitingSumsOf(t, s, waitingSumsByHand)
	if !maps.Equal(kept, byHand) {
		t.Fatalf("after %s the kept sums are %v, the waiting rows add up to %v", after, kept, byHand)
	}
}

// randomAccounts answers a usage call as the moment takes it: every outcome there is, a missing one, or no answer.
type randomAccounts struct {
	*m3Accounts
	rnd *rand.Rand
}

func (a *randomAccounts) ReportUsage(_ context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.rnd.Intn(8) == 0 {
		return nil, nil, fmt.Errorf("no answer")
	}
	var out []ItemOutcome
	for _, it := range items {
		oc := ItemOutcome{EventID: it.EventID}
		switch a.rnd.Intn(8) {
		case 0:
			oc.Outcome, oc.Reason = "rejected", "unknown_sku"
		case 1:
			oc.Outcome, oc.Reason = "rejected", "bad_item"
		case 2:
			oc.Outcome = "held"
		case 3:
			continue
		case 4:
			oc.Outcome = "duplicate"
		default:
			oc.Outcome = "applied"
		}
		out = append(out, oc)
	}
	return out, nil, nil
}

func TestTheKeptSumsAreWhatTheWaitingRowsAddUpTo(t *testing.T) {
	for seed := range int64(6) {
		r := newResendFixture(t)
		clock := &clockBox{t: time.Unix(1800000000, 0)}
		r.br.Now = clock.Now
		r.br.MaxItemAge = 7 * 86400
		for i := range 4 {
			account, principal := fmt.Sprintf("acc-%d", i/2+1), fmt.Sprintf("pr-%d", i+1)
			if err := r.store.CreateOrder(context.Background(), openOrder(fmt.Sprintf("ord-s%d", i), "prov-1", fmt.Sprintf("sbx-s%d", i), account, principal, fmt.Sprintf("key-%d", i))); err != nil {
				t.Fatal(err)
			}
		}
		rnd := rand.New(rand.NewSource(seed))
		r.br.Accounts = &randomAccounts{m3Accounts: r.client, rnd: rnd}
		start := clock.Now().Unix()
		seen := map[string]bool{}
		for step := range 120 {
			clock.advance(time.Duration(30+rnd.Intn(90)) * time.Second)
			did := ""
			exec := func(query string) {
				t.Helper()
				if _, err := r.store.db.Exec(query); err != nil {
					t.Fatal(err)
				}
			}
			switch rnd.Intn(10) {
			case 0, 1, 2:
				did = "a report"
				ws := (clock.Now().Unix()/60 - 1) * 60
				i := rnd.Intn(4)
				reportFor(t, r, ws, fmt.Sprintf("sbx-s%d", i), fmt.Sprintf("ord-s%d", i), fmt.Sprintf("acc-%d", i/2+1))
			case 3, 4:
				did = "a pass"
				_ = r.br.DrainOutbox(context.Background(), 100)
			case 5:
				did = "a resend"
				if _, err := r.store.ResendUsage(context.Background(), start+int64(rnd.Intn(step*60+1))); err != nil {
					t.Fatal(err)
				}
			case 6:
				did = "a jump of twenty minutes and a pass"
				clock.advance(20 * time.Minute)
				_ = r.br.DrainOutbox(context.Background(), 100)
			case 7:
				did = "a waiting row taken away"
				exec(`DELETE FROM account_outbox WHERE seq=(` + aWaitingRow + `)`)
			case 8:
				did = "a waiting row under another key"
				exec(`UPDATE account_outbox SET key_id='key-moved' WHERE seq=(` + aWaitingRow + `)`)
			case 9:
				did = "a resend of minutes whose rows were cleaned"
				exec(`DELETE FROM account_outbox WHERE sent_at>0`)
				if _, err := r.store.ResendUsage(context.Background(), start); err != nil {
					t.Fatal(err)
				}
			}
			seen[did] = true
			wantKeptSums(t, r.store, fmt.Sprintf("%s (seed %d, step %d)", did, seed, step))
		}
		clock.advance(20 * 24 * time.Hour)
		r.br.UsageKeepDays = 1
		for range 3 {
			_ = r.br.DrainOutbox(context.Background(), 100)
			if err := r.br.CleanOldRows(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		wantKeptSums(t, r.store, "cleaning")
		if len(seen) != 7 {
			t.Fatalf("seed %d did only %v", seed, seen)
		}
	}
}

func reportFor(t *testing.T, r *resendFixture, ws int64, sandbox, order, account string) {
	t.Helper()
	raw := fmt.Sprintf(`{"window_start":%d,"window_end":%d,"items":[{"sandbox_id":%q,"order_id":%q,"account_id":%q,"cpu":2,"mem_gb":4,"disk_gb":10,"run_secs":60,"present":true,"closed":false}]}`,
		ws, ws+60, sandbox, order, account)
	if code, _, _, _, err := r.br.HandleUsage(context.Background(), "prov-1", []byte(raw)); err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
}

// forgetWaitingSums leaves the database as the version before the sums wrote it.
func forgetWaitingSums(t *testing.T, s *SQLiteStore) {
	t.Helper()
	for _, m := range []string{
		`DROP TRIGGER account_outbox_waits_more`, `DROP TRIGGER account_outbox_waits_less`, `DROP TRIGGER account_outbox_waits_change`,
		`DROP INDEX account_outbox_waiting_first`, `DROP TABLE waiting_sums`,
	} {
		if _, err := s.db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTheSumsOfADatabaseFromBeforeThemAreMadeOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "before.db")
	store, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	forgetWaitingSums(t, store)
	if _, err := store.db.Exec(`CREATE INDEX account_outbox_wait_sums ON account_outbox(account_id, principal_id, key_id, micros) WHERE sent_at=0`); err != nil {
		t.Fatal(err)
	}
	put := func(sandbox string, window, micros, sent, never, resend int64) {
		t.Helper()
		if _, err := store.db.Exec(`INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,principal_id,key_id,micros,items_json,created_at,sent_at,never_resend,resend)
			VALUES ('prov-1',?,?,'acc-1','pr-1','key-1',?,'[]',1,?,?,?)`, sandbox, window, micros, sent, never, resend); err != nil {
			t.Fatal(err)
		}
	}
	put("sbx-1", 60, 630, 0, 0, 0)
	put("sbx-1", 120, 30, 0, 0, 0)
	put("sbx-1", 180, 7, 99, 0, 0)
	put("sbx-1", 240, 7, 0, 1, 0)
	put("sbx-1", 300, 7, 0, 0, 1)
	for start := range 2 {
		if err := store.Migrate(); err != nil {
			t.Fatal(err)
		}
		wantKeptSums(t, store, fmt.Sprintf("start %d", start+1))
	}
	var old int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name='account_outbox_wait_sums'`).Scan(&old); err != nil || old != 0 {
		t.Fatalf("the index that the sums replace is still kept up (%d, %v)", old, err)
	}
	put("sbx-2", 60, 5, 0, 0, 0)
	wantKeptSums(t, store, "a row after the migration")
	groups, err := store.WaitingChargesByTriple(context.Background())
	if err != nil || len(groups) != 1 || groups[0].Micros != 665 {
		t.Fatalf("the sums read %+v (%v), want 665 micros of one triple", groups, err)
	}
}

func TestNobodyAddsUpTheWaitingRowsForAnAnswer(t *testing.T) {
	f := newUsageFixture(t)
	for _, q := range []struct {
		name, query string
		args        []any
	}{
		{"the sums a report, a create and a start read", waitingChargesGrouped, nil},
		{"what the alert reads", waitingChargesTold, nil},
		{"the line of a pass", pendingOutboxAccountsQuery, []any{0, 1}},
		{"what a release lets go", releaseHeldRowsStmt, []any{0, "acc-1"}},
		{"the oldest held minute of an account", dueOldestHeldStmt, []any{0, "acc-1"}},
		{"the closing rows of a pass", closingWindowsQuery, []any{"prov-1", 1, 5}},
	} {
		byIndex := false
		for _, step := range p2Plan(t, f, q.query, q.args...) {
			if strings.Contains(step, "account_outbox") && !strings.HasPrefix(step, "SEARCH") {
				t.Errorf("%s: %s", q.name, step)
			}
			if strings.Contains(step, "account_outbox_held_due") || strings.Contains(step, "usage_windows_closed_items") {
				byIndex = true
			}
		}
		if (strings.Contains(q.name, "held") || strings.Contains(q.name, "closing")) && !byIndex {
			t.Errorf("%s does not look into the index of the held rows: %v", q.name, p2Plan(t, f, q.query, q.args...))
		}
	}
}

func TestADayOfWaitingMinutesCostsNoMoreThanTheFirstHour(t *testing.T) {
	r := newResendFixture(t)
	put := func(from, to int) {
		t.Helper()
		if _, err := r.store.db.Exec(`WITH RECURSIVE m(n) AS (SELECT ? UNION ALL SELECT n+1 FROM m WHERE n+1<?), a(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM a WHERE i<20)
			INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,principal_id,key_id,micros,items_json,created_at)
			SELECT 'prov-1', 'sbx-'||i, 1800000000+n*60, 'acc-'||i, 'pr-'||i, 'key-'||i, 630, '[]', 1800000000+n*60 FROM m, a`, from, to); err != nil {
			t.Fatal(err)
		}
	}
	read := func() (times map[string]time.Duration) {
		t.Helper()
		times = map[string]time.Duration{}
		for name, call := range map[string]func() error{
			"the sums":  func() error { _, err := r.store.WaitingChargesByTriple(context.Background()); return err },
			"the alert": func() error { _, err := r.store.PendingOutboxWaiting(context.Background()); return err },
			"the line":  func() error { _, err := r.store.PendingOutboxAccounts(context.Background(), 0, 1<<40); return err },
		} {
			best := time.Hour
			for range 9 {
				begun := time.Now()
				if err := call(); err != nil {
					t.Fatal(err)
				}
				best = min(best, time.Since(begun))
			}
			times[name] = best
		}
		return times
	}
	put(0, 60)
	hour := read()
	put(60, 1440)
	day := read()
	for name, took := range day {
		if took > 6*hour[name]+3*time.Millisecond {
			t.Errorf("%s: %s after a day of waiting minutes, %s after an hour", name, took, hour[name])
		}
	}
	w, err := r.store.PendingOutboxWaiting(context.Background())
	if err != nil || w.Accounts != 20 || w.Minutes != 20*1440 || w.Since != 1800000000 {
		t.Fatalf("what waits is told as %+v (%v)", w, err)
	}
	line, err := r.store.PendingOutboxAccounts(context.Background(), 1800000060, 1<<40)
	if err != nil || len(line) != 20 || line[0] != (AccountBacklog{"acc-1", 1800000060, true}) {
		t.Fatalf("the line is %+v (%v)", line, err)
	}
}

func TestASettledRowKeepsNoSecondCopyOfItsItems(t *testing.T) {
	r := newResendFixture(t)
	clock := &clockBox{t: r.br.Now()}
	r.br.Now = clock.Now
	since := clock.Now().Unix()
	ws := since - 120
	items := r.reportMinute(t, ws)
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	var kept string
	if err := r.store.db.QueryRow(`SELECT CAST(items_json AS TEXT) FROM account_outbox WHERE sent_at>0`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != "[]" {
		t.Fatalf("the settled row still holds %d bytes of items", len(kept))
	}
	r.client.ForgetEverything()
	before := len(r.client.calls)
	if n := r.resendSince(t, since); n != 1 {
		t.Fatalf("the resend made %d minutes wait again, want 1", n)
	}
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if len(r.client.calls) != before+1 || len(r.client.calls[before]) != len(items) {
		t.Fatalf("after a restore the minute went out with %d items in %d calls, want its %d in one", len(r.client.calls[len(r.client.calls)-1]), len(r.client.calls)-before, len(items))
	}
}

func TestWhatWaitsGoesOnCountingAfterAResend(t *testing.T) {
	r := newResendFixture(t)
	clock := &clockBox{t: r.br.Now()}
	r.br.Now = clock.Now
	r.br.MaxItemAge = 7 * 86400
	var disk AccountItem
	for _, it := range r.reportMinute(t, clock.Now().Unix()-120) {
		if it.SKU == "disk" {
			disk = it
		}
	}
	r.client.mu.Lock()
	r.client.refused[disk.EventID] = "unknown_sku"
	r.client.mu.Unlock()
	drain := func() {
		t.Helper()
		if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	waits := func(when string, want int64) {
		t.Helper()
		if got := waitingOfAll(t, &usageFixture{store: r.store}); got != want {
			t.Fatalf("%s %d micros count as waiting, want %d", when, got, want)
		}
	}
	drain()
	waits("with cpu and mem taken", disk.AmountMicros)
	if n := r.resendSince(t, clock.Now().Unix()); n != 1 {
		t.Fatalf("the resend took %d minutes, want 1", n)
	}
	waits("after the resend", disk.AmountMicros)
	drain()
	waits("with cpu and mem taken a second time", disk.AmountMicros)
	r.client.mu.Lock()
	delete(r.client.refused, disk.EventID)
	r.client.mu.Unlock()
	clock.advance(11 * time.Minute)
	drain()
	waits("with the disk taken", 0)
	var taken string
	if err := r.store.db.QueryRow(`SELECT CAST(taken_items AS TEXT) FROM usage_windows WHERE charged=1`).Scan(&taken); err != nil || !strings.Contains(taken, disk.EventID) {
		t.Fatalf("the disk is not written down as charged: %s (%v)", taken, err)
	}
}

func TestAnItemIsRefusedOnce(t *testing.T) {
	r := newResendFixture(t)
	items := r.reportMinute(t, r.br.Now().Unix()-120)
	var seq int64
	if err := r.store.db.QueryRow(`SELECT seq FROM account_outbox`).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	before := r.spentOfMonth(t)
	for range 2 {
		if err := r.store.MarkOutboxOutcomes(context.Background(), []OutboxResult{{Seq: seq, RefusedIDs: []string{items[0].EventID}, TryAgain: 1}}, nil, 1); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.spentOfMonth(t); got != before-items[0].AmountMicros {
		t.Fatalf("the month holds %d after one item was refused twice, want %d less than %d", got, items[0].AmountMicros, before)
	}
	var listed int
	if err := r.store.db.QueryRow(`SELECT json_array_length(refused_items) FROM usage_windows`).Scan(&listed); err != nil || listed != 1 {
		t.Fatalf("the item is written down as refused %d times (%v)", listed, err)
	}
}

func TestADatabaseOfTheReleaseBeforeHeldChargesGetsTheNewIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "before.db")
	store, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{
		`DROP INDEX account_outbox_waiting_first`,
		`DROP INDEX account_outbox_held_due`,
		`ALTER TABLE account_outbox DROP COLUMN item_held`,
		`CREATE INDEX account_outbox_waiting_since ON account_outbox(created_at) WHERE sent_at=0 AND never_resend=0 AND resend=0 AND account_id!=''`,
		`INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,principal_id,key_id,micros,items_json,created_at)
			VALUES ('prov-1','sbx-1',60,'acc-1','pr-1','key-1',630,'[]',77)`,
	} {
		if _, err := store.db.Exec(m); err != nil {
			t.Fatalf("%s: %v", m, err)
		}
	}
	shape := int64(0)
	for start := range 2 {
		if err := store.Migrate(); err != nil {
			t.Fatal(err)
		}
		var version int64
		if err := store.db.QueryRow(`PRAGMA schema_version`).Scan(&version); err != nil {
			t.Fatal(err)
		}
		if start == 1 && version != shape {
			t.Fatal("the second start built the indexes again")
		}
		shape = version
	}
	var since int64
	if err := store.db.QueryRow(`SELECT COALESCE(MIN(created_at), 0) FROM account_outbox INDEXED BY account_outbox_waiting_since
		WHERE sent_at=0 AND never_resend=0 AND resend=0 AND account_id!=''`).Scan(&since); err != nil || since != 77 {
		t.Fatalf("the release before asks what waits longest and hears %d (%v), want 77: it cannot be started on this database again", since, err)
	}
	var made string
	if err := store.db.QueryRow(`SELECT sql FROM sqlite_master WHERE name='account_outbox_waiting_first'`).Scan(&made); err != nil || !strings.Contains(made, "item_held=0") {
		t.Fatalf("the index reads %q (%v): a long line of held minutes is in it", made, err)
	}
	waiting, err := store.PendingOutboxWaiting(context.Background())
	if err != nil || waiting.Minutes != 1 || waiting.Since != 77 {
		t.Fatalf("what waits reads %+v (%v), want one minute since 77", waiting, err)
	}
	wantKeptSums(t, store, "the release after")
}
