package acctbroker

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func e1Upsert(t *testing.T, s *SQLiteStore, appID string) {
	t.Helper()
	l := &Listing{
		AppID: appID, URL: "https://" + appID + ".example", Registry: "reg", Payout: "",
		ChainID: 1, Owner: "0xowner", State: ListingPending,
		Rate: appauth.Rate{}, BrokerAppID: "broker", CreatedAt: 1, UpdatedAt: 1,
		Admission: AdmissionPending,
	}
	if err := s.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
}

func TestStateOfEveryAdmissionAndSuspension(t *testing.T) {
	cases := []struct {
		admission ListingAdmission
		suspended bool
		state     ListingState
	}{
		{AdmissionPending, false, ListingPending},
		{AdmissionPending, true, ListingSuspended},
		{AdmissionAdmitted, false, ListingListed},
		{AdmissionAdmitted, true, ListingSuspended},
		{AdmissionStopped, false, ListingStopped},
		{AdmissionStopped, true, ListingStopped},
	}
	for _, c := range cases {
		if got := StateOf(c.admission, c.suspended); got != c.state {
			t.Fatalf("StateOf(%s, %v) = %s, want %s", c.admission, c.suspended, got, c.state)
		}
	}
}

func TestOldDatabaseBecomesPendingOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	oldSchema := `CREATE TABLE listings (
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
		updated_at INTEGER NOT NULL,
		refresh_note TEXT NOT NULL DEFAULT ''
	)`
	if _, err := db.Exec(oldSchema); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ appID, state string }{
		{"old-listed", "listed"}, {"old-suspended", "suspended"}, {"old-removed", "removed"},
	} {
		if _, err := db.Exec(`INSERT INTO listings
			(app_id,url,registry,chain_id,owner,nonce,expires_at,state,created_at,updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?)`,
			row.appID, "https://x.example", "reg", 1, "0xowner", "n-"+row.appID, 9, row.state, 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := ordersSchema(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO orders
		(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,state,created_at,updated_at)
		VALUES ('ord-1','old-listed','sbx-1','acc-1','pr-1','k-1','open',1,1)`); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 2; pass++ {
		s, err := OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(); err != nil {
			t.Fatal(err)
		}
		var suspended [3]string
		var states [3]string
		rows, err := s.query(context.Background(), `SELECT app_id,state FROM listings ORDER BY app_id`)
		if err != nil {
			t.Fatal(err)
		}
		i := 0
		for rows.Next() {
			if err := rows.Scan(&suspended[i], &states[i]); err != nil {
				t.Fatal(err)
			}
			i++
		}
		rows.Close()
		if i != 3 {
			t.Fatalf("pass %d: %d rows, want 3 (the removed one stays)", pass, i)
		}
		wantApps := [3]string{"old-listed", "old-removed", "old-suspended"}
		wantStates := [3]string{ListingPending, ListingPending, ListingPending}
		for j := range wantApps {
			if suspended[j] != wantApps[j] || states[j] != wantStates[j] {
				t.Fatalf("pass %d row %d = (%s,%s), want (%s,%s)",
					pass, j, suspended[j], states[j], wantApps[j], wantStates[j])
			}
		}
		l, err := s.GetListing(context.Background(), "old-listed")
		if err != nil {
			t.Fatal(err)
		}
		if l.Admission != AdmissionPending {
			t.Fatalf("pass %d: admission %s, want pending", pass, l.Admission)
		}
		if l.Suspended {
			t.Fatal("an old row must not be suspended")
		}
		open, err := s.ProviderHasOpenOrders(context.Background(), "old-listed")
		if err != nil || !open {
			t.Fatalf("the open order was lost in pass %d: open=%v err=%v", pass, open, err)
		}
		s.Close()
	}
}

func ordersSchema(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE orders (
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
	)`); err != nil {
		return err
	}
	_, err := db.Exec(`CREATE UNIQUE INDEX orders_provider_sandbox ON orders(provider_app_id, sandbox_id) WHERE sandbox_id != ''`)
	return err
}

func TestCheckSaveStopsAtMovedVersion(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	e1Upsert(t, s, "prov-1")
	before, err := s.GetListing(ctx, "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	v0 := before.Version
	if err := s.TouchCheckin(ctx, "prov-1", 5); err != nil {
		t.Fatal(err)
	}
	l, err := s.GetListing(ctx, "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if l.Version != v0 || l.LastCheckinAt != 5 {
		t.Fatalf("a check-in time must not move the version: v=%d checkin=%d", l.Version, l.LastCheckinAt)
	}
	if _, err := s.StopListing(ctx, "prov-1", "admin", "the operator left", 10); err != nil {
		t.Fatal(err)
	}
	mid, err := s.GetListing(ctx, "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if mid.Version == v0 {
		t.Fatal("an admission write must grow the version")
	}
	if mid.State != ListingStopped {
		t.Fatalf("state %s after stop, want stopped", mid.State)
	}
	upd := CheckWrite{State: ListingSuspended, Suspended: true, Note: "provider unreachable", CheckedAt: 20}
	applied, err := s.WriteCheck(ctx, "prov-1", v0, upd)
	if err != nil {
		t.Fatal(err)
	}
	if applied {
		t.Fatal("a check that began at the older version must not store its outcome")
	}
	afterStop, err := s.GetListing(ctx, "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if afterStop.State != ListingStopped || afterStop.Version != mid.Version {
		t.Fatal("the stale check changed the row")
	}
	applied, err = s.WriteCheck(ctx, "prov-1", mid.Version, upd)
	if err != nil || !applied {
		t.Fatalf("the retried check must apply: applied=%v err=%v", applied, err)
	}
	fresh, err := s.GetListing(ctx, "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.State != ListingSuspended || fresh.Version == mid.Version {
		t.Fatalf("the check outcome must be stored with a new version: state=%s v=%d", fresh.State, fresh.Version)
	}
}

func TestAdmissionSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "restart.db")
	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	e1Upsert(t, s, "prov-1")
	ctx := context.Background()
	applied, err := s.AdmitListing(ctx, "prov-1", "0xadmin", "0xowner", 100)
	if err != nil || !applied {
		t.Fatalf("admit failed: applied=%v err=%v", applied, err)
	}
	for i := 0; i < 25; i++ {
		if err := s.InsertProviderDecision(ctx, Decision{AppID: "prov-1", At: int64(i), By: "0xadmin",
			Action: "note", Reason: "d", Owner: "0xowner"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if err := s2.Migrate(); err != nil {
		t.Fatal(err)
	}
	l, err := s2.GetListing(ctx, "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if l.Admission != AdmissionAdmitted || l.AdmissionOwner != "0xowner" || l.State != ListingListed {
		t.Fatalf("the admission did not survive the restart: %+v", l)
	}
	if l.FirstListedAt != 100 {
		t.Fatalf("first_listed_at %d, want 100 (the first moment it was listed)", l.FirstListedAt)
	}
	applied, err = s2.AdmitListing(ctx, "prov-1", "0xadmin", "0xowner", 200)
	if err != nil {
		t.Fatal(err)
	}
	if applied {
		t.Fatal("admitting an admitted provider must change nothing")
	}
	
	ds, err := s2.ProviderDecisions(ctx, "prov-1", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 20 {
		t.Fatalf("%d decisions kept, want 20", len(ds))
	}
	if ds[0].At != 24 {
		t.Fatalf("the newest decision is at %d, want 24", ds[0].At)
	}
}
