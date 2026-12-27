package acctbroker

import (
	"context"
	"path/filepath"
	"testing"
)

func v3Store(t *testing.T) *SQLiteStore {
	t.Helper()
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "v3.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	return store
}

func v3Triple(t *testing.T, s *SQLiteStore, acc, pr, key, payer string, written int64) {
	t.Helper()
	if err := s.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: acc, PrincipalID: pr, KeyID: key, Serve: true, PayerID: payer,
		RefreshedAt: written - 60, WrittenAt: written}); err != nil {
		t.Fatal(err)
	}
}

func v3KeyState(t *testing.T, s *SQLiteStore, key string, written int64) {
	t.Helper()
	if err := s.SetKeyState(context.Background(), KeyState{KeyID: key, Usable: true, WrittenAt: written, BegunAt: written - 60}); err != nil {
		t.Fatal(err)
	}
}

func v3Order(t *testing.T, s *SQLiteStore, id string, state OrderState, acc, pr, key string, createdAt int64) {
	t.Helper()
	o := openOrder(id, "prov-1", "sbx-"+id, acc, pr, key)
	o.State = state
	o.CreatedAt, o.UpdatedAt, o.OpenedAt = createdAt, createdAt, createdAt
	if err := s.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
}

func v3Counts(t *testing.T, s *SQLiteStore) (triples, keys int) {
	t.Helper()
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM triple_verdicts`).Scan(&triples); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM key_states`).Scan(&keys); err != nil {
		t.Fatal(err)
	}
	return triples, keys
}

func v3Clean(t *testing.T, s *SQLiteStore, now int64) {
	t.Helper()
	if _, err := s.CleanOldRows(context.Background(), 30, now); err != nil {
		t.Fatal(err)
	}
}

func TestV3APayerWithoutAnOpenOrderIsForgottenAfterAnHour(t *testing.T) {
	s := v3Store(t)
	base := int64(1800000000)
	v3Triple(t, s, "acc-1", "pr-1", "key-1", "", base)
	v3KeyState(t, s, "key-1", base)
	v3Order(t, s, "ord-1", OrderClosed, "acc-1", "pr-1", "key-1", base-60)
	v3Clean(t, s, base+3599)
	if triples, keys := v3Counts(t, s); triples != 1 || keys != 1 {
		t.Fatalf("before the hour: %d triples, %d key states, want both kept", triples, keys)
	}
	v3Clean(t, s, base+3601)
	if triples, keys := v3Counts(t, s); triples != 0 || keys != 0 {
		t.Fatalf("after the hour: %d triples, %d key states, want nothing remembered", triples, keys)
	}
}

func TestV3ASecondOrderOfTheSameKeyKeepsThePayer(t *testing.T) {
	s := v3Store(t)
	base := int64(1800000000)
	v3Triple(t, s, "acc-1", "pr-1", "key-1", "", base)
	v3KeyState(t, s, "key-1", base)
	v3Order(t, s, "ord-1", OrderClosed, "acc-1", "pr-1", "key-1", base-60)
	v3Order(t, s, "ord-2", OrderOpen, "acc-1", "pr-1", "key-1", base-30)
	v3Clean(t, s, base+7200)
	if triples, keys := v3Counts(t, s); triples != 1 || keys != 1 {
		t.Fatalf("with a second order open: %d triples, %d key states, want both kept", triples, keys)
	}
}

func TestV3WaitingChargesUnderASponsorKeepThePayerUntilTheyAreSettled(t *testing.T) {
	s := v3Store(t)
	base := int64(1800000000)
	v3Triple(t, s, "acc-1", "pr-1", "key-1", "acc-boss", base)
	v3KeyState(t, s, "key-1", base)
	v3Order(t, s, "ord-1", OrderClosed, "acc-1", "pr-1", "key-1", base-60)
	if _, err := s.db.Exec(`INSERT INTO account_outbox
		(provider_app_id,sandbox_id,window_start,account_id,principal_id,key_id,micros,items_json,created_at)
		VALUES ('prov-1','sbx-wait',?, 'acc-1','pr-1','key-1',700,'[]',?)`, base, base); err != nil {
		t.Fatal(err)
	}
	v3Clean(t, s, base+7200)
	if triples, _ := v3Counts(t, s); triples != 1 {
		t.Fatalf("charges still waiting under a sponsor: %d triples, want the row kept", triples)
	}
	groups, err := s.WaitingChargesByTriple(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].PayerID != "acc-boss" || groups[0].Micros != 700 {
		t.Fatalf("the waiting charges name %v, want the sponsor acc-boss with 700", groups)
	}
	if _, err := s.db.Exec(`UPDATE account_outbox SET sent_at=1`); err != nil {
		t.Fatal(err)
	}
	v3Clean(t, s, base+7201)
	if triples, _ := v3Counts(t, s); triples != 0 {
		t.Fatalf("once settled: %d triples, want the payer forgotten", triples)
	}
}

func TestV3AVerdictStoredBeforeItsOrderStays(t *testing.T) {
	s := v3Store(t)
	base := int64(1800000000)
	v3Triple(t, s, "acc-1", "pr-1", "key-1", "", base-3600)
	v3KeyState(t, s, "key-1", base-3600)
	v3Order(t, s, "ord-1", OrderOpen, "acc-1", "pr-1", "key-1", base-3599)
	v3Clean(t, s, base)
	if triples, keys := v3Counts(t, s); triples != 1 || keys != 1 {
		t.Fatalf("a create whose verdict was stored a moment before: %d triples, %d key states, want both kept", triples, keys)
	}
}
