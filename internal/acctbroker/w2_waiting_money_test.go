package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func w2Report(t *testing.T, br *Broker, sandbox, order, account, principal, key string, ws int64, runSecs int) (ItemAnswer, []AccountItem) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"window_start": ws, "window_end": ws + 60, "items": []map[string]any{
		{"sandbox_id": sandbox, "order_id": order, "account_id": account, "cpu": 2, "mem_gb": 4, "disk_gb": 10,
			"run_secs": runSecs, "present": true, "closed": false}}})
	code, _, answers, items, err := br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("usage %d %s %v", code, raw, err)
	}
	return answers[sandbox], items
}

func w2Items(items []AccountItem) int64 {
	var total int64
	for _, it := range items {
		total += it.AmountMicros
	}
	return total
}

func TestW2ChargesThatWaitStopTheSandbox(t *testing.T) {
	for _, how := range []string{"a refused item", "a failing route"} {
		t.Run(how, func(t *testing.T) {
			f := newUsageFixture(t)
			base := time.Unix(1800000000, 0)
			wall := &clockBox{t: base}
			f.br.Now = wall.Now
			f.br.MaxItemAge = 7 * 86400
			client := &w2UsageClient{m2: newM2Accounts(0), down: true, refusedReason: "unknown_sku", refuseAll: how == "a refused item"}
			f.br.Accounts = client
			w2Left(t, f, 900000, wall)
			var last ItemAnswer
			var stoppedAt, waitingWhenStopped int64
			for m := range 180 {
				wall.mu.Lock()
				wall.t = base.Add(time.Duration(m) * time.Minute)
				wall.mu.Unlock()
				w2Left(t, f, 900000, wall)
				ans, items := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", wall.Now().Unix()-60, 60)
				want := ItemAnswer{Verdict: "continue"}
				waitingWhenStopped += w2Items(items)
				if waitingWhenStopped >= 900000 {
					want = ItemAnswer{Verdict: "stop", Reason: "no_funds"}
					if stoppedAt == 0 {
						stoppedAt = wall.Now().Unix()
					}
				}
				if ans != want {
					t.Fatalf("minute %d: answer %+v, want %+v with %d waiting", m, ans, want, waitingWhenStopped)
				}
				last = ans
				f.br.DrainOutbox(context.Background(), 1000)
			}
			if last.Verdict != "stop" || last.Reason != "no_funds" {
				t.Fatalf("%v", last)
			}
			client.mu.Lock()
			client.down = false
			client.refuseAll = false
			client.mu.Unlock()
			wall.mu.Lock()
			wall.t = wall.t.Add(12 * time.Minute)
			wall.mu.Unlock()
			for range 10 {
				if err := f.br.DrainOutbox(context.Background(), 10000); err != nil {
					t.Fatal(err)
				}
			}
			w2Left(t, f, 900000, wall)
			ans, _ := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", wall.Now().Unix()-60, 60)
			if ans.Verdict != "continue" {
				t.Fatalf("after the charges went out the sandbox stays stopped: %+v", ans)
			}
			if stoppedAt == 0 {
				t.Fatal("the sandbox was never stopped")
			}
		})
	}
}

func w2Left(t *testing.T, f *usageFixture, left int64, wall *clockBox) {
	t.Helper()
	p := left
	err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true,
		Scopes: []Scope{{Kind: "payer", ID: "acc-1", LeftMicros: &p}}, RefreshedAt: wall.Now().Unix()})
	if err != nil {
		t.Fatal(err)
	}
}

type w2UsageClient struct {
	mu               sync.Mutex
	m2               *m2Accounts
	down             bool
	refuseAll        bool
	refusedReason    string
	servedAlreadySub bool
}

func (c *w2UsageClient) LookupKey(context.Context, string) (Key, error) { return Key{}, ErrKeyUnknown }
func (c *w2UsageClient) Verdict(_ context.Context, acc, pr, key string) (Verdict, error) {
	return Verdict{AccountID: acc, PrincipalID: pr, KeyID: key, Serve: true}, nil
}
func (c *w2UsageClient) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, c.Verdict, entries)
}
func (c *w2UsageClient) Feed(context.Context, string) ([]AccountEvent, string, error) {
	return nil, "", nil
}
func (c *w2UsageClient) ReclaimCheck(context.Context, string) (bool, error) { return false, nil }

