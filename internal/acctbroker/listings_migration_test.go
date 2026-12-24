package acctbroker

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

var oldMigrations = []string{
	`CREATE TABLE IF NOT EXISTS listings (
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
		updated_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS listing_nonces (
		nonce TEXT PRIMARY KEY,
		expires_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS orders (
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
		stop_count INTEGER NOT NULL DEFAULT 0,
		started_at INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS orders_provider_sandbox ON orders(provider_app_id, sandbox_id) WHERE sandbox_id != ''`,
	`CREATE INDEX IF NOT EXISTS orders_sandbox_reuse ON orders(sandbox_id) WHERE sandbox_id != ''`,
	`CREATE INDEX IF NOT EXISTS orders_account ON orders(account_id, state)`,
	`CREATE TABLE IF NOT EXISTS usage_windows (
		provider_app_id TEXT NOT NULL,
		sandbox_id TEXT NOT NULL,
		window_start INTEGER NOT NULL,
		item_json BLOB NOT NULL,
		amounts_json BLOB,
		answer_json BLOB NOT NULL,
		account_items BLOB NOT NULL DEFAULT '[]',
		sent_at INTEGER NOT NULL DEFAULT 0,
		attempts INTEGER NOT NULL DEFAULT 0,
		received_at INTEGER NOT NULL,
		answered_stop INTEGER NOT NULL DEFAULT 0,
		run_secs INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (provider_app_id, sandbox_id, window_start)
	)`,
	`ALTER TABLE usage_windows ADD COLUMN answered_stop INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE usage_windows ADD COLUMN run_secs INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE usage_windows ADD COLUMN stop_capped INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE usage_windows ADD COLUMN item_closed INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE orders ADD COLUMN started_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN refresh_note TEXT NOT NULL DEFAULT ''`,
	`CREATE TABLE IF NOT EXISTS feed_state (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		cursor TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE IF NOT EXISTS account_outbox (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		provider_app_id TEXT NOT NULL,
		sandbox_id TEXT NOT NULL,
		window_start INTEGER NOT NULL,
		account_id TEXT NOT NULL DEFAULT '',
		items_json BLOB NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		sent_at INTEGER NOT NULL DEFAULT 0,
		never_resend INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		UNIQUE (provider_app_id, sandbox_id, window_start)
	)`,
	`CREATE TABLE IF NOT EXISTS user_nonces (
		nonce TEXT PRIMARY KEY,
		expires_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS app_nonces (
		nonce TEXT PRIMARY KEY,
		expires_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS placing_forwards (
		order_id TEXT PRIMARY KEY,
		provider_app_id TEXT NOT NULL,
		forward_body BLOB NOT NULL,
		payload BLOB NOT NULL,
		updated_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS triple_verdicts (
		account_id TEXT NOT NULL,
		principal_id TEXT NOT NULL,
		key_id TEXT NOT NULL,
		serve INTEGER NOT NULL,
		reason TEXT NOT NULL DEFAULT '',
		refreshed_at INTEGER NOT NULL,
		PRIMARY KEY (account_id, principal_id, key_id)
	)`,
	`CREATE TABLE IF NOT EXISTS key_states (
		key_id TEXT PRIMARY KEY,
		usable INTEGER NOT NULL,
		refreshed_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS order_work_claims (
		order_id TEXT PRIMARY KEY,
		held_until INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS provider_snapshots (
		provider_app_id TEXT NOT NULL,
		name TEXT NOT NULL,
		cpu INTEGER NOT NULL,
		mem_gb INTEGER NOT NULL,
		disk_gb INTEGER NOT NULL,
		PRIMARY KEY (provider_app_id, name)
	)`,
	`CREATE TABLE IF NOT EXISTS provider_deletes (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		order_id TEXT NOT NULL,
		provider_app_id TEXT NOT NULL,
		sandbox_id TEXT NOT NULL DEFAULT '',
		payload BLOB NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		next_try_at INTEGER NOT NULL,
		done INTEGER NOT NULL DEFAULT 0,
		alerted INTEGER NOT NULL DEFAULT 0,
		UNIQUE (order_id, provider_app_id, sandbox_id)
	)`,
	// These tables keep every minute, order and delete: without an index each
	// report and each pass would read the whole history.
	`CREATE INDEX IF NOT EXISTS usage_windows_minute ON usage_windows(provider_app_id, window_start)`,
	`CREATE INDEX IF NOT EXISTS usage_windows_cleanable ON usage_windows(provider_app_id, window_start) WHERE item_closed=0`,
	`CREATE INDEX IF NOT EXISTS usage_windows_item_closed ON usage_windows(provider_app_id, sandbox_id) WHERE item_closed=1`,
	`DROP INDEX IF EXISTS account_outbox_pending`,
	`CREATE INDEX IF NOT EXISTS account_outbox_waiting ON account_outbox(account_id, window_start, seq) WHERE sent_at=0 AND never_resend=0`,
	`CREATE INDEX IF NOT EXISTS orders_state ON orders(state, provider_app_id)`,
	`CREATE INDEX IF NOT EXISTS provider_deletes_due ON provider_deletes(next_try_at) WHERE done=0 AND alerted=0`,
	`CREATE TABLE IF NOT EXISTS usage_days (
		provider_app_id TEXT NOT NULL,
		account_id TEXT NOT NULL,
		day TEXT NOT NULL,
		minutes INTEGER NOT NULL DEFAULT 0,
		account_micros INTEGER NOT NULL DEFAULT 0,
		provider_micros INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (provider_app_id, account_id, day)
	)`,
	`CREATE INDEX IF NOT EXISTS account_outbox_sent_age ON account_outbox(sent_at) WHERE sent_at>0`,
	`CREATE INDEX IF NOT EXISTS account_outbox_refused_age ON account_outbox(created_at) WHERE never_resend=1`,
	`CREATE TABLE IF NOT EXISTS provider_decisions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		app_id TEXT NOT NULL,
		at INTEGER NOT NULL,
		by TEXT NOT NULL,
		action TEXT NOT NULL,
		reason TEXT NOT NULL,
		owner TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS provider_decisions_app ON provider_decisions(app_id, id)`,
	`CREATE TABLE IF NOT EXISTS grants (
		owner TEXT NOT NULL,
		grantee TEXT NOT NULL,
		app_id TEXT NOT NULL DEFAULT '',
		actions TEXT NOT NULL DEFAULT '',
		valid_until INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (owner, grantee)
	) WITHOUT ROWID`,
	`ALTER TABLE orders ADD COLUMN ordered_by TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE orders ADD COLUMN ordered_by_app TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE orders ADD COLUMN for_key TEXT NOT NULL DEFAULT ''`,
	`CREATE INDEX IF NOT EXISTS orders_by_orderer ON orders(ordered_by, sandbox_id) WHERE ordered_by != ''`,
	`CREATE INDEX IF NOT EXISTS orders_for_key ON orders(ordered_by, for_key, state) WHERE ordered_by != ''`,
	`CREATE INDEX IF NOT EXISTS grants_grantee ON grants(grantee)`,
	`ALTER TABLE orders ADD COLUMN stop_asked_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE orders ADD COLUMN stop_reason TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE orders ADD COLUMN stop_confirmed_at INTEGER NOT NULL DEFAULT 0`,
	`CREATE TABLE IF NOT EXISTS order_stops (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		order_id TEXT NOT NULL,
		counts_from INTEGER NOT NULL,
		ended_at INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS order_stops_of_order ON order_stops(order_id, ended_at)`,
	`ALTER TABLE orders ADD COLUMN stop_presses INTEGER NOT NULL DEFAULT 0`,
}

