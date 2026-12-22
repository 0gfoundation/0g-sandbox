package acctbroker

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func l2Fixture(t *testing.T, now func() time.Time) (*SQLiteStore, *Broker, *l1Accounts) {
	t.Helper()
	svc := l1Service(now)
	store, br := l1Broker(t, []string{"acc-1"}, svc, alert.Nop{}, now)
	return store, br, svc
}

func l2BilledBySKU(items []AccountItem) map[string]AccountItem {
	out := map[string]AccountItem{}
	for _, it := range items {
		out[it.SKU] = it
	}
	return out
}

func TestL2APartiallyRefusedMinuteKeepsItsAppliedItems(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	defer zap.ReplaceGlobals(zap.New(core))()
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	store, br, svc := l2Fixture(t, clock)
	partial := l2BilledBySKU(l1ReportMinute(t, br, now-120, "acc-1"))
	disk := partial["sandbox.disk"]
	var newer int64
	for _, it := range l1ReportMinute(t, br, now-60, "acc-1") {
		newer += it.AmountMicros
	}
	svc.reject[disk.EventID] = true
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	var charged int64
	var refusedRaw []byte
	if err := store.db.QueryRow(`SELECT charged, refused_items FROM usage_windows
		WHERE sandbox_id='sbx-acc-1' AND window_start=?`, now-120).Scan(&charged, &refusedRaw); err != nil {
		t.Fatal(err)
	}
	if charged != 1 {
		t.Fatalf("a minute with two applied items stayed uncharged: charged=%d", charged)
	}
	var refused []string
	if err := json.Unmarshal(refusedRaw, &refused); err != nil {
		t.Fatalf("refused_items is not a json list: %v", err)
	}
	if len(refused) != 1 || refused[0] != disk.EventID {
		t.Fatalf("refused_items = %v, want the disk event", refused)
	}
	var sentAt, neverResend int64
	if err := store.db.QueryRow(`SELECT sent_at, never_resend FROM account_outbox
		WHERE sandbox_id='sbx-acc-1' AND window_start=?`, now-120).Scan(&sentAt, &neverResend); err != nil {
		t.Fatal(err)
	}
	if sentAt == 0 || neverResend != 1 {
		t.Fatalf("outbox row sent_at=%d never_resend=%d, want sent and never re-sent", sentAt, neverResend)
	}
	lines := logs.FilterMessage("usage charged").All()
	if len(lines) != 1 {
		t.Fatalf("%d usage-charged lines, want 1", len(lines))
	}
	line := lines[0].ContextMap()
	wantMicros := newer
	for _, sku := range [2]string{"sandbox.cpu", "sandbox.mem"} {
		wantMicros += partial[sku].AmountMicros
	}
	if line["windows"] != int64(2) || line["micros"] != wantMicros {
		t.Fatalf("charged line windows=%v micros=%v, want 2 and %d (the refused item not counted)",
			line["windows"], line["micros"], wantMicros)
	}
	dayExpected := int64(0)
	for _, sku := range [2]string{"sandbox.cpu", "sandbox.mem"} {
		dayExpected += partial[sku].AmountMicros
	}
	now += 31 * 86400
	if err := br.CleanOldRows(context.Background()); err != nil {
		t.Fatal(err)
	}
	var minutes, accountMicros, providerMicros int64
	if err := store.db.QueryRow(`SELECT minutes, account_micros, provider_micros FROM usage_days
		WHERE account_id='acc-1'`).Scan(&minutes, &accountMicros, &providerMicros); err != nil {
		t.Fatal(err)
	}
	if minutes != 1 || accountMicros != dayExpected || providerMicros != dayExpected {
		t.Fatalf("the day holds minutes=%d account=%d provider=%d, want 1/%d/%d: only the applied items",
			minutes, accountMicros, providerMicros, dayExpected, dayExpected)
	}
}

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
