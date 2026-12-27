package acctbroker

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"math/rand"
	"net/http"
	"path/filepath"
	"testing/synctest"
)

func TestL2BFullyRefusedMinuteStaysUncharged(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	defer zap.ReplaceGlobals(zap.New(core))()
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	store, br, svc := l2Fixture(t, clock)
	items := l1ReportMinute(t, br, now-60, "acc-1")
	for _, it := range items {
		svc.reject[it.EventID] = true
	}
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	var charged int64
	var refusedRaw []byte
	if err := store.db.QueryRow(`SELECT charged, refused_items FROM usage_windows
		WHERE sandbox_id='sbx-acc-1' AND window_start=?`, now-60).Scan(&charged, &refusedRaw); err != nil {
		t.Fatal(err)
	}
	if charged != 0 {
		t.Fatalf("a minute whose every item was refused counts as charged: %d", charged)
	}
	var neverResend int64
	if err := store.db.QueryRow(`SELECT never_resend FROM account_outbox
		WHERE sandbox_id='sbx-acc-1' AND window_start=?`, now-60).Scan(&neverResend); err != nil {
		t.Fatal(err)
	}
	if neverResend != 1 {
		t.Fatal("a fully refused window lost its never_resend mark")
	}
	if n := logs.FilterMessage("usage charged").Len(); n != 0 {
		t.Fatalf("a fully refused window was logged as charged: %v", logs.FilterMessage("usage charged").All())
	}
	now += 31 * 86400
	if err := br.CleanOldRows(context.Background()); err != nil {
		t.Fatal(err)
	}
	var rows int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM usage_days`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("a fully refused minute reached its day: %d rows", rows)
	}
}

func TestL3AMinuteNamingAnotherAccountIsNotBilled(t *testing.T) {
	f := newUsageFixture(t)
	windowStart := int64(1800000000/60*60) - 60
	body := map[string]any{"window_start": windowStart, "window_end": windowStart + 60,
		"items": []map[string]any{{
			"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-2",
			"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false,
		}}}
	raw, _ := json.Marshal(body)
	code, _, answers, billed, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	if ans, ok := answers["sbx-1"]; !ok || ans.Verdict != "stop" || ans.Reason != "unknown_order" {
		t.Fatalf("answer = %+v, want stop/unknown_order", answers)
	}
	if len(billed) != 0 {
		t.Fatalf("a minute naming another account was billed: %+v", billed)
	}
	pending, err := f.store.PendingOutbox(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("a minute naming another account reached the outbox: %d", len(pending))
	}
}

func TestM1AMinuteThatSpoilsItsCallCostsOnlyItself(t *testing.T) {
	for _, end := range []m1End{m1Fails, m1Hangs} {
		acc := &m1Account{id: "acc", sandboxes: 3, call: m1Always(300 * time.Millisecond), spoilt: []int{10, 40, 95}, spoiltBy: end}
		svc := m1Run(t, 240, 0, []*m1Account{acc})
		if got, want := svc.charged["acc"]+3*svc.waiting["acc"], 240*9; got < want {
			t.Errorf("a call that %s with one minute: %d items charged or waiting, want %d", end, got, want)
		}
		if got := svc.waiting["acc"]; got > 3*3+3 {
			t.Errorf("a call that %s with one minute: %d minutes wait, want the nine of the three bad minutes", end, got)
		}
	}
}

func TestM7AMinuteWithoutAnOutcomeIsSentOnceAPass(t *testing.T) {
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	svc := l1Service(clock)
	store, br := l1Broker(t, []string{"acc-1"}, svc, alert.Nop{}, clock)
	br.ReportItemsPerCall = 3
	for m := int64(4); m >= 1; m-- {
		for _, it := range l1ReportMinute(t, br, now-m*60, "acc-1") {
			if m >= 3 {
				svc.drop[it.EventID] = true
			}
		}
	}
	ctx, cancel := l1PassCtx()
	defer cancel()
	if err := br.DrainOutbox(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if got := len(svc.calls()); got != 4 {
		t.Fatalf("%d calls for four minutes of three items, want 4", got)
	}
	if got := l1Pending(t, store, "acc-1"); got != 2 {
		t.Fatalf("%d minutes wait, want the two without an outcome", got)
	}
}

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

func TestM14MinutesThatAreTooOldGoLastAndStillGetTheirAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, store := k1OpenStore(t)
		defer store.Close()
		var order []string
		accounts := []*m1Account{}
		for _, id := range []string{"both", "fresh", "old"} {
			accounts = append(accounts, &m1Account{id: id, sandboxes: 1, from: -1000, call: func(_, items int) (time.Duration, m1End) {
				order = append(order, fmt.Sprint(id, " ", items/3))
				return time.Second, m1Answers
			}})
		}
		svc := m1NewService(accounts...)
		start := svc.start.Unix()
		m1AddMinute(t, store, -70, start, accounts[:1])
		m1AddMinute(t, store, -90, start, []*m1Account{accounts[0], accounts[2]})
		m1AddMinute(t, store, -2, start, accounts[:1])
		m1AddMinute(t, store, -5, start, accounts[:2])
		m1AddMinute(t, store, -60, start, accounts[1:2])
		time.Sleep(40 * time.Second) // that minute has twenty seconds left of its hour: it goes last, and is taken
		br := m13Broker(t, store, svc)
		br.ReportCallsAtOnce = 2
		if err := br.DrainOutbox(context.Background(), 1000); err != nil {
			t.Fatal(err)
		}
		slices.Sort(order[:2])
		slices.Sort(order[2:])
		if got := strings.Join(order, ", "); got != "both 2, fresh 1, both 2, fresh 1, old 1" {
			t.Fatalf("the calls were %s", got)
		}
		for _, a := range accounts {
			if got := l1Pending(t, store, a.id); got != 0 {
				t.Errorf("%s: %d minutes got no answer", a.id, got)
			}
		}
		if svc.charged["both"] != 6 || svc.refused["both"] != 6 || svc.refused["old"] != 3 || svc.charged["fresh"] != 6 {
			t.Fatalf("charged %v, refused %v", svc.charged, svc.refused)
		}
	})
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
			SKU:            "cpu",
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

func TestM15AnAccountsMinutesComeInTheirOrder(t *testing.T) {
	_, store := k1OpenStore(t)
	defer store.Close()
	// The provider's report of minute 2 came first.
	for i, minute := range []int64{2, 1, 4, 1, 3} {
		k1InsertWindow(t, store, "prov-1", fmt.Sprintf("sbx-%d", i), "acc", minute*60, k1Pending, [][2]int64{{1, 1}}, false)
	}
	k1InsertWindow(t, store, "prov-1", "sbx-9", "other", 9*60, k1Pending, [][2]int64{{1, 1}}, false)
	read := func(after OutboxPlace, before int64, limit int) (got string, last OutboxPlace) {
		rows, err := store.PendingOutboxForAccount(context.Background(), "acc", after, before, 1<<62, limit)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			got += fmt.Sprintf(" %d/%s", row.WindowStart/60, row.SandboxID)
			last = OutboxPlace{WindowStart: row.WindowStart, Seq: row.Seq}
		}
		return got, last
	}
	first, place := read(OutboxPlace{}, math.MaxInt64, 1)
	rest, _ := read(place, math.MaxInt64, 10)
	early, _ := read(OutboxPlace{}, 180, 10)
	late, _ := read(OutboxPlace{WindowStart: 180 - 1, Seq: math.MaxInt64}, math.MaxInt64, 10)
	for _, c := range [][2]string{{first, " 1/sbx-1"}, {rest, " 1/sbx-3 2/sbx-0 3/sbx-4 4/sbx-2"}, {early, " 1/sbx-1 1/sbx-3 2/sbx-0"}, {late, " 3/sbx-4 4/sbx-2"}} {
		if c[0] != c[1] {
			t.Errorf("read%s, want%s", c[0], c[1])
		}
	}
}

func TestR4VerdictADayOldStopsWithAccountUnreachable(t *testing.T) {
	f, now := r4P3Fixture(t)
	f.br.Accounts.(*stubAccount).failFor.Store(1)
	seed := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now - 86400 - 60}
	if err := f.store.SetTripleVerdict(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	a := r4P3Report(t, f.br, now-60)
	if a.Verdict != "stop" || a.Reason != "account_unreachable" {
		t.Fatalf("a day old cached verdict answered %s %q, want stop account_unreachable", a.Verdict, a.Reason)
	}
	if still := (TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now - 86400 + 60}); still.Serve {
		if err := f.store.SetTripleVerdict(context.Background(), still); err != nil {
			t.Fatal(err)
		}
		fresh := r4P3Report(t, f.br, now-60)
		if fresh.Verdict != "continue" {
			t.Fatalf("23 h 59 min old cached verdict answered %s %q, want continue", fresh.Verdict, fresh.Reason)
		}
	}
}

func TestR5BogusOrderIdEverySixthMinuteDoesNotResetTheStopCap(t *testing.T) {
	f := r4P4Fixture(t)
	base := int64(1799996400)
	r4P4StopFrom(t, f, f.br.Now().Unix())
	billed := int64(0)
	for i := 0; i < 60; i++ {
		w := base + 60*int64(i)
		order := "ord-1"
		if w%360 == 300 {
			order = "ord-not-mine"
		}
		billed += r5CpuWindows(r5ReportWindow(t, f.br, w, order, "acc-1", 60, 2))
	}
	// The two that had begun when it was told, three, a bogus one that counts, one more.
	if billed != 6 {
		t.Fatalf("an hour of alternating bogus windows billed %d windows of run time, want 6", billed)
	}
}

func TestR5RefresherBackoffCapsAtFiveMinutes(t *testing.T) {
	var rb refreshBackoff
	k := "key-1"
	t0 := time.Unix(1800000000, 0)
	for _, want := range []time.Duration{1, 2, 4, 5, 5, 5} {
		rb.record(k, true, "", t0)
		if rb.due(k, false, t0.Add(want*time.Minute-time.Millisecond)) || !rb.due(k, false, t0.Add(want*time.Minute)) {
			t.Fatalf("the back-off does not end after %d minutes", want)
		}
		if !rb.due(k, true, t0.Add(time.Millisecond)) {
			t.Fatal("a marked key waits for its back-off")
		}
	}
	rb.record(k, false, "", t0)
	if !rb.due(k, false, t0) {
		t.Fatal("a key that was read well still waits")
	}
}

func (a *ar5Accounts) expectedLocked() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.expected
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

func TestK1KeyBudgetSpendsOnlyThatKey(t *testing.T) {
	f := newK1Fixture(t)
	w1 := int64(1800000000 - 120)
	answers := f.report(t, w1, "key-1", "key-2", "key-3")
	for _, k := range []string{"key-1", "key-2", "key-3"} {
		if answers["sbx-"+k].Verdict != "continue" {
			t.Fatalf("window 1 sbx-%s = %+v", k, answers["sbx-"+k])
		}
	}
	f.setVerdict("key-1", Verdict{Serve: false, Reason: "over_budget"})
	f.acct.push(AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict", Reason: "over_budget"})
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	answers = f.report(t, 1800000000-60, "key-1", "key-2", "key-3")
	if answers["sbx-key-1"].Verdict != "stop" || answers["sbx-key-1"].Reason != "over_budget" {
		t.Fatalf("key-1 = %+v", answers["sbx-key-1"])
	}
	if answers["sbx-key-2"].Verdict != "continue" {
		t.Fatalf("key-2 stopped by another key's budget: %+v", answers["sbx-key-2"])
	}
	if answers["sbx-key-3"].Verdict != "continue" {
		t.Fatalf("key-3 stopped by another key's budget: %+v", answers["sbx-key-3"])
	}
}

func TestL1KARefusedItemNamesItsAccount(t *testing.T) {
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	svc := l1Service(clock)
	alerter := &l1Alerter{}
	_, br := l1Broker(t, []string{"acc-1", "acc-2"}, svc, alerter, clock)
	for _, it := range l1ReportMinute(t, br, now-60, "acc-1", "acc-2") {
		if it.SKU == "disk" {
			svc.reject[it.EventID] = true
		}
	}
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	named := map[any]bool{}
	for _, e := range alerter.ofKind(alert.KindAccountItemRejected) {
		named[e.Details["account"]] = true
	}
	if !named["acc-1"] || !named["acc-2"] {
		t.Fatalf("the alerts name the accounts %v, want acc-1 and acc-2", named)
	}
}

func TestL2COldDatabaseGetsTheRefusedItemsColumn(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/old.db"
	store, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO usage_windows
		(provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at,charged)
		VALUES ('prov-1','sbx-1',1,'{}','{}','[]',1,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO account_outbox
		(provider_app_id,sandbox_id,window_start,account_id,items_json,created_at,sent_at)
		VALUES ('prov-1','sbx-1',1,'acc-1','[]',1,2)`); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`ALTER TABLE usage_windows DROP COLUMN refused_items`,
		`ALTER TABLE usage_windows DROP COLUMN charged`,
	} {
		if _, err := store.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	reopen := func() {
		t.Helper()
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		var err error
		if store, err = OpenSQLite(path); err != nil {
			t.Fatal(err)
		}
		if err := store.Migrate(); err != nil {
			t.Fatalf("the database does not open: %v", err)
		}
	}
	reopen()
	var refused []byte
	var charged int64
	if err := store.db.QueryRow(`SELECT refused_items, charged FROM usage_windows WHERE sandbox_id='sbx-1'`).Scan(&refused, &charged); err != nil {
		t.Fatal(err)
	}
	if string(refused) != "[]" || charged != 1 {
		t.Fatalf("after the update: refused_items=%s charged=%d, want [] and the charge kept", refused, charged)
	}
	if _, err := store.db.Exec(`UPDATE usage_windows SET refused_items='["x"]' WHERE sandbox_id='sbx-1'`); err != nil {
		t.Fatal(err)
	}
	reopen()
	if err := store.db.QueryRow(`SELECT refused_items FROM usage_windows WHERE sandbox_id='sbx-1'`).Scan(&refused); err != nil {
		t.Fatal(err)
	}
	if string(refused) != `["x"]` {
		t.Fatalf("a second start rewrote the refused items: %s", refused)
	}
}