var oldEntryListingColumns = []string{
	`ALTER TABLE listings ADD COLUMN admission TEXT NOT NULL DEFAULT 'pending'`,
	`ALTER TABLE listings ADD COLUMN admission_by TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE listings ADD COLUMN admission_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN admission_reason TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE listings ADD COLUMN admission_owner TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE listings ADD COLUMN suspended INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN code TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE listings ADD COLUMN code_note TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE listings ADD COLUMN code_approved INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN running_code TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE listings ADD COLUMN code_read_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN region TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE listings ADD COLUMN last_checkin_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN last_report_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN checked_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN version INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE provider_snapshots ADD COLUMN image_hash TEXT NOT NULL DEFAULT ''`,
	`CREATE INDEX IF NOT EXISTS listings_never_admitted ON listings(admission, last_checkin_at)`,
}

var oldAdders = []string{
	`ALTER TABLE usage_windows ADD COLUMN charged INTEGER NOT NULL DEFAULT 0`,
	`UPDATE usage_windows SET charged=1 WHERE EXISTS
		(SELECT 1 FROM account_outbox o WHERE o.provider_app_id=usage_windows.provider_app_id
			AND o.sandbox_id=usage_windows.sandbox_id AND o.window_start=usage_windows.window_start AND o.sent_at>0)`,
	`ALTER TABLE usage_windows ADD COLUMN refused_items BLOB NOT NULL DEFAULT '[]'`,
	`UPDATE listings SET state='pending'`,
	`CREATE TABLE account_spend (
		account_id TEXT NOT NULL,
		day TEXT NOT NULL,
		micros INTEGER NOT NULL,
		PRIMARY KEY (account_id, day)
	) WITHOUT ROWID`,
}

