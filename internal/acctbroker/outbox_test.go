package acctbroker_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acctbroker "github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/acctbroker/accountfake"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

func newOutboxFixture(t *testing.T, failReports int) (*acctbroker.SQLiteStore, *acctbroker.Broker, *accountfake.Client, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := acctbroker.OpenSQLite(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	fakePath := filepath.Join(dir, "account.json")
	fakeFile := accountfake.File{
		Keys: map[string]accountfake.KeyEntry{
			"0xabc": {AccountID: "acc-1", PrincipalID: "pr-1", Products: []string{"sandbox"}},
		},
		Balances:    map[string]int64{"acc-1": 10000000},
		FailReports: failReports,
	}
	raw, _ := json.Marshal(fakeFile)
	if err := os.WriteFile(fakePath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	client, err := accountfake.Load(fakePath)
	if err != nil {
		t.Fatal(err)
	}
	provKey, _ := crypto.GenerateKey()
	resolver, err := appauth.NewStaticResolver("prov-1=" + crypto.PubkeyToAddress(provKey.PublicKey).Hex())
	if err != nil {
		t.Fatal(err)
	}
	br := &acctbroker.Broker{
		Store: store, AppID: "broker-1", ChainID: 16602, Registry: "0x1234567890123456789012345678901234567890",
		Accounts: client, Resolver: resolver,
		Now: func() time.Time { return time.Unix(1800000000, 0) },
	}
	now := br.Now().Unix()
	ownerKey, _ := crypto.GenerateKey()
	if err := store.UpsertListing(context.Background(), &acctbroker.Listing{AppID: "prov-1", URL: "https://p.example",
		Registry: br.Registry, ChainID: br.ChainID, Owner: strings.ToLower(crypto.PubkeyToAddress(ownerKey.PublicKey).Hex()),
		Nonce: "n", ExpiresAt: now + 3600, State: acctbroker.ListingListed, BrokerAppID: "broker-1", FirstListedAt: now - 3600,
		CreatedAt: now, UpdatedAt: now, Rate: appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 1000, DiskGBKMinMicros: 1000}}); err != nil {
		t.Fatal(err)
	}
	br.SetTrustedApp("prov-1")
	for _, sbx := range []string{"sbx-1", "sbx-2"} {
		o := tbOpenOrder("ord-"+sbx, "prov-1", sbx, "acc-1", "pr-1", "key-1")
		if err := store.CreateOrder(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	for _, tv := range []acctbroker.TripleVerdict{
		{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now},
		{AccountID: "acc-2", PrincipalID: "pr-2", KeyID: "key-2", Serve: true, RefreshedAt: now},
	} {
		if err := store.SetTripleVerdict(context.Background(), tv); err != nil {
			t.Fatal(err)
		}
	}
	return store, br, client, dir
}

func tbOpenOrder(id, prov, sbx, acc, principal, key string) *acctbroker.Order {
	return &acctbroker.Order{ID: id, ProviderAppID: prov, SandboxID: sbx, AccountID: acc, PrincipalID: principal, KeyID: key,
		CPU: 2, MemGB: 4, DiskGB: 10,
		Rate:  appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 1000, DiskGBKMinMicros: 1000},
		State: acctbroker.OrderOpen, CreatedAt: 1, UpdatedAt: 1, OpenedAt: 1}
}

func tbReportWindow(t *testing.T, br *acctbroker.Broker, windowStart int64, sbx string) (map[string]acctbroker.ItemAnswer, []acctbroker.AccountItem) {
	t.Helper()
	body := map[string]any{
		"window_start": windowStart,
		"window_end":   windowStart + 60,
		"items": []map[string]any{
			{"sandbox_id": sbx, "order_id": "ord-" + sbx, "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": false},
		},
	}
	raw, _ := json.Marshal(body)
	code, _, answers, items, err := br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	return answers, items
}

func tbReportWindowMulti(t *testing.T, br *acctbroker.Broker, windowStart int64) (map[string]acctbroker.ItemAnswer, []acctbroker.AccountItem) {
	t.Helper()
	body := map[string]any{
		"window_start": windowStart,
		"window_end":   windowStart + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-sbx-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": false},
			{"sandbox_id": "sbx-3", "order_id": "ord-sbx-3", "account_id": "acc-2", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": false},
		},
	}
	raw, _ := json.Marshal(body)
	code, _, answers, items, err := br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	return answers, items
}

func TestOutboxDrainsInOrderWithSameEventIDs(t *testing.T) {
	// The call with all three windows and the one with the first of them fail; that ends the account's pass.
	store, br, client, _ := newOutboxFixture(t, 2)
	_, items1 := tbReportWindow(t, br, 1800000000-180, "sbx-1")
	_, items2 := tbReportWindow(t, br, 1800000000-120, "sbx-1")
	_, items3 := tbReportWindow(t, br, 1800000000-60, "sbx-2")
	all := append(append([]acctbroker.AccountItem{}, items1...), append(items2, items3...)...)
	if len(all) == 0 {
		t.Fatal("no billed items")
	}
	if err := br.DrainOutbox(context.Background(), 10); err == nil {
		t.Fatal("drain with failing client should error")
	}
	pending, err := store.PendingOutbox(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 3 {
		t.Fatalf("windows lost after failures: %d", len(pending))
	}
	if err := br.DrainOutbox(context.Background(), 10); err != nil {
		t.Fatalf("second drain: %v", err)
	}
	pending, _ = store.PendingOutbox(context.Background(), 10)
	if len(pending) != 0 {
		t.Fatalf("outbox not drained: %d", len(pending))
	}
	applied := client.AppliedEventIDs()
	for _, it := range all {
		if !applied[it.EventID] {
			t.Fatalf("event %s never applied", it.EventID)
		}
	}
	if len(applied) != len(all) {
		t.Fatalf("double-send: applied %d, billed %d", len(applied), len(all))
	}
	expected := int64(0)
	for _, it := range all {
		expected += it.AmountMicros
	}
	if bal := client.Balance("acc-1"); bal != 10000000-expected {
		t.Fatalf("balance = %d, want %d", bal, 10000000-expected)
	}
}

func TestStoppedAccountAnswersStopForItsSandboxesOnly(t *testing.T) {
	store, br, _, _ := newOutboxFixture(t, 0)
	if err := store.CreateOrder(context.Background(), tbOpenOrder("ord-sbx-3", "prov-1", "sbx-3", "acc-2", "pr-2", "key-2")); err != nil {
		t.Fatal(err)
	}
	now := br.Now().Unix()
	if err := store.SetTripleVerdict(context.Background(), acctbroker.TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: false, Reason: "non_payment", RefreshedAt: now}); err != nil {
		t.Fatal(err)
	}
	answers, items := tbReportWindowMulti(t, br, 1800000000-60)
	if answers["sbx-1"].Verdict != "stop" || answers["sbx-1"].Reason != "non_payment" {
		t.Fatalf("sbx-1 = %+v", answers["sbx-1"])
	}
	if answers["sbx-3"].Verdict != "continue" {
		t.Fatalf("sbx-3 = %+v", answers["sbx-3"])
	}
	billedStopped := 0
	for _, it := range items {
		if it.AccountID == "acc-1" {
			billedStopped++
		}
	}
	if billedStopped == 0 {
		t.Fatal("usage for the stopped account was not billed")
	}
	pending, err := store.PendingOutbox(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range pending {
		if e.SandboxID == "sbx-1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("stopped account items missing from the outbox: %+v", pending)
	}
}

func TestSuspensionFeedRereadsTripleVerdicts(t *testing.T) {
	store, br, client, _ := newOutboxFixture(t, 0)
	client.SetStopped("acc-1", true, "non_payment")
	client.PushEvent(accountfake.FeedEvent{AccountID: "acc-1", Type: "suspension", Reason: "non_payment"})
	if err := br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	tv, ok := tripleOf(t, store, "acc-1", "pr-1", "key-1")
	if !ok || tv.Serve || tv.Reason != "non_payment" {
		t.Fatalf("suspension applied = %+v", tv)
	}
	client.SetStopped("acc-1", false, "")
	client.PushEvent(accountfake.FeedEvent{AccountID: "acc-1", Type: "suspension", Reason: "cleared"})
	if err := br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	tv, ok = tripleOf(t, store, "acc-1", "pr-1", "key-1")
	if !ok || !tv.Serve {
		t.Fatalf("cleared suspension = %+v", tv)
	}
}

func tripleOf(t *testing.T, store *acctbroker.SQLiteStore, account, principal, key string) (acctbroker.TripleVerdict, bool) {
	t.Helper()
	triples, err := store.TripleVerdicts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tv := range triples {
		if tv.AccountID == account && tv.PrincipalID == principal && tv.KeyID == key {
			return tv, true
		}
	}
	return acctbroker.TripleVerdict{}, false
}

func TestReclaimCheck(t *testing.T) {
	_, br, client, _ := newOutboxFixture(t, 0)
	client.SetReclaim("acc-1", true)
	got, err := br.ReclaimCheck(context.Background(), "acc-1")
	if err != nil || !got {
		t.Fatalf("reclaim = %v %v", got, err)
	}
	got2, err := br.ReclaimCheck(context.Background(), "acc-2")
	if err != nil || got2 {
		t.Fatalf("reclaim2 = %v %v", got2, err)
	}
}
