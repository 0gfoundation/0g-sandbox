package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"testing"
	"time"
)

var errK1Killed = errors.New("killed between statements")

const k1Now = int64(1800000000)

type k1Status string

const (
	k1Pending  k1Status = "pending"
	k1Settled  k1Status = "settled"
	k1Refused  k1Status = "refused"
	k1NoOutbox k1Status = "sent_none"
)

func k1OpenStore(t *testing.T) (string, *SQLiteStore) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "clean.db")
	store, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	return path, store
}

func k1InsertWindow(t *testing.T, s *SQLiteStore, provider, sandbox, account string, ws int64, status k1Status, amounts [][2]int64, itemClosed bool) {
	t.Helper()
	ctx := context.Background()
	items := []AccountItem{}
	for _, a := range amounts {
		items = append(items, AccountItem{
			EventID:        fmt.Sprintf("%s-%d-%d", sandbox, ws, a[0]),
			WindowStart:    ws,
			WindowEnd:      ws + 60,
			AccountID:      account,
			PrincipalID:    "pr",
			KeyID:          "key",
			SKU:            "sandbox.cpu",
			QuantityMicros: a[0],
			RateMicros:     1,
			AmountMicros:   a[0],
			ProviderMicros: a[1],
			ProviderID:     provider,
			Resource:       sandbox,
		})
	}
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO usage_windows
		(provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at,item_closed,charged)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		provider, sandbox, ws, []byte(`{}`), []byte(`{}`), raw, k1Now, k1BoolInt(itemClosed), k1BoolInt(status == k1Settled)); err != nil {
		t.Fatal(err)
	}
	switch status {
	case k1NoOutbox:
	case k1Pending:
		if _, err := s.db.ExecContext(ctx, `INSERT INTO account_outbox
			(provider_app_id,sandbox_id,window_start,account_id,items_json,created_at)
			VALUES (?,?,?,?,?,?)`, provider, sandbox, ws, account, raw, ws); err != nil {
			t.Fatal(err)
		}
	case k1Settled:
		if _, err := s.db.ExecContext(ctx, `INSERT INTO account_outbox
			(provider_app_id,sandbox_id,window_start,account_id,items_json,created_at,sent_at)
			VALUES (?,?,?,?,?,?,?)`, provider, sandbox, ws, account, raw, ws, ws+60); err != nil {
			t.Fatal(err)
		}
	case k1Refused:
		if _, err := s.db.ExecContext(ctx, `INSERT INTO account_outbox
			(provider_app_id,sandbox_id,window_start,account_id,items_json,created_at,never_resend)
			VALUES (?,?,?,?,?,?,1)`, provider, sandbox, ws, account, raw, ws); err != nil {
			t.Fatal(err)
		}
	}
}

func k1BoolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

type k1Totals struct {
	minutes, accountMicros, providerMicros int64
}