func (c *w2UsageClient) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down {
		return nil, nil, errors.New("503")
	}
	if c.refuseAll {
		out := []ItemOutcome{}
		for _, it := range items {
			out = append(out, ItemOutcome{EventID: it.EventID, Outcome: "rejected", Reason: c.refusedReason})
		}
		return out, nil, nil
	}
	return c.m2.ReportUsage(ctx, items)
}

func TestW2TheStopNamesTheScopeThatIsUsedUp(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope Scope
		want  string
	}{
		{"payer", Scope{Kind: "payer", ID: "acc-1"}, "no_funds"},
		{"sponsorship", Scope{Kind: "sponsorship", ID: "acc-1"}, "sponsor_cap"},
		{"account", Scope{Kind: "account", ID: "acc-1"}, "account_budget"},
		{"principal", Scope{Kind: "principal", ID: "pr-1"}, "principal_budget"},
		{"key", Scope{Kind: "key", ID: "key-1"}, "key_budget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUsageFixture(t)
			left := int64(1000)
			tc.scope.LeftMicros = &left
			if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
				AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true,
				Scopes: []Scope{tc.scope}, RefreshedAt: f.br.Now().Unix()}); err != nil {
				t.Fatal(err)
			}
			_, items := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-120, 60)
			_, more := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-60, 60)
			if w2Items(items)+w2Items(more) < 1000 {
				t.Fatalf("the waiting charges %d do not use the scope up", w2Items(items)+w2Items(more))
			}
			ans, _ := w2Report(t, f.br, "sbx-2", "ord-2", "acc-2", "pr-2", "key-2", f.br.Now().Unix()-60, 60)
			if ans.Verdict != "stop" || ans.Reason != tc.want {
				t.Fatalf("answer %+v, want stop %s", ans, tc.want)
			}
			good := int64(1000 * 1000 * 1000)
			goodScope := tc.scope
			goodScope.LeftMicros = &good
			if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
				AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true,
				Scopes: []Scope{goodScope}, RefreshedAt: f.br.Now().Unix()}); err != nil {
				t.Fatal(err)
			}
			ans, _ = w2Report(t, f.br, "sbx-2", "ord-2", "acc-2", "pr-2", "key-2", f.br.Now().Unix()-120, 60)
			if ans.Verdict != "stop" || ans.Reason == tc.want {
				t.Fatalf("beside a scope with money: %+v", ans)
			}
		})
	}
}

func TestW2TheReasonIsTheFirstUsedUpScopeInTheOrderOfTheVerdict(t *testing.T) {
	f := newUsageFixture(t)
	payer := int64(1000)
	principal := int64(1000)
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true,
		Scopes:      []Scope{{Kind: "payer", ID: "acc-1", LeftMicros: &payer}, {Kind: "principal", ID: "pr-1", LeftMicros: &principal}},
		RefreshedAt: f.br.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	_, one := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-120, 60)
	_, two := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-60, 60)
	if w2Items(one)+w2Items(two) < 1000 {
		t.Fatalf("waiting charges %d", w2Items(one)+w2Items(two))
	}
	ans, _ := w2Report(t, f.br, "sbx-2", "ord-2", "acc-2", "pr-2", "key-2", f.br.Now().Unix()-60, 60)
	if ans.Reason != "no_funds" {
		t.Fatalf("answer %+v, want the payer's reason first", ans)
	}
}

func TestW2AScopeWithoutALimitIsNeverUsedUp(t *testing.T) {
	f := newUsageFixture(t)
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1"}}, RefreshedAt: f.br.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	for m := range 3 {
		ans, _ := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-180+int64(60*m), 60)
		if ans.Verdict != "continue" {
			t.Fatalf("minute %d: %+v", m, ans)
		}
	}
}

