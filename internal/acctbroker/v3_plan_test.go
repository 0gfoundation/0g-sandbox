package acctbroker

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func v3StoreAt(t *testing.T, dir string) *SQLiteStore {
	t.Helper()
	store, err := OpenSQLite(filepath.Join(dir, "v3.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestV3ThePlanOfEveryCleanUpStatementUsesAnIndex(t *testing.T) {
	store := v3StoreAt(t, t.TempDir())
	for _, q := range []string{cleanTripleVerdictsQuery, cleanKeyStatesQuery} {
		rows, err := store.db.Query("EXPLAIN QUERY PLAN "+q, 1, string(OrderPlacing), string(OrderOpen), 500, `["key-1"]`)
		if err != nil {
			t.Fatal(err)
		}
		var plans []string
		for rows.Next() {
			var id, parent int64
			var unused any
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			plans = append(plans, detail)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		for _, detail := range plans {
			if strings.Contains(detail, "SCAN") && !strings.Contains(detail, "json_each") { // the list of the starts under way
				t.Fatalf("the plan of %s reads a whole table: %s", q, detail)
			}
		}
	}
}

func TestV3TwoThousandRowsGoSeveralStatements(t *testing.T) {
	store := v3StoreAt(t, t.TempDir())
	base := int64(1800000000)
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2000 {
		id := fmt.Sprintf("%04d", i)
		if _, err := tx.Exec(`INSERT INTO triple_verdicts
			(account_id,principal_id,key_id,serve,reason,refreshed_at,payer_id,cursor,scopes,written_at)
			VALUES (?,?,?,1,'',?,?,0,'[]',?)`,
			"acc-"+id, "pr-"+id, "key-"+id, base-7200, base-7200, base-7200); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO key_states(key_id,usable,refreshed_at,written_at)
			VALUES (?,1,?,?)`, "key-"+id, base-7200, base-7200); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	done, err := store.cleanPayerRowsBatch(context.Background(), cleanTripleVerdictsQuery, base)
	if err != nil {
		t.Fatal(err)
	}
	if done > int64(cleanBatchRows) {
		t.Fatalf("one statement deleted %d rows of triple_verdicts, want at most %d", done, cleanBatchRows)
	}
	doneKeys, err := store.cleanPayerRowsBatch(context.Background(), cleanKeyStatesQuery, base)
	if err != nil {
		t.Fatal(err)
	}
	if doneKeys > int64(cleanBatchRows) {
		t.Fatalf("one statement deleted %d rows of key_states, want at most %d", doneKeys, cleanBatchRows)
	}
	v3Clean(t, store, base)
	if triples, keys := v3Counts(t, store); triples != 0 || keys != 0 {
		t.Fatalf("after the whole pass: %d triples, %d key states; one statement takes at most %d, so the rest went in further statements", triples, keys, cleanBatchRows)
	}
}