func runOldMigrations(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, m := range append(append([]string{}, oldMigrations...), oldEntryListingColumns...) {
		if _, err := db.Exec(m); err != nil {
			if !strings.Contains(err.Error(), "duplicate column name") {
				t.Fatal(err)
			}
		}
	}
	for _, m := range oldAdders {
		if _, err := db.Exec(m); err != nil {
			if !strings.Contains(err.Error(), "duplicate column name") {
				t.Fatal(err)
			}
		}
	}
}

func openOldAt(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=secure_delete(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	runOldMigrations(t, db)
}

func oldListingInsert(t *testing.T, db *sql.DB, appID, url, owner, state, admission, admissionOwner, note string, codeApproved int, checkinAt int64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO listings
		(app_id,url,registry,payout,chain_id,owner,nonce,expires_at,state,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,sealed_only,broker_app_id,first_listed_at,created_at,updated_at,refresh_note,admission,admission_by,admission_at,admission_reason,admission_owner,suspended,code,code_note,code_approved,running_code,code_read_at,region,last_checkin_at,last_report_at,checked_at,version)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		appID, url, "0xreg", "0xpayout", 16602, owner, "n-"+appID, 1893456000, state,
		11, 22, 33, 0, "broker-1", 1700000000, 1700000100, 1700000200, note,
		admission, "admin-1", 1700000300, "", admissionOwner, 0, "code-x", "", codeApproved, "{\"nodes\":null}", 1700000400, "eu-1",
		checkinAt, 1700000500, 1700000600, 3)
	if err != nil {
		t.Fatal(err)
	}
}

