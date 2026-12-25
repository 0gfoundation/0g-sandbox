package acctbroker

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

func TestR4FreshVerdictNeedsNoReadWhileTheAccountHangs(t *testing.T) {
	f, _ := r4P3Fixture(t)
	f.br.Accounts = &r4HangingAccounts{inner: f.br.Accounts}
	seed := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: f.br.Now().Unix() - 301}
	if err := f.store.SetTripleVerdict(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	done := make(chan ItemAnswer, 1)
	go func() { done <- r4P3Report(t, f.br, f.br.Now().Unix()-60) }()
	select {
	case a := <-done:
		if a.Verdict != "continue" {
			t.Fatalf("cached serve within the staleness budget answered %s %q, want continue", a.Verdict, a.Reason)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("report handling waited on the account service")
	}
	if calls := f.br.Accounts.(*r4HangingAccounts).calls.Load(); calls != 0 {
		t.Fatalf("report handling read the account service %d times, want 0", calls)
	}
}

func TestR4RecoveredAccountServesAgainAfterTheRefresherRan(t *testing.T) {
	f, now := r4P3Fixture(t)
	seed := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: false, Reason: "over_budget", RefreshedAt: now - 16*60}
	if err := f.store.SetTripleVerdict(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	if a := r4P3Report(t, f.br, now-120); a.Reason != "over_budget" && a.Reason != "account_unreachable" {
		t.Fatalf("stale stop answered %s %q", a.Verdict, a.Reason)
	}
	m := reflect.ValueOf(f.br).MethodByName("RefreshOpenOrderTriples")
	if !m.IsValid() {
		t.Fatal("the broker has no RefreshOpenOrderTriples method")
	}
	if out := m.Call([]reflect.Value{reflect.ValueOf(context.Background())}); len(out) > 0 && !out[0].IsNil() {
		t.Fatalf("RefreshOpenOrderTriples failed: %v", out[0])
	}
	cached, err := f.store.TripleVerdicts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	freshened := false
	for _, tv := range cached {
		if tv.AccountID == "acc-1" && tv.PrincipalID == "pr-1" && tv.KeyID == "key-1" && tv.Serve && tv.RefreshedAt >= now {
			freshened = true
		}
	}
	if !freshened {
		t.Fatal("the refresher did not refresh the open order's triple")
	}
	if a := r4P3Report(t, f.br, now-60); a.Verdict != "continue" {
		t.Fatalf("after the account came back the next report answered %s %q, want continue", a.Verdict, a.Reason)
	}
}

func TestR4AKeyEventReadsThePayersOfOrdersWithThatKey(t *testing.T) {
	f, client := r4P5Fixture(t,
		AccountEvent{KeyID: "0xdead", Type: "key", Reason: "revoked"},
		AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"},
	)
	client.keys["0xwallet-dead"] = Key{AccountID: "acc-9", PrincipalID: "pr-9", KeyID: "0xdead", Products: []string{"sandbox"}}
	now := f.br.Now().Unix()
	seedOrderTriple(t, f, "ord-dead", "prov-1", "sbx-dead", "acc-9", "pr-9", "0xdead", OrderOpen, now)
	if _, err := f.store.db.Exec(`UPDATE orders SET key_address='0xwallet-dead' WHERE id='ord-dead'`); err != nil {
		t.Fatal(err)
	}
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	var usable int64
	if err := f.store.db.QueryRow(`SELECT usable FROM key_states WHERE key_id='0xdead'`).Scan(&usable); err != nil {
		t.Fatalf("the named payer was not read: %v", err)
	}
	if usable != 1 {
		t.Fatalf("the payer of the named key is usable=%d, want 1", usable)
	}
	var serve int64
	if err := f.store.db.QueryRow(`SELECT serve FROM triple_verdicts WHERE account_id='acc-1' AND principal_id='pr-1' AND key_id='key-1'`).Scan(&serve); err != nil {
		t.Fatalf("the verdict event was not applied after the key event: %v", err)
	}
	if serve != 1 {
		t.Fatalf("the refreshed triple serve=%d, want 1", serve)
	}
}

func TestR4VerdictEventWithoutAnAccountIsIgnored(t *testing.T) {
	f, client := r4P5Fixture(t,
		AccountEvent{KeyID: "key-1", Type: "verdict"},
	)
	before := client.verdictCalls.Load()
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if after := client.verdictCalls.Load(); after != before {
		t.Fatalf("a verdict event without an account was re-read: %d calls", after-before)
	}
}

func TestR4AFailedReadDoesNotHoldTheCursorAndIsReadByThePass(t *testing.T) {
	f, client := r4P5Fixture(t,
		AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"},
		AccountEvent{KeyID: "key-1", Type: "key"},
	)
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	client.failVerdict.Store(1)
	t0 := time.Unix(1800000000, 0)
	f.br.Now = func() time.Time { return t0 }
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if place := feedPlace(t, f.store); place != "1" {
		t.Fatalf("a payer that could not be read held the cursor: %q", place)
	}
	before := client.verdictCalls.Load()
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := client.verdictCalls.Load(); got != before {
		t.Fatalf("the second poll re-read a failed payer %d times", got-before)
	}
	client.failVerdict.Store(0)
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	var serve int64
	if err := f.store.db.QueryRow(`SELECT serve FROM triple_verdicts WHERE account_id='acc-1' AND principal_id='pr-1' AND key_id='key-1'`).Scan(&serve); err != nil {
		t.Fatalf("the pass should have stored the verdict: %v", err)
	}
	if len(rec.alerts) != 0 {
		t.Fatalf("a failed read raised alerts: %v", rec.alerts)
	}
}

func TestR4AccountEventRereadsOnlyThatAccountsOpenOrders(t *testing.T) {
	f := newUsageFixture(t)
	fan := &r4FanoutAccount{}
	f.br.Accounts = fan
	now := f.br.Now().Unix()
	seedOrderTriple(t, f, "ord-open", "prov-1", "sbx-open", "acc-1", "pr-1", "key-1", OrderOpen, now)
	seedOrderTriple(t, f, "ord-closed", "prov-1", "sbx-closed", "acc-1", "pr-9", "key-9", OrderClosed, now)
	seedOrderTriple(t, f, "ord-other", "prov-1", "sbx-other", "acc-2", "pr-2", "key-2", OrderOpen, now)
	f.br.Accounts = &r4EventFeed{AccountClient: fan, events: []AccountEvent{{AccountID: "acc-1", Type: "suspension", Reason: "non_payment"}}}
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := [][3]string{{"acc-1", "pr-1", "key-1"}}
	got := fan.calls
	if len(got) != len(want) {
		t.Fatalf("an account-level event re-read %d triples (%v), want only the open orders' triples (%v)", len(got), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("re-read triple %v, want %v", got[i], want[i])
		}
	}
}

func TestR5RefresherPicksTheOldestVerdictsFirstAndBoundsTheBatch(t *testing.T) {
	f := r4P4Fixture(t)
	now := f.br.Now().Unix()
	acct := &r5RecordingAccount{calls: make(chan [3]string, 64)}
	f.br.Accounts = acct
	for i := 0; i < 10; i++ {
		r5SeedOpenTriple(t, f, i, now-30*60+int64(i)*60)
	}
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	read := map[string]bool{}
	for range 8 {
		select {
		case c := <-acct.calls:
			read[c[0]] = true
		case <-time.After(3 * time.Second):
			t.Fatal("the refresher made too few reads")
		}
	}
	select {
	case c := <-acct.calls:
		t.Fatalf("the refresher read more than the batch: %v", c)
	case <-time.After(200 * time.Millisecond):
	}
	if !read["acc-r5a-0"] {
		t.Fatalf("the oldest verdict was not read: %v", read)
	}
	if read["acc-r5a-8"] || read["acc-r5a-9"] {
		t.Fatalf("the refresher read newer verdicts before the oldest: %v", read)
	}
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

func TestR5APayerThatFailsInTheFeedIsReadByTheNextPass(t *testing.T) {
	f, client := r5FeedFixture(t,
		AccountEvent{KeyID: "key-fail", Type: "key"},
		AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"},
	)
	client.keyFails.Store(true)
	now := f.br.Now().Unix()
	seedOrderTriple(t, f, "ord-kf", "prov-1", "sbx-kf", "acc-3", "pr-3", "key-fail", OrderOpen, now)
	if _, err := f.store.db.Exec(`UPDATE orders SET key_address='0xwallet-kf' WHERE id='ord-kf'`); err != nil {
		t.Fatal(err)
	}
	client.keys["0xwallet-kf"] = Key{AccountID: "acc-3", PrincipalID: "pr-3", KeyID: "key-fail", Products: []string{"sandbox"}}
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := client.verdictCalls.Load(); got != 1 {
		t.Fatalf("the healthy event behind the failing one was applied %d times, want 1", got)
	}
	if place := feedPlace(t, f.store); place != "1" {
		t.Fatalf("the cursor did not advance past the failing event: %q", place)
	}
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	client.keyFails.Store(false)
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	var usable int64
	if err := f.store.db.QueryRow(`SELECT usable FROM key_states WHERE key_id='key-fail'`).Scan(&usable); err != nil {
		t.Fatalf("the pass did not read the failing payer: %v", err)
	}
	if usable != 1 {
		t.Fatalf("the failing payer is usable=%d, want 1", usable)
	}
}

func TestR5PrincipalEventRereadsThatPrincipalsTriples(t *testing.T) {
	f, _ := r5FeedFixture(t,
		AccountEvent{PrincipalID: "pr-1", Type: "principal"},
	)
	now := f.br.Now().Unix()
	seedOrderTriple(t, f, "ord-r5b-1", "prov-1", "sbx-r5b-1", "acc-1", "pr-1", "key-1", OrderOpen, now)
	seedOrderTriple(t, f, "ord-r5b-2", "prov-1", "sbx-r5b-2", "acc-2", "pr-2", "key-2", OrderOpen, now)
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: false, Reason: "old", RefreshedAt: now - 30*60}); err != nil {
		t.Fatal(err)
	}
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	cached, err := f.store.TripleVerdicts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	refreshed := false
	for _, tv := range cached {
		if tv.PrincipalID != "pr-1" {
			continue
		}
		if tv.Serve && tv.RefreshedAt >= now {
			refreshed = true
		}
	}
	if !refreshed {
		t.Fatal("a principal event did not re-read that principal's triples")
	}
}

