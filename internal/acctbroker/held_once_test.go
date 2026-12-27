package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func heldMinuteOf(t *testing.T, f *usageFixture, clock *clockBox, sandbox, order, account, principal, key string) ItemAnswer {
	t.Helper()
	clock.advance(time.Minute)
	ans, _ := w2Report(t, f.br, sandbox, order, account, principal, key, clock.Now().Unix()/60*60-60, 60)
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	return ans
}

func heldDrain(t *testing.T, f *usageFixture, clock *clockBox) {
	t.Helper()
	clock.advance(time.Minute)
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
}

func heldRowsDueAt(t *testing.T, f *usageFixture, limit int64) int64 {
	t.Helper()
	var n int64
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM account_outbox WHERE sent_at=0 AND never_resend=0 AND next_try_at<=?`, limit).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func heldEventIDs(t *testing.T, f *usageFixture, window int64) []string {
	t.Helper()
	var raw []byte
	if err := f.store.db.QueryRow(`SELECT items_json FROM account_outbox WHERE window_start=?`, window).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var items []AccountItem
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.EventID)
	}
	return ids
}

// The scenario of the finding: charges are held past a cap, the operator releases them, and the
// customer has money for the minutes that are left. Nobody is told to stop, and every minute is
// charged once in the end.
func TestAReleaseStopsNobodyWithMoneyAndChargesEachMinuteOnce(t *testing.T) {
	const minute = 630
	f, client, clock, _ := heldFixture(t, 100*minute, 2*minute)
	for m := range 57 {
		if ans := heldMinuteOf(t, f, clock, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1"); ans.Verdict == "stop" {
			t.Fatalf("stopped in minute %d, before the release: %s %s", m, ans.Verdict, ans.Reason)
		}
	}
	client.release()
	client.mu.Lock()
	client.cap = 1 << 40
	client.mu.Unlock()
	for i := range 15 {
		if ans := heldMinuteOf(t, f, clock, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1"); ans.Verdict == "stop" {
			t.Fatalf("stopped %d minutes after the release with money for %d minutes left: %s", i+1, client.moneyOf()/minute, ans.Reason)
		}
	}
	for range 3 {
		heldDrain(t, f, clock)
	}
	if got := waitingOfAll(t, f); got != 0 {
		t.Fatalf("%d micros still wait after the release", got)
	}
	if minutes, micros := chargedDays(t, f, clock); minutes != 72 || micros != 72*minute {
		t.Fatalf("the days hold %d minutes and %d micros, want the 72 that ran, once, and %d", minutes, micros, 72*minute)
	}
}

// While the service holds charges of an account, one minute of them, the oldest, goes out in
// every pass; the others keep their ten minutes.
func TestWhileAnAccountHoldsChargesItsOldestMinuteIsDueEveryPass(t *testing.T) {
	const minute = 630
	f, client, clock, _ := heldFixture(t, 1000*minute, 2*minute)
	for range 12 {
		heldMinuteOf(t, f, clock, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1")
	}
	if got := heldRowsDueAt(t, f, clock.Now().Unix()+31); got != 1 {
		t.Fatalf("%d held minutes are due half a minute after the pass, want only the oldest", got)
	}
	if got := heldRowsDueAt(t, f, clock.Now().Unix()+601); got != 10 {
		t.Fatalf("%d held minutes are due within ten minutes, want all ten", got)
	}
	clock.advance(time.Minute)
	w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", clock.Now().Unix()/60*60-60, 60)
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	windows := client.lastCallWindows()
	oldest := time.Unix(1800000000, 0).Unix() + 2*60
	newest := clock.Now().Unix()/60*60 - 60
	if len(windows) != 2 || windows[0] != oldest || windows[1] != newest {
		t.Fatalf("a pass sent the windows %v, want the oldest held minute %d beside the new minute %d", windows, oldest, newest)
	}
}

// When the operator has begun to release, the account's other held minutes stop counting at once,
// in the same transaction as the answer that says so.
func TestAReleaseMakesTheOtherHeldRowsStopCountingAtOnce(t *testing.T) {
	const minute = 630
	f, client, clock, _ := heldFixture(t, 100*minute, 2*minute)
	for range 12 {
		heldMinuteOf(t, f, clock, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1")
	}
	held := waitingOfAll(t, f)
	if held != 10*minute {
		t.Fatalf("%d micros wait, want ten held minutes", held)
	}
	client.release()
	client.mu.Lock()
	client.cap = 1 << 40
	client.mu.Unlock()
	heldDrain(t, f, clock)
	if got := waitingOfAll(t, f); got != 0 {
		t.Fatalf("%d of %d micros still count against the money after the release was seen", got, held)
	}
	wantKeptSums(t, f.store, "the release")
	for range 3 {
		heldDrain(t, f, clock)
	}
	if got := heldRowsDueAt(t, f, 1<<40); got != 0 {
		t.Fatalf("%d minutes still wait after the release, want them all settled", got)
	}
	wantKeptSums(t, f.store, "the release settled")
}

// A release in part: the minute that the answer calls held again counts again, with what of it
// waits.
func TestAHeldRowAnsweredHeldAgainCountsAgain(t *testing.T) {
	const minute = 630
	f, client, clock, _ := heldFixture(t, 100*minute, 2*minute)
	for range 12 {
		heldMinuteOf(t, f, clock, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1")
	}
	kept := map[string]bool{}
	for _, id := range heldEventIDs(t, f, time.Unix(1800000000, 0).Unix()+4*60) {
		kept[id] = true
	}
	client.releaseBut(kept)
	client.mu.Lock()
	client.cap = 1 << 40
	client.mu.Unlock()
	for range 3 {
		heldDrain(t, f, clock)
	}
	if got := waitingOfAll(t, f); got != minute {
		t.Fatalf("%d micros wait after a release in part, want the one minute that was answered held again (%d)", got, minute)
	}
	wantKeptSums(t, f.store, "a release in part")
	client.release()
	for range 3 {
		heldDrain(t, f, clock)
	}
	if got := waitingOfAll(t, f); got != 0 {
		t.Fatalf("%d micros still wait after the whole backlog was released", got)
	}
}

// A minute of which one item is taken while another is still held: the answer calls an item of
// the row held, so it is not a release, and the account's other held minutes keep counting and
// their turn.
func TestNoReleaseWhileAnItemOfTheRowIsStillHeld(t *testing.T) {
	const minute = 630
	f, client, clock, _ := heldFixture(t, 1000*minute, 0)
	clock.advance(time.Minute)
	_, items := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", clock.Now().Unix()/60*60-60, 60)
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	clock.advance(time.Minute)
	w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", clock.Now().Unix()/60*60-60, 60)
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	before := waitingOfAll(t, f)
	if before != 2*minute {
		t.Fatalf("%d micros wait, want the two held minutes", before)
	}
	ids := heldEventIDs(t, f, time.Unix(1800000000, 0).Unix())
	client.take(ids[0])
	clock.advance(time.Minute)
	w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", clock.Now().Unix()/60*60-60, 60)
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	var taken int64
	for _, it := range items {
		if it.EventID == ids[0] {
			taken = it.AmountMicros
		}
	}
	if after := waitingOfAll(t, f); after != before-taken+minute {
		t.Fatalf("%d micros wait after one item of the held minute was taken, want %d: only the taken item may have come off, the new minute counts as it waits", after, before-taken+minute)
	}
	var due int64
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM account_outbox WHERE sent_at=0 AND next_try_at<=?`, clock.Now().Unix()+300).Scan(&due); err != nil {
		t.Fatal(err)
	}
	if due != 1 {
		t.Fatalf("%d minutes are due within five minutes, want only the oldest held one: the others keep their ten minutes", due)
	}
	wantKeptSums(t, f.store, "one item taken while the others are still held")
}

