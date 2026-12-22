package acctbroker

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func TestDeleteARowsWrittenByThePreviousVersionStillMigrateAndWork(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "old.db")
	old, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Migrate(); err != nil {
		t.Fatal(err)
	}
	now := int64(1800000000 - 60)
	if err := old.UpsertListing(context.Background(), &Listing{AppID: "prov-1", URL: "https://prov-1.example",
		Registry: "0x1234567890123456789012345678901234567890", ChainID: 16602,
		Owner: "0x1234567890123456789012345678901234567890", Nonce: "n1", ExpiresAt: now + 3600,
		State: ListingListed, Rate: appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000},
		BrokerAppID: "broker-1", FirstListedAt: now - 3600, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO orders (id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at,closed_at,stop_count)
		VALUES ('ord-live','prov-1','sbx-live','acc-1','pr-1','key-1',2,4,10,0,0,0,'open',1799992800,1799992800,1799992800,0,0)`,
		`INSERT INTO orders (id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at,closed_at,stop_count)
		VALUES ('ord-dead','prov-1','','acc-1','pr-1','key-1',2,4,10,0,0,0,'abandoned',1799992800,1799992800,0,1799992800,0)`,
		`INSERT INTO provider_deletes (order_id,provider_app_id,sandbox_id,payload,attempts,created_at,next_try_at,done,alerted)
		VALUES ('ord-dead','prov-1','sbx-live',X'7B7D',0,1799999200,1799999200,0,0)`,
	} {
		if _, err := old.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	fresh, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fresh.Close() })
	if err := fresh.Migrate(); err != nil {
		t.Fatalf("a database written by the previous version does not open and migrate: %v", err)
	}
	br := &Broker{Store: fresh, AppID: "broker-1", MaxItemAge: 3600, Now: func() time.Time { return time.Unix(1800000000, 0) }}
	rec := &d10Alerter{}
	br.SetAlerter(rec)
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) { return 200, []byte(`{}`), nil }}
	br.ProviderGateway = gw
	if err := br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := gw.deletesTo("prov-1"); got != 0 {
		t.Fatalf("a row queued by the previous version deleted a live sandbox: %d calls", got)
	}
	live, err := fresh.GetOrder(context.Background(), "ord-live")
	if err != nil {
		t.Fatal(err)
	}
	if live.State != OrderOpen || live.SandboxID != "sbx-live" {
		t.Fatalf("the live order was touched: %+v", live)
	}
	var done int
	if err := fresh.db.QueryRow(`SELECT COUNT(*) FROM provider_deletes WHERE done=1`).Scan(&done); err != nil {
		t.Fatal(err)
	}
	if done != 1 {
		t.Fatalf("the old row was not finished: %d", done)
	}
	if alerts := len(rec.ofKind(alert.Kind("queued_delete_hits_open_order"))); alerts != 1 {
		t.Fatalf("alerts naming both orders: %d, want 1", alerts)
	}
}
