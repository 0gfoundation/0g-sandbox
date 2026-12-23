package acctbroker

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

type usageFixture struct {
	store  *SQLiteStore
	br     *Broker
	sigKey string
}

func newUsageFixture(t *testing.T) *usageFixture {
	dir := t.TempDir()
	store, err := OpenSQLite(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	provKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	resolver, err := appauth.NewStaticResolver("prov-1=" + crypto.PubkeyToAddress(provKey.PublicKey).Hex())
	if err != nil {
		t.Fatal(err)
	}
	br := &Broker{
		Store: store, AppID: "broker-1", ChainID: 16602, Registry: "0x1234567890123456789012345678901234567890",
		Resolver:   resolver,
		MaxItemAge: 3600,
		Now:        func() time.Time { return time.Unix(1800000000, 0) },
	}
	now := br.Now().Unix()
	ownerKey, _ := crypto.GenerateKey()
	l := &Listing{AppID: "prov-1", URL: "https://prov-1.example", Registry: br.Registry, ChainID: br.ChainID,
		Owner: strings.ToLower(crypto.PubkeyToAddress(ownerKey.PublicKey).Hex()), Nonce: "n1", ExpiresAt: now + 3600,
		State: ListingListed, BrokerAppID: "broker-1", FirstListedAt: now - 3600, CreatedAt: now, UpdatedAt: now,
		Rate: appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000},
	}
	if err := store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	br.SetTrustedApp("prov-1")
	if err := store.CreateOrder(context.Background(), openOrder("ord-1", "prov-1", "sbx-1", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateOrder(context.Background(), openOrder("ord-2", "prov-1", "sbx-2", "acc-2", "pr-2", "key-2")); err != nil {
		t.Fatal(err)
	}
	for _, tv := range []TripleVerdict{
		{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now},
		{AccountID: "acc-2", PrincipalID: "pr-2", KeyID: "key-2", Serve: true, RefreshedAt: now},
	} {
		if err := store.SetTripleVerdict(context.Background(), tv); err != nil {
			t.Fatal(err)
		}
	}
	return &usageFixture{store: store, br: br, sigKey: ""}
}

func openOrder(id, prov, sbx, acc, principal, key string) *Order {
	at := int64(1800000000 - 7200)
	return &Order{ID: id, ProviderAppID: prov, SandboxID: sbx, AccountID: acc, PrincipalID: principal, KeyID: key,
		CPU: 2, MemGB: 4, DiskGB: 10,
		Rate:  appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000},
		State: OrderOpen, CreatedAt: at, UpdatedAt: at, OpenedAt: at}
}

func (f *usageFixture) report(t *testing.T, mutate func(map[string]any)) ([]byte, []AccountItem, int, map[string]ItemAnswer) {
	t.Helper()
	body := map[string]any{
		"window_start": 1800000000 - 60,
		"window_end":   1800000000,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 45, "present": true, "closed": false},
			{"sandbox_id": "sbx-2", "order_id": "ord-2", "account_id": "acc-2", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": true},
		},
	}
	if mutate != nil {
		mutate(body)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	code, resp, answers, items, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil {
		t.Fatalf("handle usage: %v", err)
	}
	_ = items
	_ = code
	return resp, items, code, answers
}

func TestUsageReportBillsAndAnswers(t *testing.T) {
	f := newUsageFixture(t)
	resp, items, code, answers := f.report(t, nil)
	if code != 200 {
		t.Fatalf("code = %d %s", code, resp)
	}
	ans := answers["sbx-1"]
	if ans.Verdict != "continue" {
		t.Fatalf("sbx-1 = %+v", ans)
	}
	ans2 := answers["sbx-2"]
	if ans2.Verdict != "continue" {
		t.Fatalf("sbx-2 = %+v", ans2)
	}
	bySKU := map[string]AccountItem{}
	for _, it := range items {
		bySKU[it.Resource+"/"+it.SKU] = it
	}
	cpu := bySKU["sbx-1/sandbox.cpu"]
	if cpu.QuantityMicros != 2*45*1000 || cpu.AmountMicros != appauth.Amount(cpu.QuantityMicros, 1000) {
		t.Fatalf("cpu item = %+v", cpu)
	}
	if cpu.RateMicros != 1000 || cpu.ProviderMicros != cpu.AmountMicros || cpu.AccountID != "acc-1" || cpu.KeyID != "key-1" || cpu.PrincipalID != "pr-1" {
		t.Fatalf("cpu item = %+v", cpu)
	}
	if cpu.EventID != eventID("prov-1", "sbx-1", "sandbox.cpu", 1800000000-60) {
		t.Fatalf("event id = %s", cpu.EventID)
	}
	mem := bySKU["sbx-1/sandbox.mem"]
	if mem.QuantityMicros != 4*45*1000 || mem.AmountMicros != appauth.Amount(mem.QuantityMicros, 2000) {
		t.Fatalf("mem item = %+v", mem)
	}
	disk := bySKU["sbx-1/sandbox.disk"]
	if disk.QuantityMicros != 10*1000 || disk.AmountMicros != appauth.Amount(disk.QuantityMicros, 3000) {
		t.Fatalf("disk item = %+v", disk)
	}
	ord, _ := f.store.GetOrder(context.Background(), "ord-2")
	if ord.State != OrderClosed {
		t.Fatalf("closed item did not close order: %s", ord.State)
	}
	var respBody map[string]any
	if err := json.Unmarshal(resp, &respBody); err != nil {
		t.Fatal(err)
	}
	if respBody["sandboxes"] == nil {
		t.Fatalf("response = %s", resp)
	}
}

func TestUsageReportRefusesUnknownField(t *testing.T) {
	f := newUsageFixture(t)
	raw := []byte(`{"window_start":1799999940,"window_end":1800000000,"items":[{"sandbox_id":"sbx-1","order_id":"ord-1","account_id":"acc-1","cpu":2,"mem_gb":4,"disk_gb":10,"run_secs":45,"present":true,"closed":false,"extra":1}]}`)
	code, _, _, _, _ := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if code != 400 {
		t.Fatalf("unknown field code = %d", code)
	}
}

func TestUsageReportChecksWindow(t *testing.T) {
	f := newUsageFixture(t)
	aligned := func(body map[string]any) { body["window_start"] = 1799999955; body["window_end"] = 1800000015 }
	_, _, code, _ := f.report(t, aligned)
	if code != 400 {
		t.Fatalf("misaligned window code = %d", code)
	}
	future := func(body map[string]any) {
		body["window_start"] = f.br.Now().Unix() + 120
		body["window_end"] = f.br.Now().Unix() + 180
	}
	_, _, code, _ = f.report(t, future)
	if code != 425 {
		t.Fatalf("future window_end code = %d", code)
	}
	old := func(body map[string]any) {
		body["window_start"] = f.br.Now().Unix() - 21601
		body["window_end"] = f.br.Now().Unix() - 21541
	}
	_, _, code, _ = f.report(t, old)
	if code != 400 {
		t.Fatalf("stale window code = %d", code)
	}
	wrongLen := func(body map[string]any) { body["window_end"] = body["window_start"].(int) + 120 }
	_, _, code, _ = f.report(t, wrongLen)
	if code != 400 {
		t.Fatalf("window length code = %d", code)
	}
}

func TestUsageItemAfterClosed(t *testing.T) {
	f := newUsageFixture(t)
	if err := f.store.SetOrderForward(context.Background(), "ord-1", OrderClosed, 1799999940-180); err != nil {
		t.Fatal(err)
	}
	_, _, code, answers := f.report(t, nil)
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers["sbx-1"].Verdict != "stop" || answers["sbx-1"].Reason != "order_closed" {
		t.Fatalf("sbx-1 = %+v", answers["sbx-1"])
	}
}

func TestUsageItemForAnotherProviderOrder(t *testing.T) {
	f := newUsageFixture(t)
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-3", "prov-2", "sbx-9", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["items"] = []map[string]any{
			{"sandbox_id": "sbx-9", "order_id": "ord-3", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 30, "present": true, "closed": false},
		}
	})
	if code != 200 || answers["sbx-9"].Verdict != "stop" || answers["sbx-9"].Reason != "unknown_order" {
		t.Fatalf("sbx-9 = %+v code=%d", answers["sbx-9"], code)
	}
	for _, it := range items {
		if it.Resource == "sbx-9" {
			t.Fatalf("unknown order billed: %+v", it)
		}
	}
}