func TestR5IdempotencyConflictAlertsThroughTheAlerter(t *testing.T) {
	f := r4P4Fixture(t)
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.report(t, nil)
	f.report(t, func(body map[string]any) {
		body["items"].([]map[string]any)[0]["run_secs"] = 10
	})
	n := 0
	for _, a := range rec.alerts {
		if a.kind == alert.Kind("idempotency_conflict") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("a repeat window with different numbers raised %d idempotency_conflict alerts, want 1", n)
	}
}

func TestR7bRefresherDoesNotStarveHealthyTriples(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenSQLite(dir + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	failKeys := map[string]bool{}
	for i := 0; i < 500; i++ {
		accountID := fmt.Sprintf("acc-%03d", i)
		keyID := fmt.Sprintf("key-%03d", i)
		if i < 8 {
			failKeys[keyID] = true
		}
		order := &Order{ID: fmt.Sprintf("ord-%03d", i), ProviderAppID: "prov-1", SandboxID: fmt.Sprintf("sbx-%03d", i),
			AccountID: accountID, PrincipalID: "pr-1", KeyID: keyID,
			CPU: 1, MemGB: 1, DiskGB: 1, State: OrderOpen,
			CreatedAt: 1700000000, UpdatedAt: 1700000000, OpenedAt: 1700000000}
		if err := store.CreateOrder(context.Background(), order); err != nil {
			t.Fatal(err)
		}
		if err := store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: accountID,
			PrincipalID: "pr-1", KeyID: keyID, Serve: true, RefreshedAt: 1700000000}); err != nil {
			t.Fatal(err)
		}
	}
	c := &clockBox{t: time.Unix(1700000000+600, 0)}
	br := &Broker{Store: store,
		AppID:    "broker-1",
		Accounts: &r7bVerdictAccount{failKeys: failKeys},
		Now:      c.Now}
	for pass := 0; pass < 6; pass++ {
		if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
			t.Fatal(err)
		}
		c.advance(time.Minute)
	}
	tv, err := store.TripleVerdicts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cutoff := c.Now().Add(-5 * time.Minute).Unix()
	stale := []string{}
	for _, v := range tv {
		if failKeys[v.KeyID] {
			continue
		}
		if v.RefreshedAt < cutoff {
			stale = append(stale, fmt.Sprintf("%s@%d", v.KeyID, v.RefreshedAt))
		}
	}
	if len(stale) > 0 {
		t.Fatalf("%d healthy triples were not re-read within 5 minutes: %v", len(stale), stale[:5])
	}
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