func TestAR4RunningHourlyCountsOnlyWhatIsNotAtRest(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	now := f.br.Now().Unix()
	running := ar4OpenOrder("ord-run", "prov-1", "sbx-run")
	running.StartedAt = now - 600
	atRest := ar4OpenOrder("ord-rest", "prov-1", "sbx-rest")
	atRest.StartedAt = now - 7000
	for _, o := range []*Order{running, atRest} {
		if err := f.store.CreateOrder(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.InsertUsageWindow(context.Background(), "prov-1", "sbx-run", now-60,
		[]byte(`{}`), nil, []byte(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE usage_windows SET run_secs=60 WHERE sandbox_id='sbx-run'`); err != nil {
		t.Fatal(err)
	}
	if err := f.store.InsertUsageWindow(context.Background(), "prov-1", "sbx-rest", now-60,
		[]byte(`{}`), nil, []byte(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE usage_windows SET run_secs=0 WHERE sandbox_id='sbx-rest'`); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now}); err != nil {
		t.Fatal(err)
	}
	f.br.ProviderGateway = &ar4Gateway{}
	code, parsed := ar4Get(t, f)
	if code != http.StatusOK {
		t.Fatalf("account view: code %d body %v", code, parsed)
	}
	hourly := appauth.HourlyCost(2, 4, 10, &appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100})
	if parsed["running_hourly_micros"] != float64(hourly) {
		t.Fatalf("running = %v, want %d", parsed["running_hourly_micros"], hourly)
	}
	if parsed["open_orders"] != float64(2) {
		t.Fatalf("open orders = %v", parsed["open_orders"])
	}
}

func TestAR4LeftIsNullWithoutARemainder(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1"}}}
	code, parsed := ar4Get(t, f)
	if code != http.StatusOK {
		t.Fatalf("account view: code %d", code)
	}
	if parsed["left_micros"] != nil {
		t.Fatalf("left = %v", parsed["left_micros"])
	}
}