func TestUsageItemSpecMismatch(t *testing.T) {
	f := newUsageFixture(t)
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["items"] = []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 4, "mem_gb": 4, "disk_gb": 10, "run_secs": 30, "present": true, "closed": false},
		}
	})
	if code != 200 || answers["sbx-1"].Reason != "spec_mismatch" {
		t.Fatalf("sbx-1 = %+v", answers["sbx-1"])
	}
	if len(items) != 0 {
		t.Fatalf("spec mismatch billed: %+v", items)
	}
}

func TestUsageItemRunSecs61(t *testing.T) {
	f := newUsageFixture(t)
	_, items3, code3, answers3 := f.report(t, func(body map[string]any) {
		body["items"] = []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 61, "present": true, "closed": false},
		}
	})
	if code3 != 200 || answers3["sbx-1"].Verdict != "stop" {
		t.Fatalf("sbx-1 = %+v code %d", answers3["sbx-1"], code3)
	}
	if len(items3) != 0 {
		t.Fatalf("run_secs 61 billed: %+v", items3)
	}
}

func TestUsageSameWindowTwiceIdempotent(t *testing.T) {
	f := newUsageFixture(t)
	_, _, code1, _ := f.report(t, nil)
	if code1 != 200 {
		t.Fatal("first report failed")
	}
	_, items2, code2, answers2 := f.report(t, nil)
	if code2 != 200 {
		t.Fatalf("repeat code = %d", code2)
	}
	if len(items2) != 0 {
		t.Fatalf("identical repeat billed again: %+v", items2)
	}
	if answers2["sbx-1"].Verdict != "continue" {
		t.Fatalf("repeat answer = %+v", answers2["sbx-1"])
	}
	_, items3, code3, answers3 := f.report(t, func(body map[string]any) {
		body["items"].([]map[string]any)[0]["run_secs"] = 10
	})
	if code3 != 200 {
		t.Fatalf("different repeat code = %d", code3)
	}
	if len(items3) != 0 {
		t.Fatalf("different repeat billed: %+v", items3)
	}
	if answers3["sbx-1"].Verdict != "continue" {
		t.Fatalf("different repeat answer = %+v", answers3["sbx-1"])
	}
}