func (a *l1Accounts) resetCalls() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.perCall = nil
}

func TestL1BSixAccountsThatHangDoNotHoldUpTheSeventh(t *testing.T) {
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
		tried := map[string]int{}
		for _, call := range svc.calls() {
			tried[call[0].AccountID]++
		}
		for _, acc := range accounts {
			if tried[acc] != 1 {
				t.Fatalf("pass %d called %s %d times, want once: %v", pass, acc, tried[acc], tried)
			}
		}
	}
}

func TestL1HFailedAccountsTakeTurns(t *testing.T) {
	oldCall := reportCallTimeout
	reportCallTimeout = 40 * time.Millisecond
	t.Cleanup(func() { reportCallTimeout = oldCall })
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	accounts := []string{"acc-1", "acc-2", "acc-3", "acc-4", "acc-5", "acc-6"}
	svc := l1Service(clock)
	store, br := l1Broker(t, accounts, svc, alert.Nop{}, clock)
	br.ReportCallsAtOnce = 2
	for _, acc := range accounts {
		svc.hang[acc] = true
	}
	l1ReportMinute(t, br, now-60, accounts...)
	pass := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_ = br.DrainOutbox(ctx, 100)
	}
	tried := map[string]bool{}
	for i := 0; i < 40 && len(tried) < len(accounts); i++ {
		pass()
		for _, call := range svc.calls() {
			tried[call[0].AccountID] = true
		}
	}
	if len(tried) != len(accounts) {
		t.Fatalf("%d of %d accounts were ever tried: %v", len(tried), len(accounts), tried)
	}
	svc.mu.Lock()
	for _, acc := range accounts[3:] {
		svc.hang[acc] = false
	}
	svc.mu.Unlock()
	waiting := func() (n int) {
		for _, acc := range accounts[3:] {
			n += l1Pending(t, store, acc)
		}
		return n
	}
	for i := 0; i < 40 && waiting() > 0; i++ {
		pass()
	}
	if got := waiting(); got != 0 {
		t.Fatalf("three accounts answer again and wait behind the three that hang: %d minutes", got)
	}
}

func TestL1JAPassThatEndsIsNotTheAccountsFailure(t *testing.T) {
	oldCall := reportCallTimeout
	reportCallTimeout = time.Hour
	t.Cleanup(func() { reportCallTimeout = oldCall })
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	svc := l1Service(clock)
	store, br := l1Broker(t, []string{"acc-1"}, svc, alert.Nop{}, clock)
	l1ReportMinute(t, br, now-120, "acc-1")
	l1ReportMinute(t, br, now-60, "acc-1")
	svc.hang["acc-1"] = true
	if err := l1PassUntilTheFirstCall(br, svc); err == nil {
		t.Fatal("the pass should end while the call hangs")
	}
	if turn := br.reportTurns["acc-1"]; turn.failing || turn.lastCall != 0 || turn.maxItems != 0 {
		t.Fatalf("an account cut off by the end of the pass lost its place: %+v", turn)
	}
	svc.mu.Lock()
	svc.hang["acc-1"] = false
	svc.mu.Unlock()
	svc.resetCalls()
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if calls := svc.calls(); len(calls) != 1 || l1Pending(t, store, "acc-1") != 0 {
		t.Fatalf("%d calls for the two minutes, want 1", len(calls))
	}
}
