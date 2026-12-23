package acctbroker

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func g1StoreHasTable(t *testing.T, s *SQLiteStore, name string) bool {
	t.Helper()
	var found string
	err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&found)
	return err == nil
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

func TestG1GrantsTableAndOrderColumns(t *testing.T) {
	s := openTestStore(t)
	if !g1StoreHasTable(t, s, "grants") {
		t.Fatal("the store has no grants table")
	}
	cols := g1Columns(t, s, "grants")
	for _, c := range []string{"owner", "grantee", "app_id", "actions", "valid_until", "created_at"} {
		if !cols[c] {
			t.Fatalf("grants table lacks column %s", c)
		}
	}
	oc := g1Columns(t, s, "orders")
	for _, c := range []string{"ordered_by", "ordered_by_app", "for_key"} {
		if !oc[c] {
			t.Fatalf("orders table lacks column %s", c)
		}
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

func g1IndexSQL(t *testing.T, s *SQLiteStore, index string) string {
	t.Helper()
	var sql string
	err := s.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='index' AND name=?`, index).Scan(&sql)
	if err != nil {
		return ""
	}
	return sql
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

func TestG1CleanOldRowsRemovesEndedGrantsAfterThirtyDays(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Now().Unix()
	if _, err := s.db.Exec(`INSERT INTO grants (owner,grantee,app_id,actions,valid_until,created_at) VALUES
		('0xowner','0xapp-a','app-a','["create","start"]',?,?),
		('0xowner2','0xapp-b','app-b','["stop"]',?,?),
		('0xowner3','0xapp-c','app-c','["delete"]',?,?)`,
		now-31*86400, now-40*86400,
		now-29*86400, now-40*86400,
		now-29*86400-86400*0-1, now-40*86400); err != nil {
		t.Fatalf("inserting grants: %v", err)
	}
	var rows int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM grants`).Scan(&rows); err != nil || rows != 3 {
		t.Fatalf("grants rows = %d err %v", rows, err)
	}
	if _, err := s.CleanOldRows(ctx, 30, now); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM grants WHERE valid_until < ?`, now-30*86400).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("ended grants older than 30 days remain: %d err %v", rows, err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM grants WHERE valid_until >= ?`, now-30*86400).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("grants still within their keep were removed: %d err %v", rows, err)
	}
}