func TestW2ACustomerWithPlentyIsNeverStopped(t *testing.T) {
	f := newUsageFixture(t)
	left := int64(1000 * 1000 * 1000)
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true,
		Scopes: []Scope{{Kind: "payer", ID: "acc-1", LeftMicros: &left}}, RefreshedAt: f.br.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	for m := range 5 {
		ans, _ := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-300+int64(60*m), 60)
		if ans.Verdict != "continue" {
			t.Fatalf("minute %d: %+v", m, ans)
		}
	}
}

func TestW2TheChargesOfASponsorsAccountsCountForTheSponsor(t *testing.T) {
	f := newUsageFixture(t)
	left := int64(1000)
	for _, acc := range []struct{ account, principal, key string }{
		{"acc-1", "pr-1", "key-1"}, {"acc-2", "pr-2", "key-2"},
	} {
		if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
			AccountID: acc.account, PrincipalID: acc.principal, KeyID: acc.key, Serve: true, PayerID: "acc-boss",
			Scopes: []Scope{{Kind: "payer", ID: "acc-boss", LeftMicros: &left}}, RefreshedAt: f.br.Now().Unix()}); err != nil {
			t.Fatal(err)
		}
	}
	_, one := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-120, 60)
	_, two := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-60, 60)
	if w2Items(one)+w2Items(two) < 1000 {
		t.Fatalf("waiting charges %d", w2Items(one)+w2Items(two))
	}
	ans, _ := w2Report(t, f.br, "sbx-2", "ord-2", "acc-2", "pr-2", "key-2", f.br.Now().Unix()-60, 60)
	if ans.Verdict != "stop" || ans.Reason != "no_funds" {
		t.Fatalf("the other account of the sponsor: %+v, want stop no_funds", ans)
	}
	if _, err := f.store.db.Exec(`UPDATE triple_verdicts SET payer_id=''`); err != nil {
		t.Fatal(err)
	}
	ans, _ = w2Report(t, f.br, "sbx-2", "ord-2", "acc-2", "pr-2", "key-2", f.br.Now().Unix()-180, 60)
	if ans.Verdict != "continue" {
		t.Fatalf("no account names the payer any more: %+v", ans)
	}
}

func TestW2AMembersBudgetWhileTheAccountHasPlenty(t *testing.T) {
	f := newUsageFixture(t)
	rich := int64(1000 * 1000 * 1000)
	mine := int64(1000)
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true,
		Scopes:      []Scope{{Kind: "account", ID: "acc-1", LeftMicros: &rich}, {Kind: "principal", ID: "pr-1", LeftMicros: &mine}},
		RefreshedAt: f.br.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	_, one := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-240, 60)
	_, two := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-180, 60)
	waiting := w2Items(one) + w2Items(two)
	if waiting < 1000 {
		t.Fatalf("waiting charges %d", waiting)
	}
	ans, _ := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-120, 60)
	if ans.Verdict != "stop" || ans.Reason != "principal_budget" {
		t.Fatalf("answer %+v, want stop principal_budget with the account rich", ans)
	}
}

func TestW2AMinuteThatIsSentAgainDoesNotCount(t *testing.T) {
	f := newUsageFixture(t)
	left := int64(100)
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: &left}}, RefreshedAt: f.br.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	_, one := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-240, 60)
	_, two := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-180, 60)
	waiting := w2Items(one) + w2Items(two)
	if waiting < 100 {
		t.Fatalf("waiting charges %d", waiting)
	}
	if _, err := f.store.db.Exec(`UPDATE account_outbox SET resend=1`); err != nil {
		t.Fatal(err)
	}
	if ans, _ := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-120, 60); ans.Verdict != "continue" {
		t.Fatalf("a minute that goes out again does not count: %+v", ans)
	}
	if _, err := f.store.db.Exec(`UPDATE account_outbox SET resend=0`); err != nil {
		t.Fatal(err)
	}
	if ans, _ := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-60, 60); ans.Verdict != "stop" || ans.Reason != "account_budget" {
		t.Fatalf("the same minute waiting again counts: %+v", ans)
	}
}

