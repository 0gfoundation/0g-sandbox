package acctbroker

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func readFileBytes(p string) ([]byte, error) {
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return raw, nil
}

func (f *userFixture) envMarkerInDBFiles(marker string) (bool, error) {
	for _, p := range []string{f.dbPath, f.dbPath + "-wal"} {
		raw, err := readFileBytes(p)
		if err != nil {
			return true, err
		}
		if raw != nil && strings.Contains(string(raw), marker) {
			return true, nil
		}
	}
	return false, nil
}

func r7bCreateWithEnvMarker(t *testing.T, f *userFixture, mutate func(map[string]any)) (int, map[string]any) {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	body := map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1",
		"env": map[string]any{"SECRET": "r7b-env-at-rest-marker"}}
	if mutate != nil {
		mutate(body)
	}
	code, parsed, _ := r6Create(t, f, body)
	return code, parsed
}

func r7bAssertNoEnvMarker(t *testing.T, f *userFixture, stage string) {
	t.Helper()
	has, err := f.envMarkerInDBFiles("r7b-env-at-rest-marker")
	if err != nil {
		t.Fatal(err)
	}
	if has {
		t.Fatalf("the env marker is still in the database or its WAL after %s", stage)
	}
}

func TestR7bEnvIsGoneFromTheDatabaseOnceTheOrderOpens(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed := r7bCreateWithEnvMarker(t, f, nil)
	if code != http.StatusOK {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	r7bAssertNoEnvMarker(t, f, "open")
}

func TestR7bEnvIsGoneFromTheDatabaseAfterAbandon(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.failMode = "400"
	code, parsed := r7bCreateWithEnvMarker(t, f, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	r7bAssertNoEnvMarker(t, f, "abandon")
}

func TestR7bEnvIsGoneFromTheDatabaseAfterSizeMismatch(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.answerCpuDelta = 1
	code, parsed := r7bCreateWithEnvMarker(t, f, nil)
	if code != http.StatusConflict || parsed["error"] != "size_mismatch" {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	r7bAssertNoEnvMarker(t, f, "size mismatch")
}

func TestR7bEnvIsGoneFromTheDatabaseAfterReaperSettlement(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.oneShotStatus = http.StatusNoContent
	code, _ := r7bCreateWithEnvMarker(t, f, nil)
	if code != http.StatusBadGateway {
		t.Fatalf("create: code %d, want 502", code)
	}
	c := &clockBox{t: f.br.Now()}
	f.br.Now = c.Now
	c.advance(200 * time.Second)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderAbandoned {
		t.Fatalf("orders after the reaper = %+v", orders)
	}
	r7bAssertNoEnvMarker(t, f, "reaper settlement")
}

func TestR7bAStrayPlacingForwardRowIsSweptOnTheReaperPass(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, _ := r7bCreateWithEnvMarker(t, f, nil)
	if code != http.StatusOK {
		t.Fatal("create did not open")
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err := f.store.SavePlacingForward(context.Background(), orders[0].ID, "prov-1",
		[]byte(`{"env":{"SECRET":"r7b-env-at-rest-marker"}}`), []byte(`{}`), f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.store.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM placing_forwards`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("stray row not planted: %d", count)
	}
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.store.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM placing_forwards`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("the sweep left %d placing-forward rows behind", count)
	}
}

func TestR7bAFailingForwardDeleteFailsTheTransition(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, _ := r7bCreateWithEnvMarker(t, f, func(b map[string]any) { delete(b, "env") })
	if code != http.StatusOK {
		t.Fatalf("create: code %d", code)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err := f.store.CreateOrder(context.Background(), &Order{ID: "ord-placing-2", ProviderAppID: "prov-1",
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: orders[0].KeyID,
		CPU: 2, MemGB: 4, DiskGB: 10, State: OrderPlacing, CreatedAt: f.br.Now().Unix(), UpdatedAt: f.br.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SavePlacingForward(context.Background(), "ord-placing-2", "prov-1",
		[]byte(`{"snapshot":"agentdna-base"}`), []byte(`{}`), f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.ExecContext(context.Background(), `DROP TABLE placing_forwards`); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetOrderOpen(context.Background(), "ord-placing-2", "sbx-x", 2, 4, 10, orders[0].Rate, f.br.Now().Unix()); err == nil {
		t.Fatal("SetOrderOpen succeeded although the placing-forward delete failed")
	}
	fresh, err := f.store.GetOrder(context.Background(), "ord-placing-2")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.State == OrderOpen {
		t.Fatal("the order opened although the transaction failed")
	}
}