// The same answer that says the operator has begun to release may hold another of the account's
// minutes again: that one keeps counting, with what of it waits.
func TestARowTheSameAnswerHoldsAgainIsNotReleased(t *testing.T) {
	const minute = 630
	f, client, clock, _ := heldFixture(t, 1000*minute, 0)
	clock.advance(time.Minute)
	w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", clock.Now().Unix()/60*60-60, 60)
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	client.take(heldEventIDs(t, f, time.Unix(1800000000, 0).Unix())...)
	clock.advance(time.Minute)
	w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", clock.Now().Unix()/60*60-60, 60)
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	var held microsRow
	if err := f.store.db.QueryRow(`SELECT micros, next_try_at, item_held FROM account_outbox WHERE window_start=?`, time.Unix(1800000000, 0).Unix()+60).Scan(&held.micros, &held.nextTry, &held.held); err != nil {
		t.Fatal(err)
	}
	if held.held != 1 || held.micros != minute {
		t.Fatalf("the minute the answer held again: %+v, want %d micros still held and counting", held, minute)
	}
	if held.nextTry > clock.Now().Unix()+31 {
		t.Fatalf("the minute the answer held again is due at %d, want the oldest held turn", held.nextTry)
	}
	if got := waitingOfAll(t, f); got != minute {
		t.Fatalf("%d micros wait, want the one minute that was held again", got)
	}
	wantKeptSums(t, f.store, "a release beside a minute held again")
}

