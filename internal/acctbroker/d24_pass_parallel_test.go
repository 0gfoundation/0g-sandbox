package acctbroker

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func d24Listing(t *testing.T, s Store, appID string, now time.Time) {
	t.Helper()
	l := &Listing{AppID: appID, URL: "https://" + appID + ".example", Registry: "0x1234567890123456789012345678901234567890", ChainID: 16602,
		Owner: "0x1234567890123456789012345678901234567890", Nonce: appID, ExpiresAt: now.Add(time.Hour).Unix(),
		State: ListingListed, Rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		BrokerAppID: "broker-1", FirstListedAt: now.Unix() - 3600, CreatedAt: now.Unix(), UpdatedAt: now.Unix()}
	if err := s.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
}

func d24Providers(t *testing.T, f *userFixture, n int) time.Time {
	t.Helper()
	now := f.br.Now()
	for i := 0; i < n; i++ {
		d24Listing(t, f.store, fmt.Sprintf("prov-%03d", i), now)
	}
	return now
}

func TestDeleteOneHangingProviderStarvesNoOtherProvider(t *testing.T) {
	f := newUserFixture(t)
	now := d24Providers(t, f, 200)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if err := f.store.EnqueueProviderDelete(ctx, fmt.Sprintf("ord-h-%d", i), "prov-000", fmt.Sprintf("sbx-h-%d", i), []byte(`{}`), now.Unix()-100); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i < 200; i++ {
		prov := fmt.Sprintf("prov-%03d", i)
		if err := f.store.EnqueueProviderDelete(ctx, "ord-"+prov, prov, "sbx-"+prov, []byte(`{}`), now.Unix()-10); err != nil {
			t.Fatal(err)
		}
	}
	var served atomic.Int64
	release := make(chan struct{})
	var hangCount atomic.Int64
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) {
		if c.listing.AppID == "prov-000" {
			hangCount.Add(1)
			<-release
			return 0, nil, fmt.Errorf("timeout")
		}
		served.Add(1)
		return 200, []byte(`{}`), nil
	}}
	f.br.ProviderGateway = gw
	f.br.PassDeadline = 10 * time.Second
	passDone := make(chan error, 1)
	start := time.Now()
	go func() { passDone <- f.br.ProcessProviderDeletes(ctx) }()
	deadline := time.After(5 * time.Second)
	for {
		if got := served.Load(); got == 199 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("only %d of 199 other providers' deletes were sent within 5s (hanging rows: %d)", served.Load(), hangCount.Load())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if d := time.Since(start); d >= 5*time.Second {
		t.Fatalf("the other providers' deletes took %s", d)
	}
	close(release)
	<-passDone
}

func TestReapOneHangingProviderStarvesNoOtherProvider(t *testing.T) {
	f := newUserFixture(t)
	now := d24Providers(t, f, 200)
	ctx := context.Background()
	mk := func(id, prov string) {
		o := openOrder(id, prov, "", "acc-1", "pr-1", "key-1")
		o.State = OrderPlacing
		o.CreatedAt, o.UpdatedAt = now.Unix()-400, now.Unix()-400
		if err := f.store.CreateOrder(ctx, o); err != nil {
			t.Fatal(err)
		}
		if err := f.store.SavePlacingForward(ctx, id, prov, []byte(`{}`), []byte(`{}`), now.Unix()-400); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		mk(fmt.Sprintf("ord-h-%d", i), "prov-000")
	}
	for i := 1; i < 200; i++ {
		prov := fmt.Sprintf("prov-%03d", i)
		mk("ord-"+prov, prov)
	}
	var served atomic.Int64
	release := make(chan struct{})
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) {
		if c.listing.AppID == "prov-000" {
			<-release
			return 0, nil, fmt.Errorf("timeout")
		}
		served.Add(1)
		return 503, []byte(`{}`), nil
	}}
	f.br.ProviderGateway = gw
	f.br.PassDeadline = 10 * time.Second
	passDone := make(chan error, 1)
	start := time.Now()
	go func() { passDone <- f.br.ReapPlacingOrders(ctx) }()
	deadline := time.After(5 * time.Second)
	for {
		if got := served.Load(); got == 199 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("only %d of 199 other providers were reaped within 5s", served.Load())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if d := time.Since(start); d >= 5*time.Second {
		t.Fatalf("the other providers' reaping took %s", d)
	}
	close(release)
	<-passDone
}

func TestLeftoverDeletesAreCappedAtThreePerOrder(t *testing.T) {
	f := newUsageFixture(t)
	b10AbandonedOrder(t, f, "ord-dead", "acc-1", "pr-1", "key-1")
	items := []map[string]any{}
	for i := 0; i < 2000; i++ {
		items = append(items, b10LeftoverItem(fmt.Sprintf("sbx-%06d", i), "ord-dead", "acc-1"))
	}
	rec := &d10Alerter{}
	f.br.SetAlerter(rec)
	_, _, code, _ := b10Report(t, f, items)
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	rows := b10DeleteRows(t, f)
	if len(rows) != 3 {
		t.Fatalf("delete rows queued for one order: %d, want 3", len(rows))
	}
	alerts := rec.ofKind(alert.Kind("leftover_delete_cap"))
	if len(alerts) != 1 {
		t.Fatalf("cap alerts: %d, want 1", len(alerts))
	}
}