func k1ChargedEver(t *testing.T, s *SQLiteStore) map[string]k1Totals {
	t.Helper()
	out := map[string]k1Totals{}
	add := func(p, acc string, tt k1Totals) {
		key := p + "/" + acc
		cur := out[key]
		cur.minutes += tt.minutes
		cur.accountMicros += tt.accountMicros
		cur.providerMicros += tt.providerMicros
		out[key] = cur
	}
	rows, err := s.db.Query(`SELECT provider_app_id, account_id, minutes, account_micros, provider_micros FROM usage_days`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var p, acc string
		var tt k1Totals
		if err := rows.Scan(&p, &acc, &tt.minutes, &tt.accountMicros, &tt.providerMicros); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		add(p, acc, tt)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	wrows, err := s.db.Query(`SELECT provider_app_id, account_items FROM usage_windows WHERE charged=1`)
	if err != nil {
		t.Fatal(err)
	}
	defer wrows.Close()
	for wrows.Next() {
		var p string
		var raw []byte
		if err := wrows.Scan(&p, &raw); err != nil {
			t.Fatal(err)
		}
		var items []AccountItem
		if len(raw) > 0 && string(raw) != "[]" && string(raw) != "null" {
			if err := json.Unmarshal(raw, &items); err != nil {
				t.Fatal(err)
			}
		}
		if len(items) == 0 {
			continue
		}
		tt := k1Totals{minutes: 1}
		for _, it := range items {
			tt.accountMicros += it.AmountMicros
			tt.providerMicros += it.ProviderMicros
		}
		add(p, items[0].AccountID, tt)
	}
	if err := wrows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func k1Count(t *testing.T, s *SQLiteStore, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestTheCleanupPassKeepsWhatMustStayAndTotalsTheDays(t *testing.T) {
	_, s := k1OpenStore(t)
	old := k1Now - 40*86400
	old2 := k1Now - 39*86400
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO orders
		(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at)
		VALUES ('ord-open','prov-1','sbx-open','acc-1','pr','key',1,1,1,1,1,1,'open',1,1,1)`); err != nil {
		t.Fatal(err)
	}
	k1InsertWindow(t, s, "prov-1", "sbx-open", "acc-1", old, k1Settled, [][2]int64{{500, 400}}, false)
	k1InsertWindow(t, s, "prov-1", "sbx-open", "acc-1", old2, k1Settled, [][2]int64{{700, 600}}, false)
	k1InsertWindow(t, s, "prov-1", "sbx-pend", "acc-1", old, k1Pending, [][2]int64{{100, 90}}, false)
	k1InsertWindow(t, s, "prov-1", "sbx-ref", "acc-1", old, k1Refused, [][2]int64{{200, 180}}, false)
	k1InsertWindow(t, s, "prov-1", "sbx-closed", "acc-1", old, k1Settled, [][2]int64{{300, 250}}, true)
	k1InsertWindow(t, s, "prov-1", "sbx-gone", "acc-2", old, k1Settled, [][2]int64{{900, 800}}, false)
	k1InsertWindow(t, s, "prov-1", "sbx-new", "acc-2", k1Now-86400, k1Settled, [][2]int64{{60, 50}}, false)

	if _, err := s.CleanOldRows(ctx, 30, k1Now); err != nil {
		t.Fatal(err)
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE sandbox_id='sbx-gone'`); got != 0 {
		t.Fatalf("settled old window not deleted: %d", got)
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE sandbox_id='sbx-open' AND window_start=?`, old); got != 0 {
		t.Fatal("a minute that is not the newest of an open order was kept")
	}
	for _, sbx := range []string{"sbx-open", "sbx-pend", "sbx-closed", "sbx-new"} {
		if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE sandbox_id=?`, sbx); got != 1 {
			t.Fatalf("%s: %d windows left, want 1", sbx, got)
		}
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM account_outbox WHERE sandbox_id='sbx-pend'`); got != 1 {
		t.Fatal("the outbox row of a pending window was deleted")
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM account_outbox WHERE sandbox_id='sbx-ref'`); got != 0 {
		t.Fatal("a refused outbox row older than the keep window was kept")
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM account_outbox WHERE sandbox_id='sbx-closed'`); got != 0 {
		t.Fatal("a sent outbox row older than three days was kept")
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM account_outbox WHERE sandbox_id='sbx-new'`); got != 1 {
		t.Fatal("a recently sent outbox row was deleted")
	}
	var rows int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM usage_days`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatalf("usage_days rows = %d, want one per account", rows)
	}
	var minutes, amt, prov int64
	if err := s.db.QueryRow(`SELECT minutes, account_micros, provider_micros FROM usage_days WHERE account_id='acc-2'`).Scan(&minutes, &amt, &prov); err != nil {
		t.Fatal(err)
	}
	if minutes != 1 || amt != 900 || prov != 800 {
		t.Fatalf("acc-2 day row = %d/%d/%d, want 1/900/800", minutes, amt, prov)
	}
	if err := s.db.QueryRow(`SELECT minutes, account_micros, provider_micros FROM usage_days WHERE account_id='acc-1'`).Scan(&minutes, &amt, &prov); err != nil {
		t.Fatal(err)
	}
	if minutes != 1 || amt != 500 || prov != 400 {
		t.Fatalf("acc-1 day row = %d/%d/%d, want the deleted older minute 1/500/400", minutes, amt, prov)
	}
}

func k1ReportMinute(t *testing.T, br *Broker, windowStart int64) int {
	t.Helper()
	raw, _ := json.Marshal(UsageReport{WindowStart: windowStart, WindowEnd: windowStart + 60, Items: []UsageItem{
		{SandboxID: "sbx-1", OrderID: "ord-1", AccountID: "acc-1", CPU: 2, MemGB: 4, DiskGB: 10, RunSecs: 60, Present: true},
	}})
	code, _, _, _, err := br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestAReportOfAMinuteOlderThanAProviderKeepsIsRefused(t *testing.T) {
	f := newUsageFixture(t)
	if _, err := f.store.db.Exec(`UPDATE listings SET first_listed_at=1`); err != nil {
		t.Fatal(err)
	}
	if code := k1ReportMinute(t, f.br, k1Now-6*3600-600); code != 200 {
		t.Fatalf("a minute of six hours and ten minutes ago answered %d, want 200", code)
	}
	if code := k1ReportMinute(t, f.br, k1Now-6*3600-660); code != 400 {
		t.Fatalf("a minute older than that answered %d, want 400: a deleted minute could be charged again", code)
	}
}

func TestWhatWasChargedReachesTheDayWhenItsMinutesGo(t *testing.T) {
	f := newUsageFixture(t)
	account := &r4P7Account{}
	f.br.Accounts = account
	for _, ago := range []int64{180, 120, 60} {
		if code := k1ReportMinute(t, f.br, k1Now-ago); code != 200 {
			t.Fatalf("report answered %d", code)
		}
	}
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	want := k1Totals{minutes: 2}
	for _, it := range account.seen {
		if it.WindowStart != k1Now-60 {
			want.accountMicros += it.AmountMicros
			want.providerMicros += it.ProviderMicros
		}
	}
	if want.accountMicros == 0 {
		t.Fatal("the account was charged nothing")
	}
	f.br.Now = func() time.Time { return time.Unix(k1Now+31*86400, 0) }
	if err := f.br.CleanOldRows(context.Background()); err != nil {
		t.Fatal(err)
	}
	var got k1Totals
	if err := f.store.db.QueryRow(`SELECT COALESCE(SUM(minutes),0), COALESCE(SUM(account_micros),0), COALESCE(SUM(provider_micros),0) FROM usage_days`).
		Scan(&got.minutes, &got.accountMicros, &got.providerMicros); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("after a month the day holds %+v of the minutes that were charged, want %+v", got, want)
	}
}

func TestTotalsSurviveAKillBetweenEveryStatement(t *testing.T) {
	const keepDays = 30
	oldBatch := cleanBatchRows
	cleanBatchRows = 5
	t.Cleanup(func() { cleanBatchRows = oldBatch })
	fill := func(t *testing.T) (*SQLiteStore, map[string]k1Totals) {
		_, s := k1OpenStore(t)
		rng := rand.New(rand.NewSource(31))
		charged := map[string]k1Totals{}
		for i := 0; i < 40; i++ {
			acc := fmt.Sprintf("acc-%d", i%3)
			ws := k1Now - int64(rng.Intn(60*24*60))*60
			amt := [][2]int64{{int64(rng.Intn(5000)) + 1, int64(rng.Intn(4000))}}
			status := []k1Status{k1Pending, k1Settled, k1Settled, k1Refused}[rng.Intn(4)]
			k1InsertWindow(t, s, "prov-1", fmt.Sprintf("sbx-r-%02d", i), acc, ws, status, amt, rng.Intn(10) == 0)
			if status == k1Settled {
				tt := charged[acc]
				charged[acc] = k1Totals{tt.minutes + 1, tt.accountMicros + amt[0][0], tt.providerMicros + amt[0][1]}
			}
		}
		return s, charged
	}
	steps, deletedBefore := 0, map[int64]bool{}
	for k := 1; ; k++ {
		s, charged := fill(t)
		at := 0
		s.cleanHook = func() error {
			if at++; at == k {
				return errK1Killed
			}
			return nil
		}
		_, err := s.CleanOldRows(context.Background(), keepDays, k1Now)
		k1AssertCharged(t, s, charged)
		deletedBefore[k1Count(t, s, `SELECT COUNT(*) FROM usage_windows`)] = true
		if err == nil {
			steps = k - 1
			break
		}
		if !errors.Is(err, errK1Killed) {
			t.Fatalf("killed at step %d: %v", k, err)
		}
		s.cleanHook = nil
		if _, err := s.CleanOldRows(context.Background(), keepDays, k1Now); err != nil {
			t.Fatal(err)
		}
		k1AssertCharged(t, s, charged)
		if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE window_start < ? AND item_closed=0
			AND NOT EXISTS (SELECT 1 FROM account_outbox o WHERE o.provider_app_id=usage_windows.provider_app_id
				AND o.sandbox_id=usage_windows.sandbox_id AND o.window_start=usage_windows.window_start AND o.sent_at=0 AND o.never_resend=0)`,
			k1Now-keepDays*86400); got != 0 {
			t.Fatalf("killed at step %d: %d old minutes are left after the next pass", k, got)
		}
	}
	if steps < 30 || len(deletedBefore) < 3 {
		t.Fatalf("the pass was killed at %d steps with %d different numbers of minutes left: the kill does not reach its later steps", steps, len(deletedBefore))
	}
}