type microsRow struct {
	micros, nextTry, held int64
}

// The release of one account's held minutes changes nothing for another account's, also when both
// are paid by the same payer.
func TestTheReleaseOfOneAccountChangesNothingForAnother(t *testing.T) {
	const minute = 630
	f, client, clock, _ := heldFixture(t, 1000*minute, 2*minute)
	client.mu.Lock()
	client.payer = "sponsor-x"
	client.mu.Unlock()
	left := int64(1000 * minute)
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-2", PrincipalID: "pr-2", KeyID: "key-2", Serve: true, PayerID: "sponsor-x",
		Scopes: []Scope{{Kind: "payer", ID: "sponsor-x", LeftMicros: &left}}, RefreshedAt: clock.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	for range 12 {
		heldMinuteOf(t, f, clock, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1")
		heldMinuteOf(t, f, clock, "sbx-2", "ord-2", "acc-2", "pr-2", "key-2")
	}
	sums := waitingSumsOf(t, f.store, `SELECT account_id||'/'||principal_id||'/'||key_id, micros, minutes FROM waiting_sums`)
	if sums["acc-1/pr-1/key-1"] == "" || sums["acc-2/pr-2/key-2"] == "" {
		t.Fatalf("both accounts must have held minutes, the sums say %v", sums)
	}
	client.releaseAccount("acc-1")
	client.mu.Lock()
	client.cap = 1 << 40
	client.mu.Unlock()
	for range 4 {
		heldDrain(t, f, clock)
	}
	client.mu.Lock()
	client.cap = 0
	client.mu.Unlock()
	clock.advance(time.Minute)
	_, probeItems := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", clock.Now().Unix()/60*60-60, 60)
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	var probeSeq int64
	var probeRow microsRow
	if err := f.store.db.QueryRow(`SELECT seq, micros, next_try_at, item_held FROM account_outbox WHERE account_id='acc-1' AND sent_at=0`).Scan(&probeSeq, &probeRow.micros, &probeRow.nextTry, &probeRow.held); err != nil || probeRow.held != 1 {
		t.Fatalf("the probe minute of acc-1 does not wait held: %d (%v)", probeSeq, err)
	}
	acc2Before := waitingSumsOf(t, f.store, `SELECT account_id||'/'||principal_id||'/'||key_id, micros, minutes FROM waiting_sums`)
	firstItem := ""
	for _, it := range probeItems {
		firstItem = it.EventID
		break
	}
	if err := f.store.MarkOutboxOutcomes(context.Background(), []OutboxResult{{Seq: probeSeq, TakenIDs: []string{firstItem}}}, nil, clock.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if got := waitingSumsOf(t, f.store, `SELECT account_id||'/'||principal_id||'/'||key_id, micros, minutes FROM waiting_sums`); got["acc-2/pr-2/key-2"] != acc2Before["acc-2/pr-2/key-2"] {
		t.Fatalf("a release of acc-1 changed acc-2's held minutes: %v before, %v after", acc2Before["acc-2/pr-2/key-2"], got["acc-2/pr-2/key-2"])
	}
	wantKeptSums(t, f.store, "the release of one of two accounts")
}

// Held minutes alone raise no alert that charges wait; they have one of their own. A minute that
// waits beside them without an answer does raise it.
func TestAHeldChargeAloneRaisesNoChargesWaitingAlert(t *testing.T) {
	const minute = 630
	f, client, clock, rec := heldFixture(t, 1<<40, 2*minute)
	for range 3 {
		clock.advance(time.Minute)
		w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", clock.Now().Unix()/60*60-60, 60)
		if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 24 * 60 {
		clock.advance(time.Minute)
		if i%10 == 0 {
			w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", clock.Now().Unix()/60*60-60, 60)
		}
		if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
			t.Fatal(err)
		}
	}
	if waits := rec.ofKind(KindAccountChargesWaiting); len(waits) != 0 {
		t.Fatalf("%d alerts that charges wait while all that waits is held, first: %s", len(waits), waits[0].message)
	}
	client.mu.Lock()
	client.away = true
	client.mu.Unlock()
	clock.advance(time.Minute)
	w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", clock.Now().Unix()/60*60-60, 60)
	for range 20 {
		clock.advance(time.Minute)
		_ = f.br.DrainOutbox(context.Background(), 1000)
	}
	if waits := rec.ofKind(KindAccountChargesWaiting); len(waits) == 0 {
		t.Fatal("a minute that waits without an answer raised no alert beside the held ones")
	}
}

// A database that the release before has written opens, holds and releases.
func TestADatabaseFromBeforeTheHeldColumnOpensHoldsAndReleases(t *testing.T) {
	const minute = 630
	f, client, clock, _ := heldFixture(t, 100*minute, 2*minute)
	var hasColumn bool
	rows, err := f.store.db.Query(`SELECT name FROM pragma_table_info('account_outbox')`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		if name == "item_held" {
			hasColumn = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if hasColumn {
		forgetWaitingSums(t, f.store)
		for _, m := range []string{
			`DROP INDEX IF EXISTS account_outbox_held_due`,
			`ALTER TABLE account_outbox DROP COLUMN item_held`,
		} {
			if _, err := f.store.db.Exec(m); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := f.store.Migrate(); err != nil {
		t.Fatal(err)
	}
	for range 12 {
		heldMinuteOf(t, f, clock, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1")
	}
	client.release()
	client.mu.Lock()
	client.cap = 1 << 40
	client.mu.Unlock()
	for range 3 {
		heldDrain(t, f, clock)
	}
	if got := waitingOfAll(t, f); got != 0 {
		t.Fatalf("%d micros still count against the money after a release on a database from before the column", got)
	}
	wantKeptSums(t, f.store, "the release on an old database")
}

// The answer that says the operator has begun to release is one transaction: killed between any
// two of its statements, nothing of it is left behind.
func TestTheAnswerOfAReleaseIsAllOrNothing(t *testing.T) {
	const minute = 630
	f, client, clock, _ := heldFixture(t, 1000*minute, 2*minute)
	for range 6 {
		heldMinuteOf(t, f, clock, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1")
	}
	oldest := make([]string, 0, 3)
	for _, id := range heldEventIDs(t, f, time.Unix(1800000000, 0).Unix()+2*60) {
		oldest = append(oldest, id)
	}
	client.take(oldest...)
	if _, err := f.store.db.Exec(`CREATE TABLE zz_release_kill(k INTEGER NOT NULL DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`INSERT INTO zz_release_kill(k) VALUES (0)`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.store.db.Exec(`DROP TABLE zz_release_kill`) })
	snapshot := func() string {
		rows, err := f.store.db.Query(`SELECT seq, micros, next_try_at, sent_at, CAST(items_json AS TEXT) FROM account_outbox ORDER BY seq`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out string
		for rows.Next() {
			var seq, micros, next, sent int64
			var items string
			if err := rows.Scan(&seq, &micros, &next, &sent, &items); err != nil {
				t.Fatal(err)
			}
			out += fmt.Sprintf("%d:%d:%d:%d:%s;", seq, micros, next, sent, items)
		}
		return out
	}
	before := snapshot()
	steps := 0
	for k := 1; ; k++ {
		if _, err := f.store.db.Exec(`UPDATE zz_release_kill SET k=0`); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.db.Exec(fmt.Sprintf(`CREATE TRIGGER zz_release_kill_outbox AFTER UPDATE ON account_outbox
			BEGIN
				UPDATE zz_release_kill SET k=k+1;
				SELECT RAISE(ABORT, 'zz killed between the statements of the answer') WHERE (SELECT k FROM zz_release_kill)>=%d;
			END`, k)); err != nil {
			t.Fatal(err)
		}
		clock.advance(11 * time.Minute)
		err := f.br.DrainOutbox(context.Background(), 1000)
		if _, derr := f.store.db.Exec(`DROP TRIGGER zz_release_kill_outbox`); derr != nil {
			t.Fatal(derr)
		}
		if err == nil {
			steps = k - 1
			break
		}
		if !strings.Contains(err.Error(), "zz killed") {
			t.Fatalf("the pass failed for another reason at step %d: %v", k, err)
		}
		if got := snapshot(); got != before {
			t.Fatalf("killed at step %d: the answer was left half-stored, the rows say %s", k, got)
		}
		wantKeptSums(t, f.store, fmt.Sprintf("a kill at step %d", k))
	}
	if steps < 5 {
		t.Fatalf("the kill reached only %d statements of the answer, so it does not test its later writes", steps)
	}
}

// A held backlog of many rows sends one of them in a pass, the oldest, not all of them.
func TestAHeldBacklogOfManyRowsSendsItsOldestMinuteOnly(t *testing.T) {
	f, client, clock, _ := heldFixture(t, 1<<40, 0)
	var hasColumn bool
	if err := f.store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('account_outbox') WHERE name='item_held')`).Scan(&hasColumn); err != nil {
		t.Fatal(err)
	}
	if !hasColumn {
		t.Fatal("the column that marks a held row is not there yet")
	}
	now := clock.Now().Unix()
	if _, err := f.store.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<100000)
		INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,principal_id,key_id,micros,items_json,created_at,next_try_at,item_held)
		SELECT 'prov-1', 'sbx-h-'||i, ?, 'acc-1', 'pr-1', 'key-1', 100,
			'[{"event_id":"e-h-'||i||'","window_start":'||?||',"window_end":'||(?+60)||',"account_id":"acc-1","principal_id":"pr-1","key_id":"key","sku":"cpu","unit":"1000 cpu-seconds","quantity_micros":100,"rate_micros":1,"amount_micros":100,"provider_micros":100,"provider_id":"prov-1","resource":"sbx-h"}]',
			?, ?+600, 1 FROM n`, now-120, now-120, now-120, now-120, now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE account_outbox SET next_try_at=0 WHERE provider_app_id='prov-1' AND sandbox_id='sbx-h-1'`); err != nil {
		t.Fatal(err)
	}
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	if windows := client.lastCallWindows(); len(windows) != 1 {
		t.Fatalf("a pass of a held backlog sent %d minutes, want the oldest one", len(windows))
	}
	if got := heldRowsDueAt(t, f, clock.Now().Unix()+31); got != 1 {
		t.Fatalf("%d of the held backlog are due half a minute after the pass, want the one that went out", got)
	}
	if got := heldRowsDueAt(t, f, clock.Now().Unix()+300); got != 1 {
		t.Fatalf("%d of the held backlog are due within five minutes, want still only the oldest", got)
	}
}

func (a *capAccounts) moneyOf() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.money
}

// What the answer of a release says is stored with it: while the calls that follow come to nothing, the minutes that it
// made due count against nobody's money, and each is charged once when the service is back.
func TestAReleaseIsKeptWhileTheNextCallsFail(t *testing.T) {
	const minute = 630
	f, client, clock, _ := heldFixture(t, 10*minute, 2*minute)
	for range 9 {
		heldMinuteOf(t, f, clock, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1")
	}
	if got := waitingOfAll(t, f); got != 7*minute {
		t.Fatalf("%d micros wait, want the seven minutes past the cap", got)
	}
	client.release()
	client.mu.Lock()
	client.cap = 1 << 40
	client.money = 100 * minute
	client.mu.Unlock()
	heldDrain(t, f, clock)
	client.mu.Lock()
	client.away = true
	client.mu.Unlock()
	clock.advance(time.Minute)
	if err := f.br.DrainOutbox(context.Background(), 1000); err == nil {
		t.Fatal("no call failed: the minutes that the release made due were not sent")
	}
	if got := waitingOfAll(t, f); got != 0 {
		t.Fatalf("%d micros count against the money while the calls fail", got)
	}
	if ans, _ := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", clock.Now().Unix()/60*60-60, 60); ans.Verdict == "stop" {
		t.Fatalf("stopped after the release: %s", ans.Reason)
	}
	client.mu.Lock()
	client.away = false
	client.mu.Unlock()
	for range 3 {
		heldDrain(t, f, clock)
	}
	if minutes, micros := chargedDays(t, f, clock); minutes != 10 || micros != 10*minute {
		t.Fatalf("the days hold %d minutes and %d micros, want ten minutes once and %d", minutes, micros, 10*minute)
	}
	wantKeptSums(t, f.store, "a release with calls that fail behind it")
}

// A row that goes out again after a restore counts in no sum today; a release only means that it
// is due at once.
func TestAReleaseHurriesARestoredHeldRowButCountsItNowhere(t *testing.T) {
	const minute = 630
	f, client, clock, _ := heldFixture(t, 1000*minute, 0)
	clock.advance(time.Minute)
	w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", clock.Now().Unix()/60*60-60, 60)
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	client.mu.Lock()
	client.cap = 1 << 40
	client.mu.Unlock()
	clock.advance(time.Minute)
	w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", clock.Now().Unix()/60*60-60, 60)
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	since := clock.Now().Unix()
	client.forget()
	client.mu.Lock()
	client.cap = 0
	client.mu.Unlock()
	if _, err := f.store.ResendUsage(context.Background(), since); err != nil {
		t.Fatal(err)
	}
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	var resendHeld int64
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM account_outbox WHERE resend=1 AND sent_at=0 AND item_held=1`).Scan(&resendHeld); err != nil || resendHeld != 1 {
		t.Fatalf("the restored minute does not wait held: %d (%v)", resendHeld, err)
	}
	if before := waitingOfAll(t, f); before != minute {
		t.Fatalf("%d micros count as waiting, want only the held minute of the account: the restored minute counts in no sum", before)
	}
	client.release()
	client.mu.Lock()
	client.cap = 1 << 40
	client.mu.Unlock()
	heldDrain(t, f, clock)
	var due, micros int64
	if err := f.store.db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(micros),0) FROM account_outbox WHERE resend=1 AND sent_at=0 AND next_try_at<=?`, clock.Now().Unix()).Scan(&due, &micros); err != nil {
		t.Fatal(err)
	}
	if due != 1 {
		t.Fatal("the restored held minute is not due at once after the release")
	}
	if micros != minute {
		t.Fatalf("the restored minute keeps %d micros, want its %d: it is not the release's to take", micros, minute)
	}
	for range 3 {
		heldDrain(t, f, clock)
	}
	if got := waitingOfAll(t, f); got != 0 {
		t.Fatalf("%d micros wait after the release", got)
	}
	wantKeptSums(t, f.store, "the release of a restored held minute")
}
