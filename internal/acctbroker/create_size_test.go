package acctbroker

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestCreateRefusesSizeOutOfBounds(t *testing.T) {
	cases := []struct {
		cpu, mem, disk int64
	}{
		{0, 4, 10},
		{-1, 4, 10},
		{65, 4, 10},
		{2, 0, 10},
		{2, 257, 10},
		{2, 4, 0},
		{2, 4, 1001},
	}
	for _, c := range cases {
		f := newUserFixture(t)
		f.addListings()
		f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
		code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
			b["cpu"] = c.cpu
			b["mem_gb"] = c.mem
			b["disk_gb"] = c.disk
		}), nil)
		if code != http.StatusBadRequest {
			t.Fatalf("cpu=%d mem=%d disk=%d: code %d %s", c.cpu, c.mem, c.disk, code, body)
		}
		orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
		if len(orders) != 0 {
			t.Fatalf("out-of-bounds size created an order: %+v", orders)
		}
	}
}

func TestCreateProviderSizeMismatchIs409AndCleansUp(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.answerCpuDelta = 1
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusConflict {
		t.Fatalf("size mismatch: code %d %s", code, body)
	}
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp["error"] != "size_mismatch" {
		t.Fatalf("body = %s", body)
	}
	sandbox, _ := resp["sandbox"].(map[string]any)
	order, _ := resp["order"].(map[string]any)
	if sandbox["cpu"] != float64(3) || order["cpu"] != float64(2) {
		t.Fatalf("mismatch body = %s", body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderAbandoned {
		t.Fatalf("orders = %+v", orders)
	}
	rows, err := f.store.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SandboxID == "" {
		t.Fatalf("the mismatching sandbox is not queued for deletion: %+v", rows)
	}
	if f.prov1.deletes.Load() != 0 {
		t.Fatalf("the size check sent the delete itself: %d", f.prov1.deletes.Load())
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.prov1.deletes.Load() != 1 {
		t.Fatalf("sandbox not deleted by the queue: %d", f.prov1.deletes.Load())
	}
	if f.prov1.creates.Load() != 1 {
		t.Fatalf("creates = %d", f.prov1.creates.Load())
	}
}

func TestCreateRefusesOverflowingRate(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	now := f.br.Now()
	owner, _ := crypto.GenerateKey()
	l := &Listing{AppID: "prov-huge", URL: f.srv1.URL, Registry: f.br.Registry, ChainID: f.br.ChainID,
		Owner: strings.ToLower(crypto.PubkeyToAddress(owner.PublicKey).Hex()), Nonce: "prov-huge", ExpiresAt: now.Add(time.Hour).Unix(),
		State: ListingListed, Rate: appauth.Rate{CPUKSecMicros: math.MaxInt64, MemGBKSecMicros: math.MaxInt64, DiskGBKMinMicros: math.MaxInt64},
		BrokerAppID: "broker-1", FirstListedAt: now.Unix() - 3600, CreatedAt: now.Unix(), UpdatedAt: now.Unix()}
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = "prov-huge"
	}), nil)
	if code == http.StatusOK {
		t.Fatalf("overflowing rate accepted: %d %s", code, body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 0 {
		t.Fatalf("overflow rate created an order: %+v", orders)
	}
}