func tableColumns(t *testing.T, s *SQLiteStore, table string) map[string]bool {
	t.Helper()
	rows, err := s.query(context.Background(), "SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		out[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func sqliteMasterHas(t *testing.T, s *SQLiteStore, name string) bool {
	t.Helper()
	rows, err := s.query(context.Background(), "SELECT name FROM sqlite_master WHERE name=?", name)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	return rows.Next()
}

func schemaTexts(t *testing.T, s *SQLiteStore) []string {
	t.Helper()
	rows, err := s.query(context.Background(), "SELECT type,name,tbl_name,COALESCE(sql,'') FROM sqlite_master ORDER BY type,name,tbl_name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var typ, name, tbl, sqlText string
		if err := rows.Scan(&typ, &name, &tbl, &sqlText); err != nil {
			t.Fatal(err)
		}
		out = append(out, typ+" "+name+" "+tbl+" "+sqlText)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestASignedListingDatabaseOfTheRoundBeforeOpensUnderTheNewCode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	openOldAt(t, path)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=secure_delete(1)")
	if err != nil {
		t.Fatal(err)
	}
	oldListingInsert(t, db, "prov-1", "https://prov-1.example", "0xowner1", "pending", "pending", "", "", 0, 1700000700)
	oldListingInsert(t, db, "prov-2", "https://prov-2.example", "0xowner2", "listed", "admitted", "0xowner2", "", 1, 1700000800)
	if _, err := db.Exec(`INSERT INTO orders (id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at,closed_at,stop_count,started_at,ordered_by,ordered_by_app,for_key,stop_asked_at,stop_reason,stop_confirmed_at,stop_presses)
		VALUES ('ord-1','prov-2','sbx-1','acc-1','prin-1','key-1',1,2,10,11,22,33,'open',1700001000,1700001100,1700001200,0,0,1700001200,'','','',0,'',0,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO usage_windows (provider_app_id,sandbox_id,window_start,item_json,amounts_json,answer_json,account_items,sent_at,attempts,received_at,answered_stop,run_secs,stop_capped,item_closed,charged,refused_items)
		VALUES ('prov-2','sbx-1',1700001600,'[]',NULL,'[]','[]',0,0,1700001700,0,60,0,0,1,'[]')`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := db.Exec(`INSERT INTO provider_decisions (app_id,at,by,action,reason,owner) VALUES ('prov-2',?,?,?,?,?)`,
			1700002000+int64(i), "admin-1", "admit", "", "0xowner2"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}

	l, err := s.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if l.AppID != "prov-1" || l.URL != "https://prov-1.example" || l.Payout != "0xpayout" || l.Owner != "0xowner1" ||
		l.State != ListingPending || l.Rate.CPUKSecMicros != 11 || l.Rate.MemGBKSecMicros != 22 || l.Rate.DiskGBKMinMicros != 33 ||
		l.SealedOnly || l.BrokerAppID != "broker-1" || l.FirstListedAt != 1700000000 || l.CreatedAt != 1700000100 ||
		l.UpdatedAt != 1700000200 || l.RefreshNote != "" || l.Admission != AdmissionPending || l.AdmissionBy != "admin-1" ||
		l.AdmissionAt != 1700000300 || l.AdmissionOwner != "" || l.Suspended || l.Code != "code-x" || l.CodeApproved ||
		l.CodeReadAt != 1700000400 || l.Region != "eu-1" || l.LastCheckinAt != 1700000700 || l.LastReportAt != 1700000500 ||
		l.CheckedAt != 1700000600 || l.Version != 3 {
		t.Fatalf("prov-1 after the migration: %+v", l)
	}
	l2, err := s.GetListing(context.Background(), "prov-2")
	if err != nil {
		t.Fatal(err)
	}
	if l2.State != ListingListed || l2.Admission != AdmissionAdmitted || l2.AdmissionOwner != "0xowner2" || l2.CodeApproved != true {
		t.Fatalf("prov-2 after the migration: %+v", l2)
	}

	orders, err := s.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
	if err != nil {
		t.Fatal(err)
	}
	if len(orders) != 1 || orders[0].ID != "ord-1" || orders[0].SandboxID != "sbx-1" || orders[0].ProviderAppID != "prov-2" {
		t.Fatalf("the order of the old database: %+v", orders)
	}
	decisions, err := s.ProviderDecisions(context.Background(), "prov-2", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(decisions) != 3 || decisions[0].Action != "admit" || decisions[0].Owner != "0xowner2" {
		t.Fatalf("the decisions of the old database: %+v", decisions)
	}
	stored, err := s.WriteCheck(context.Background(), "prov-1", l.Version, CheckWrite{
		URL: "https://prov-1-moved.example", Owner: "0xowner1", Payout: "0xpayout", Region: "eu-1",
		Rate: l.Rate, BrokerAppID: "broker-1", Code: "code-y", CodeApproved: true, RunningCode: l.RunningCode,
		CodeReadAt: 1700000401, Note: "", State: ListingPending, Admission: "",
		CheckedAt: 1700000650,
	})
	if err != nil || !stored {
		t.Fatalf("a check of the old row: %v %v", stored, err)
	}
	after, err := s.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if after.URL != "https://prov-1-moved.example" || after.Code != "code-y" || after.Version != l.Version+1 {
		t.Fatalf("the check did not take: %+v", after)
	}
	admitted, err := s.AdmitListing(context.Background(), after, "admin-2", "0xowner1", 1700000900)
	if err != nil || !admitted {
		t.Fatalf("admitting the old row: %v %v", admitted, err)
	}
	in, err := s.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if in.Admission != AdmissionAdmitted || in.AdmissionOwner != "0xowner1" {
		t.Fatalf("the admission did not take: %+v", in)
	}

	stranger := &Listing{AppID: "prov-3",
		URL:       "https://prov-3.example",
		Owner:     "0xowner3",
		State:     ListingPending,
		Admission: AdmissionPending,
		CreatedAt: 1700000950,
		UpdatedAt: 1700000950}
	if err := s.AddStranger(context.Background(), stranger, 200); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetListing(context.Background(), "prov-3"); err != nil {
		t.Fatalf("a new check-in did not insert: %v", err)
	}

	cols := tableColumns(t, s, "listings")
	for _, gone := range []string{"registry", "chain_id", "nonce", "expires_at"} {
		if cols[gone] {
			t.Fatalf("the column %s is still there", gone)
		}
	}
	if sqliteMasterHas(t, s, "listing_nonces") {
		t.Fatal("the table listing_nonces is still there")
	}

	beforeSchema := schemaTexts(t, s)
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	afterSchema := schemaTexts(t, s)
	if strings.Join(beforeSchema, "\n") != strings.Join(afterSchema, "\n") {
		t.Fatal("the second open changed the schema")
	}
	listings := 0
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM listings`).Scan(&listings); err != nil {
		t.Fatal(err)
	}
	if listings != 3 {
		t.Fatalf("the second open changed the rows: %d", listings)
	}
}

func TestAFreshDatabaseHasNoSignedListingColumns(t *testing.T) {
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	cols := tableColumns(t, s, "listings")
	for _, gone := range []string{"registry", "chain_id", "nonce", "expires_at"} {
		if cols[gone] {
			t.Fatalf("a fresh database has the column %s", gone)
		}
	}
	if sqliteMasterHas(t, s, "listing_nonces") {
		t.Fatal("a fresh database has the table listing_nonces")
	}
}
