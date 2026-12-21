package acctbroker_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	acctbroker "github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/acctbroker/accountfake"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

type k8Alerter struct {
	mu     sync.Mutex
	alerts []k8Alert
}

type k8Alert struct {
	kind alert.Kind
}

func (a *k8Alerter) Notify(ctx context.Context, kind alert.Kind, severity alert.Severity, message string, details map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.alerts = append(a.alerts, k8Alert{kind: kind})
}

func (a *k8Alerter) ofKind(kind alert.Kind) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, al := range a.alerts {
		if al.kind == kind {
			n++
		}
	}
	return n
}

func reportK8Window(t *testing.T, br *acctbroker.Broker, windowStart int64) []string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": []map[string]any{
		{"sandbox_id": "sbx-1", "order_id": "ord-sbx-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
			"run_secs": 60, "present": true, "closed": false},
	}})
	code, _, _, items, err := br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	ids := []string{}
	for _, it := range items {
		ids = append(ids, it.EventID)
	}
	return ids
}

func TestK8RejectedAndCollisionItemsAlert(t *testing.T) {
	for _, outcome := range []string{"rejected", "event_id_collision"} {
		f := newOutboxFixtureLocal(t)
		rec := &k8Alerter{}
		f.br.SetAlerter(rec)
		ids := reportK8Window(t, f.br, 1800000000-60)
		f.client.ForceOutcome(ids[0], outcome)
		if err := f.br.DrainOutbox(context.Background(), 10); err != nil {
			t.Fatal(err)
		}
		wantKind := alert.KindAccountItemRejected
		if outcome == "event_id_collision" {
			wantKind = alert.KindAccountItemCollision
		}
		if rec.ofKind(wantKind) == 0 {
			t.Fatalf("%s item did not raise an alert", outcome)
		}
	}
}

type k8OutboxFixture struct {
	store  *acctbroker.SQLiteStore
	br     *acctbroker.Broker
	client *accountfake.Client
}

func newOutboxFixtureLocal(t *testing.T) *k8OutboxFixture {
	t.Helper()
	dir := t.TempDir()
	store, err := acctbroker.OpenSQLite(dir + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	client := accountfake.NewFrom(accountfake.File{
		Keys:     map[string]accountfake.KeyEntry{"0xabc": {AccountID: "acc-1", PrincipalID: "pr-1", Products: []string{"sandbox"}}},
		Balances: map[string]int64{"acc-1": 10000000},
	})
	br := &acctbroker.Broker{Store: store, AppID: "broker-1", ChainID: 16602,
		Registry:   "0x1234567890123456789012345678901234567890",
		Accounts:   client,
		MaxItemAge: 3600,
		Now:        func() time.Time { return time.Unix(1800000000, 0) },
	}
	now := br.Now().Unix()
	if err := store.UpsertListing(context.Background(), &acctbroker.Listing{AppID: "prov-1", URL: "https://p.example",
		Registry: br.Registry, ChainID: br.ChainID, Owner: "0xowner", Nonce: "n", ExpiresAt: now + 3600,
		State: acctbroker.ListingListed, BrokerAppID: "broker-1", FirstListedAt: now - 7200, CreatedAt: now, UpdatedAt: now,
		Rate: appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 1000, DiskGBKMinMicros: 1000}}); err != nil {
		t.Fatal(err)
	}
	o := &acctbroker.Order{ID: "ord-sbx-1", ProviderAppID: "prov-1", SandboxID: "sbx-1", AccountID: "acc-1",
		PrincipalID: "pr-1", KeyID: "key-1", CPU: 2, MemGB: 4, DiskGB: 10,
		Rate:  appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 1000, DiskGBKMinMicros: 1000},
		State: acctbroker.OrderOpen, CreatedAt: 1, UpdatedAt: 1, OpenedAt: 1}
	if err := store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	return &k8OutboxFixture{store: store, br: br, client: client}
}
