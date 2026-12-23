package acctbroker

import (
	"context"
	"net/http"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"strings"
)

func TestSubmitSuspendsListingWithOutOfRangeRate(t *testing.T) {
	for _, rate := range []appauth.Rate{
		{CPUKSecMicros: -1, MemGBKSecMicros: 200, DiskGBKMinMicros: 300},
		{CPUKSecMicros: 100, MemGBKSecMicros: -1, DiskGBKMinMicros: 300},
		{CPUKSecMicros: 100, MemGBKSecMicros: 200, DiskGBKMinMicros: -1},
		{CPUKSecMicros: 1_000_000_001, MemGBKSecMicros: 200, DiskGBKMinMicros: 300},
		{CPUKSecMicros: 100, MemGBKSecMicros: 1_000_000_001, DiskGBKMinMicros: 300},
		{CPUKSecMicros: 100, MemGBKSecMicros: 200, DiskGBKMinMicros: 1_000_000_001},
	} {
		f := newListingFixture(t)
		f.br.InfoClient.(*fakeInfo).infos[f.url].Rate = rate
		f.submit("prov-1", func(b map[string]any) { b["nonce"] = strings.Repeat("n", 32) }, nil)
		l, err := f.store.GetListing(context.Background(), "prov-1")
		if err != nil {
			t.Fatalf("rate %+v: listing not stored: %v", rate, err)
		}
		if l.State != ListingSuspended {
			t.Fatalf("rate %+v: state = %s, want suspended", rate, l.State)
		}
		if f.br.trustsApp("prov-1") {
			t.Fatalf("rate %+v: suspended listing still trusted", rate)
		}
	}
}

func TestSubmitKeepsListingAtExactBound(t *testing.T) {
	f := newListingFixture(t)
	f.br.InfoClient.(*fakeInfo).infos[f.url].Rate = appauth.Rate{CPUKSecMicros: 0, MemGBKSecMicros: 1_000_000_000, DiskGBKMinMicros: 0}
	assertCode(t, f.submit("prov-1", nil, nil), http.StatusOK)
	l, _ := f.store.GetListing(context.Background(), "prov-1")
	if l.State != ListingListed {
		t.Fatalf("state = %s, want listed", l.State)
	}
}

func TestRefreshSuspendsOutOfRangeRateAndOtherBroker(t *testing.T) {
	f := newListingFixture(t)
	assertCode(t, f.submit("prov-1", nil, nil), http.StatusOK)
	f.br.InfoClient.(*fakeInfo).infos[f.url].Rate = appauth.Rate{CPUKSecMicros: -5, MemGBKSecMicros: 200, DiskGBKMinMicros: 300}
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	l, _ := f.store.GetListing(context.Background(), "prov-1")
	if l.State != ListingSuspended {
		t.Fatalf("negative rate after refresh: state = %s", l.State)
	}
	f.br.InfoClient.(*fakeInfo).infos[f.url].Rate = appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 1_000_000_001, DiskGBKMinMicros: 300}
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	l, _ = f.store.GetListing(context.Background(), "prov-1")
	if l.State != ListingSuspended {
		t.Fatalf("oversized rate after refresh: state = %s", l.State)
	}
	f.br.InfoClient.(*fakeInfo).infos[f.url].Rate = appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 200, DiskGBKMinMicros: 300}
	f.br.InfoClient.(*fakeInfo).infos[f.url].BrokerAppID = "broker-2"
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	l, _ = f.store.GetListing(context.Background(), "prov-1")
	if l.State != ListingSuspended {
		t.Fatalf("other broker after refresh: state = %s", l.State)
	}
	f.br.InfoClient.(*fakeInfo).infos[f.url].BrokerAppID = "broker-1"
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	l, _ = f.store.GetListing(context.Background(), "prov-1")
	if l.State != ListingListed {
		t.Fatalf("healthy after refresh: state = %s", l.State)
	}
}

func TestUsageRefusesOutOfAnyOrderRate(t *testing.T) {
	f := newUsageFixture(t)
	o := openOrder("ord-neg", "prov-1", "sbx-neg", "acc-1", "pr-1", "key-1")
	o.Rate = appauth.Rate{CPUKSecMicros: -7, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000}
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	raw := `{"window_start":` + itoa(1800000000-60) + `,"window_end":1800000000,"items":[` +
		`{"sandbox_id":"sbx-neg","order_id":"ord-neg","account_id":"acc-1","cpu":2,"mem_gb":4,"disk_gb":10,` +
		`"run_secs":60,"present":true,"closed":false}]}`
	_, _, answers, items, err := f.br.HandleUsage(context.Background(), "prov-1", []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.SKU == "sandbox.cpu" || it.SKU == "sandbox.mem" {
			t.Fatalf("run item billed from a negative rate: %+v", it)
		}
	}
	if answers["sbx-neg"].Verdict != "stop" {
		t.Fatalf("negative-rate order answered: %+v", answers["sbx-neg"])
	}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	if neg {
		return "-" + digits
	}
	return digits
}