func TestUsageHalfRoundsAwayFromZero(t *testing.T) {
	f := newUsageFixture(t)
	halfOrder := &Order{ID: "ord-half", ProviderAppID: "prov-1", SandboxID: "sbx-half", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		CPU: 2, MemGB: 0, DiskGB: 0, Rate: appauth.Rate{CPUKSecMicros: 250},
		State: OrderOpen, CreatedAt: 1, UpdatedAt: 1, OpenedAt: 1}
	if err := f.store.CreateOrder(context.Background(), halfOrder); err != nil {
		t.Fatal(err)
	}
	_, _, code, answers := f.report(t, func(body map[string]any) {
		body["items"] = []map[string]any{
			{"sandbox_id": "sbx-half", "order_id": "ord-half", "account_id": "acc-1", "cpu": 2, "mem_gb": 0, "disk_gb": 0, "run_secs": 1, "present": true, "closed": false},
		}
	})
	_ = answers
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	pending, err := f.store.PendingOutbox(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	var cpuItem *AccountItem
	for i := range pending {
		for j := range pending[i].Items {
			if pending[i].Items[j].SKU == "sandbox.cpu" {
				cpuItem = &pending[i].Items[j]
			}
		}
	}
	if cpuItem == nil {
		t.Fatal("no cpu item")
	}
	if cpuItem.AmountMicros != 1 {
		t.Fatalf("half micro did not round away from zero: %d", cpuItem.AmountMicros)
	}
}