func TestW2AReportThatChargesKeepsTheNewRemainderOnce(t *testing.T) {
	f := newUsageFixture(t)
	wall := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = wall.Now
	client := newM2Accounts(0)
	client.balances["acc-1"] = 900000
	f.br.Accounts = client
	p := int64(900000)
	w2Left(t, f, p, wall)
	if ans, _ := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", wall.Now().Unix()-60, 60); ans.Verdict != "stop" || ans.Reason != "no_funds" {
		t.Fatalf("before the charges go out: %+v, want stop no_funds", ans)
	}
	client.mu.Lock()
	client.balances["acc-1"] -= 630
	client.mu.Unlock()
	for range 5 {
		if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	var last TripleVerdict
	for _, tv := range mustTripleVerdicts(t, f) {
		if tv.AccountID == "acc-1" {
			last = tv
		}
	}
	if len(last.Scopes) != 1 || last.Scopes[0].LeftMicros == nil || *last.Scopes[0].LeftMicros != 900000-630 {
		t.Fatalf("the remainder came back as %+v, want %d once", last.Scopes, 900000-630)
	}
	if ans, _ := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", wall.Now().Unix(), 60); ans.Verdict != "continue" {
		t.Fatalf("after the charges went out the sum counts them again: %+v", ans)
	}
}

func mustTripleVerdicts(t *testing.T, f *usageFixture) []TripleVerdict {
	t.Helper()
	tvs, err := f.store.TripleVerdicts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return tvs
}

func TestW2WaitingRowsOfTheVersionBeforeCountAfterTheMigration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")
	store, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	dropped := false
	for _, column := range []string{"principal_id", "key_id", "micros"} {
		if _, err := store.db.Exec(fmt.Sprintf(`ALTER TABLE account_outbox DROP COLUMN %s`, column)); err != nil {
			if !strings.Contains(err.Error(), "no such column") {
				t.Fatal(err)
			}
			continue
		}
		dropped = true
	}
	_ = dropped
	itemsJSON, _ := json.Marshal([]AccountItem{{EventID: "old-1", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", SKU: "cpu", AmountMicros: 500000, ProviderID: "prov-1", Resource: "sbx-1"}})
	if _, err := store.db.Exec(`INSERT INTO account_outbox
		(provider_app_id,sandbox_id,window_start,account_id,items_json,created_at)
		VALUES ('prov-1','sbx-1',1800000000-60,'acc-1',?,1800000000)`, itemsJSON); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"principal_id", "key_id", "micros"} {
		rows, err := store.db.Query(`SELECT name FROM pragma_table_info('account_outbox')`)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			if name == column {
				found = true
			}
		}
		rows.Close()
		if !found {
			t.Fatalf("the column %s did not come back with the migration", column)
		}
	}
	var microsCol int64
	var pr, keyCol string
	if err := store.db.QueryRow(`SELECT principal_id, key_id, micros FROM account_outbox`).Scan(&pr, &keyCol, &microsCol); err != nil {
		t.Fatalf("the filled row: %v", err)
	}
	if pr != "pr-1" || keyCol != "key-1" || microsCol != 500000 {
		t.Fatalf("the row was not filled from its items: principal=%q key=%q micros=%d", pr, keyCol, microsCol)
	}
	store.Close()
}

func TestW2TheWaitingSumRunsOnItsOwnIndexAndTheStoreKnowsIt(t *testing.T) {
	f := newUsageFixture(t)
	rows, err := f.store.db.Query(`SELECT name FROM sqlite_master WHERE type='index' AND name='account_outbox_wait_sums'`)
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		rows.Close()
		t.Fatal("there is no index account_outbox_wait_sums over the rows that wait")
	}
	rows.Close()
	m := reflect.ValueOf(f.store).MethodByName("WaitingChargesOf")
	if !m.IsValid() {
		t.Fatal("the store has no WaitingChargesOf")
	}
	out := m.Call([]reflect.Value{reflect.ValueOf(context.Background()), reflect.ValueOf("account"), reflect.ValueOf("acc-1")})
	if !out[1].IsNil() {
		t.Fatalf("WaitingChargesOf failed: %v", out[1])
	}
	if out[0].Int() != 0 {
		t.Fatalf("an empty table sums to %d, want 0", out[0].Int())
	}
}