func k1AssertCharged(t *testing.T, s *SQLiteStore, charged map[string]k1Totals) {
	t.Helper()
	got := k1ChargedEver(t, s)
	for acc, want := range charged {
		if got["prov-1/"+acc] != want {
			t.Fatalf("account %s: everything ever charged = %+v, usage_days plus the windows left = %+v",
				acc, want, got["prov-1/"+acc])
		}
	}
}

func TestAnOldDatabaseGetsItsChargesOnce(t *testing.T) {
	path, s := k1OpenStore(t)
	old := k1Now - 40*86400
	k1InsertWindow(t, s, "prov-1", "sbx-sent", "acc-1", old, k1Settled, [][2]int64{{400, 300}}, false)
	k1InsertWindow(t, s, "prov-1", "sbx-refused", "acc-1", old, k1Refused, [][2]int64{{70, 60}}, false)
	k1InsertWindow(t, s, "prov-1", "sbx-unsent", "acc-1", old, k1Pending, [][2]int64{{9, 8}}, false)
	for _, stmt := range []string{`DROP TABLE usage_days`, `ALTER TABLE usage_windows DROP COLUMN charged`} {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	reopen := func() {
		t.Helper()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		var err error
		if s, err = OpenSQLite(path); err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(); err != nil {
			t.Fatalf("the database does not open: %v", err)
		}
	}
	reopen()
	t.Cleanup(func() { s.Close() })
	if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE charged=1 AND sandbox_id='sbx-sent'`); got != 1 {
		t.Fatal("a minute that was charged before the update does not count as charged")
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE charged=1`); got != 1 {
		t.Fatalf("%d minutes count as charged, only one was", got)
	}
	k1InsertWindow(t, s, "prov-1", "sbx-marker", "acc-1", k1Now-60, k1Settled, [][2]int64{{1, 1}}, false)
	if _, err := s.db.Exec(`UPDATE usage_windows SET charged=0 WHERE sandbox_id='sbx-marker'`); err != nil {
		t.Fatal(err)
	}
	reopen()
	if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE charged=1 AND sandbox_id='sbx-marker'`); got != 0 {
		t.Fatal("every start goes through the whole history again")
	}
	if _, err := s.CleanOldRows(context.Background(), 30, k1Now); err != nil {
		t.Fatal(err)
	}
	var tt k1Totals
	if err := s.db.QueryRow(`SELECT minutes, account_micros, provider_micros FROM usage_days`).Scan(&tt.minutes, &tt.accountMicros, &tt.providerMicros); err != nil {
		t.Fatal(err)
	}
	if tt != (k1Totals{1, 400, 300}) {
		t.Fatalf("the day holds %+v, want the one charged minute", tt)
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE sandbox_id='sbx-unsent'`); got != 1 {
		t.Fatal("a minute that is still to be charged was deleted")
	}
}
