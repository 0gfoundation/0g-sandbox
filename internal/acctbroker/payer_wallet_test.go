package acctbroker

import (
	"context"
	"path/filepath"
	"testing"
)

const walletOfTheTest = "0x00000000000000000000000000000000000000aa"

func walletStore(t *testing.T, path string) *SQLiteStore {
	t.Helper()
	store, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestAnOlderDatabaseKnowsTheWalletOfItsOrders(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "broker.db")
	store := walletStore(t, path)
	for id, key := range map[string]string{
		"with-address": "0x00000000000000000000000000000000000000AA",
		"with-uuid":    "0198f0c2-3f1e-7c55-9d0a-5a4f1f9f9f01",
	} {
		if err := store.CreateOrder(ctx, &Order{ID: id, ProviderAppID: "prov-1", SandboxID: "sb-" + id, AccountID: "acc-1",
			PrincipalID: "pr-1", KeyID: key, State: OrderOpen, CreatedAt: 1, UpdatedAt: 1, OpenedAt: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(`DROP INDEX orders_of_wallet; ALTER TABLE orders DROP COLUMN key_address`); err != nil {
		t.Fatal(err)
	}
	store.Close()

	again := walletStore(t, path)
	for id, want := range map[string]string{"with-address": walletOfTheTest, "with-uuid": ""} {
		o, err := again.GetOrder(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if o.KeyAddress != want {
			t.Errorf("%s: wallet %q, want %q", id, o.KeyAddress, want)
		}
	}
}

func TestAStartWritesItsWalletAndARefusedOneGivesTheOldOneBack(t *testing.T) {
	ctx := context.Background()
	store := walletStore(t, filepath.Join(t.TempDir(), "broker.db"))
	if err := store.CreateOrder(ctx, &Order{ID: "o1", ProviderAppID: "prov-1", SandboxID: "sb-1", AccountID: "acc-1",
		PrincipalID: "pr-1", KeyID: "key-1", KeyAddress: "0xfirst", State: OrderOpen, CreatedAt: 1, UpdatedAt: 1, OpenedAt: 1}); err != nil {
		t.Fatal(err)
	}
	before, err := store.StartOrder(ctx, "o1", TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-2", KeyID: "key-2",
		Serve: true, PayerID: "acc-boss", RefreshedAt: 100}, KeyState{}, "0xsecond", "", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	o, err := store.GetOrder(ctx, "o1")
	if err != nil || o.KeyAddress != "0xsecond" || o.KeyID != "key-2" {
		t.Fatalf("after the start: %+v %v", o, err)
	}
	rows, err := store.TripleVerdicts(ctx)
	if err != nil || len(rows) != 1 || rows[0].PayerID != "acc-boss" {
		t.Fatalf("the stored verdict: %+v %v", rows, err)
	}
	if err := store.UndoStart(ctx, before, 101); err != nil {
		t.Fatal(err)
	}
	o, err = store.GetOrder(ctx, "o1")
	if err != nil || o.KeyAddress != "0xfirst" || o.KeyID != "key-1" {
		t.Fatalf("after the refusal: %+v %v", o, err)
	}
}