func w2BulkFixture(t *testing.T, withBacklog bool) *usageFixture {
	t.Helper()
	const sandboxes = 100
	const minutes = 1440
	f := newUsageFixture(t)
	tx, err := f.store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range sandboxes {
		id := fmt.Sprintf("%03d", i)
		if _, err := tx.Exec(`INSERT INTO orders(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,key_address,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at)
			VALUES (?,?,?,?,?,?,?,2,4,10,1000,2000,3000,'open',1800000000-90000,1800000000,1800000000-90000)`,
			"ord-"+id, "prov-1", "sbx-"+id, "acc-bulk", "pr-bulk", "key-bulk", ""); err != nil {
			t.Fatal(err)
		}
	}
	if withBacklog {
		itemsJSON := `[{"event_id":"e","window_start":1800000000,"window_end":1800000060,"account_id":"acc-bulk","principal_id":"pr-bulk","key_id":"key-bulk","sku":"cpu","unit":"1000 cpu-seconds","quantity_micros":120000,"rate_micros":1,"amount_micros":630,"provider_micros":630,"provider_id":"prov-1","resource":"sbx"}]`
		if _, err := tx.Exec(`WITH RECURSIVE m(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM m WHERE i < ?)
			INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,principal_id,key_id,micros,items_json,created_at)
			SELECT 'prov-1', o.sandbox_id, 1800000000-m.i*60-86400, 'acc-bulk', 'pr-bulk', 'key-bulk', 630, ?, 1800000000
			FROM orders o, m WHERE o.account_id='acc-bulk'`, minutes-1, itemsJSON); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	plenty := int64(1 << 50)
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-bulk", PrincipalID: "pr-bulk", KeyID: "key-bulk", Serve: true,
		Scopes: []Scope{{Kind: "payer", ID: "acc-bulk", LeftMicros: &plenty}}, RefreshedAt: f.br.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	return f
}

func w2BulkReport(t *testing.T, br *Broker, ws int64) time.Duration {
	t.Helper()
	best := time.Duration(1 << 62)
	for range 10 {
		items := []map[string]any{}
		for i := range 100 {
			id := fmt.Sprintf("%03d", i)
			items = append(items, map[string]any{"sandbox_id": "sbx-" + id, "order_id": "ord-" + id, "account_id": "acc-bulk",
				"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false})
		}
		raw, _ := json.Marshal(map[string]any{"window_start": ws, "window_end": ws + 60, "items": items})
		start := time.Now()
		code, _, _, _, err := br.HandleUsage(context.Background(), "prov-1", raw)
		took := time.Since(start)
		if err != nil || code != 200 {
			t.Fatalf("usage %d %v", code, err)
		}
		best = min(best, took)
	}
	return best
}

func TestW2AReportAndACreateStayWithinTheirBudget(t *testing.T) {
	backlog := w2BulkFixture(t, true)
	free := w2BulkFixture(t, false)
	reportDelta := w2BulkReport(t, backlog.br, 1800000000-120) - w2BulkReport(t, free.br, 1800000000-120)
	if count := backlog.store.QueryCount(); count == 0 {
	}
	t.Logf("a report over a day of waiting charges of a hundred sandboxes takes %v more", reportDelta)
	if reportDelta > 100*time.Millisecond {
		t.Fatalf("a report that names a hundred sandboxes with a day of waiting charges takes %v more", reportDelta)
	}
	cover := func(f *usageFixture) time.Duration {
		verdict := Verdict{AccountID: "acc-bulk", PrincipalID: "pr-bulk", KeyID: "key-bulk", Serve: true,
			Scopes: []Scope{{Kind: "payer", ID: "acc-bulk", LeftMicros: ptrOf(int64(1 << 50))}}}
		start := time.Now()
		for range 10 {
			if res := f.br.scopeCover(context.Background(), "acc-bulk", "ord-new", verdict, 1000, true); res.Err != nil {
				t.Fatal(res.Err)
			}
		}
		return time.Since(start) / 10
	}
	createDelta := cover(backlog) - cover(free)
	t.Logf("the check before a create takes %v more", createDelta)
	if createDelta > 100*time.Millisecond {
		t.Fatalf("the check before a create beside a day of waiting charges takes %v more", createDelta)
	}
}

func ptrOf(v int64) *int64 { return &v }
