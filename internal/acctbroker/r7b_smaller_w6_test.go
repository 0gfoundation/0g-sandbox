package acctbroker

import (
	"context"
	"net/http"
	"testing"
	"time"
)

type r7bPanicGateway struct{}

func (g r7bPanicGateway) Forward(ctx context.Context, l *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	panic("gateway panic")
}

type r7bPanicAccount struct{}

func (a r7bPanicAccount) LookupKey(ctx context.Context, address string) (Key, error) {
	return Key{}, ErrKeyUnknown
}
func (a r7bPanicAccount) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	panic("account panic")
}
func (a r7bPanicAccount) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}
func (a r7bPanicAccount) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}
func (a r7bPanicAccount) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func TestR7bAPanicInADeleteWorkerChildDoesNotKillTheProcess(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = r7bPanicGateway{}
	f.br.Now = func() time.Time { return time.Now() }
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-pan", "prov-1", "sbx-pan", "acc-1", "pr-1", "k-pan")); err != nil {
		t.Fatal(err)
	}
	if err := f.store.EnqueueProviderDelete(context.Background(), "ord-pan", "prov-1", "sbx-pan", []byte(`{}`), time.Now().Add(-time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatalf("a child panic escaped the delete pass: %v", err)
	}
}

func TestR7bAPanicInARefresherChildDoesNotKillTheProcess(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenSQLite(dir + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateOrder(context.Background(), openOrder("ord-pan2", "prov-1", "sbx-pan2", "acc-1", "pr-1", "k-pan2")); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "k-pan2",
		Serve: true, RefreshedAt: 1700000000}); err != nil {
		t.Fatal(err)
	}
	br := &Broker{Store: store, AppID: "broker-1", ChainID: 16602,
		Registry: "0x1234567890123456789012345678901234567890",
		Accounts: r7bPanicAccount{},
		Now:      func() time.Time { return time.Unix(1700000900, 0) }}
	if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatalf("a child panic escaped the refresh pass: %v", err)
	}
}

func TestR7bStartRefusesAKeyMarkedUnusable(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatal("no sandbox to start")
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	caller, addr := d11SecondKey(t, f, true)
	if err := f.store.SetKeyUsable(context.Background(), orders[0].KeyID, false, f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	startPath := "/api/sandbox/" + orders[0].SandboxID + "/start"
	if c, _ := caller.do(t, http.MethodPost, startPath, nil); c != http.StatusOK {
		t.Fatalf("start with another usable key of the account: code %d, want 200", c)
	}
	suspended := f.accounts.keys[addr]
	suspended.Suspended = true
	f.accounts.keys[addr] = suspended
	c, _ := caller.do(t, http.MethodPost, startPath, nil)
	if c != http.StatusForbidden {
		t.Fatalf("start with the caller's own key suspended: code %d, want 403", c)
	}
}

func TestR7bClosedOrderBillsNoRunSecondsPastTheClose(t *testing.T) {
	now := int64(1800000000)
	f, sbx, orderID := closingWindowFixture(t, now-270)
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["window_start"] = now - 300
		body["window_end"] = now - 240
		body["items"] = []map[string]any{{"sandbox_id": sbx, "order_id": orderID, "account_id": "acc-1",
			"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false}}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers[sbx].Verdict != "continue" {
		t.Fatalf("answer = %+v", answers[sbx])
	}
	for _, it := range items {
		if it.SKU == "sandbox.cpu" {
			if it.QuantityMicros != 2*30*1000 {
				t.Fatalf("cpu billed quantity %d, want the 30 seconds before the close %d", it.QuantityMicros, 2*30*1000)
			}
		}
		if it.SKU == "sandbox.mem" {
			if it.QuantityMicros != 4*30*1000 {
				t.Fatalf("mem billed quantity %d, want the 30 seconds before the close", it.QuantityMicros)
			}
		}
	}
}
