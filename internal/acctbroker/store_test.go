package acctbroker

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	appauth "github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func openTestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	dir := t.TempDir()
	s, err := OpenSQLite(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestUsageWindowKeyUnique(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	item, _ := json.Marshal(UsageItem{SandboxID: "sbx-1", RunSecs: 30})
	amounts, _ := json.Marshal([]AccountItem{})
	a := ItemAnswer{Verdict: "continue"}
	ansJSON, _ := json.Marshal(a)
	err := s.InsertUsageWindow(ctx, "prov-1", "sbx-1", 1000, item, amounts, ansJSON, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = s.InsertUsageWindow(ctx, "prov-1", "sbx-1", 1000, item, amounts, ansJSON, nil)
	if err == nil {
		t.Fatal("duplicate window accepted")
	}
	err = s.InsertUsageWindow(ctx, "prov-1", "sbx-2", 1000, item, amounts, ansJSON, nil)
	if err != nil {
		t.Fatalf("different sandbox should be accepted: %v", err)
	}
	err = s.InsertUsageWindow(ctx, "prov-1", "sbx-1", 1060, item, amounts, ansJSON, nil)
	if err != nil {
		t.Fatalf("different window should be accepted: %v", err)
	}
}

func TestOrderStateMovesOnlyForward(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	o := &Order{
		ID: "ord-1", ProviderAppID: "prov-1", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		CPU: 2, MemGB: 4, DiskGB: 10,
		Rate:  appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 200, DiskGBKMinMicros: 300},
		State: OrderPlacing, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := s.CreateOrder(ctx, o); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOrderForward(ctx, "ord-1", OrderPlacing, 2); err == nil {
		t.Fatal("placing to placing accepted")
	}
	if err := s.SetOrderForward(ctx, "ord-1", OrderOpen, 2); err != nil {
		t.Fatalf("placing to open: %v", err)
	}
	if err := s.SetOrderForward(ctx, "ord-1", OrderPlacing, 3); err == nil {
		t.Fatal("move back to placing accepted")
	}
	if err := s.SetOrderForward(ctx, "ord-1", OrderOpen, 3); err == nil {
		t.Fatal("open to open accepted")
	}
	if err := s.SetOrderForward(ctx, "ord-1", OrderClosed, 3); err != nil {
		t.Fatalf("open to closed: %v", err)
	}
	if err := s.SetOrderForward(ctx, "ord-1", OrderAbandoned, 4); err == nil {
		t.Fatal("closed to abandoned accepted")
	}
	if err := s.SetOrderForward(ctx, "ord-1", OrderOpen, 4); err == nil {
		t.Fatal("closed to open accepted")
	}
	got, err := s.GetOrder(ctx, "ord-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != OrderClosed {
		t.Fatalf("state = %s", got.State)
	}
	if got.ClosedAt == 0 {
		t.Fatal("closed_at not set")
	}
}

func TestOrderSandboxIdUniquePerProvider(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	mkOrder := func(id string) *Order {
		return &Order{ID: id, ProviderAppID: "prov-1", AccountID: "acc-1", PrincipalID: "pr-1",
			State: OrderPlacing, CreatedAt: 1, UpdatedAt: 1}
	}
	a := mkOrder("ord-1")
	if err := s.SetOrderOpen(ctx, "ord-1", "sbx-1", 0, 0, 0, appauth.Rate{}, 1000); err == nil {
		t.Fatal("setting open before create")
	}
	if err := s.CreateOrder(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOrderOpen(ctx, "ord-1", "sbx-1", 2, 4, 10, a.Rate, 1000); err != nil {
		t.Fatal(err)
	}
	b := mkOrder("ord-2")
	if err := s.CreateOrder(ctx, b); err != nil {
		t.Fatal(err)
	}
	err := s.SetOrderOpen(ctx, "ord-2", "sbx-1", 2, 4, 10, appauth.Rate{}, 1000)
	if err == nil {
		t.Fatal("duplicate sandbox per provider accepted")
	}
}

func TestAbandonedOrderNewSandboxAllowed(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	o := &Order{ID: "ord-1", ProviderAppID: "prov-1", AccountID: "acc-1", PrincipalID: "pr-1",
		CPU: 1, MemGB: 1, DiskGB: 1, State: OrderPlacing, CreatedAt: 1, UpdatedAt: 1}
	if err := s.CreateOrder(ctx, o); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOrderForward(ctx, "ord-1", OrderAbandoned, 2); err != nil {
		t.Fatal(err)
	}
	o2 := &Order{ID: "ord-2", ProviderAppID: "prov-1", AccountID: "acc-1", PrincipalID: "pr-1",
		CPU: 1, MemGB: 1, DiskGB: 1, State: OrderPlacing, CreatedAt: 3, UpdatedAt: 3}
	if err := s.CreateOrder(ctx, o2); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOrderOpen(ctx, "ord-2", "sbx-1", 1, 1, 1, appauth.Rate{}, 1000); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateIdempotent(t *testing.T) {
	s := openTestStore(t)
	if err := s.Migrate(); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
}
