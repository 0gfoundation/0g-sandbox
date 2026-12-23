package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func ar2Create(t *testing.T, f *userFixture, body map[string]any) (int, map[string]any) {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	raw, _ := json.Marshal(body)
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
	var parsed map[string]any
	json.Unmarshal(resp, &parsed)
	return code, parsed
}

func TestAR2SealedOnlyRefusesOtherTypes(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	for _, bad := range []any{"yes", 1, []bool{true}} {
		code, parsed := ar2Create(t, f, map[string]any{"snapshot": "agentdna-base", "sealed_only": bad})
		if code != http.StatusBadRequest || parsed["field"] != "sealed_only" {
			t.Fatalf("sealed_only %v: code %d body %v", bad, code, parsed)
		}
	}
}

func TestAR2RegionsAreRefusedWhenEmptyOrUnknown(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	for _, bad := range []any{[]string{}, []string{"eu-west", "narnia"}, "eu-west", []string{""}} {
		code, parsed := ar2Create(t, f, map[string]any{"snapshot": "agentdna-base", "regions": bad})
		if code != http.StatusBadRequest || parsed["field"] != "regions" {
			t.Fatalf("regions %v: code %d body %v", bad, code, parsed)
		}
	}
}

func TestAR2KnownWishesAreAccepted(t *testing.T) {
	f := newUserFixture(t)
	ar2Store(t, f)
	for _, good := range []map[string]any{
		{"snapshot": "gang"},
		{"snapshot": "gang", "sealed": true, "regions": []string{"eu-west"}},
		{"snapshot": "gang", "regions": []string{"eu-west", "eu-central"}, "sealed": true, "sealed_only": true},
		{"snapshot": "gang", "sealed_only": false},
	} {
		code, parsed := ar2Create(t, f, good)
		if code != http.StatusOK {
			t.Fatalf("wish %v: code %d body %v", good["regions"], code, parsed)
		}
	}
}

type ar2Provider struct {
	id       string
	state    ListingState
	sealed   bool
	region   string
	cpuRate  int64
}

var ar2Providers = []ar2Provider{
	{id: "p1", state: ListingListed, cpuRate: 100},
	{id: "p2", state: ListingListed, sealed: true, region: "eu-west", cpuRate: 200},
	{id: "p3", state: ListingSuspended, cpuRate: 50},
	{id: "p4", state: ListingListed, sealed: true, cpuRate: 300},
	{id: "p5", state: ListingListed, region: "eu-central", cpuRate: 400},
	{id: "p6", state: ListingListed, cpuRate: 500},
}

func ar2Store(t *testing.T, f *userFixture) map[string]*fakeProviderServer {
	t.Helper()
	resolver, err := appauth.NewStaticResolver("broker-1=" + f.br.SignerAddress.Hex())
	if err != nil {
		t.Fatal(err)
	}
	now := f.br.Now()
	provided := map[string]*fakeProviderServer{}
	for _, p := range ar2Providers {
		prov := &fakeProviderServer{appID: p.id, rate: appauth.Rate{CPUKSecMicros: p.cpuRate, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}
		prov.snapshots.Store(`[{"name":"gang","state":"active","cpu":2,"mem":4,"disk":10}]`)
		srv := httptest.NewServer(testProviderHandler(prov, resolver, newTestNonceStore(), t))
		t.Cleanup(srv.Close)
		provided[p.id] = prov
		l := &Listing{AppID: p.id, URL: srv.URL, Registry: f.br.Registry, ChainID: f.br.ChainID,
			Owner: strings.ToLower(f.ownerAddr.Hex()), Nonce: p.id, ExpiresAt: now.Add(time.Hour).Unix(),
			State: p.state, Rate: prov.rate, SealedOnly: p.sealed, Region: p.region, BrokerAppID: "broker-1",
			FirstListedAt: now.Unix() - 3600, CreatedAt: now.Unix(), UpdatedAt: now.Unix()}
		if err := f.store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
		snaps := []SnapshotSize{{Name: "gang", State: "active", CPU: 2, MemGB: 4, DiskGB: 10}}
		if _, err := f.store.ReplaceProviderSnapshots(context.Background(), p.id, snaps); err != nil {
			t.Fatal(err)
		}
	}
	return provided
}

func ar2CheckRow(t *testing.T, parsed map[string]any, want map[string]float64, providers int) {
	t.Helper()
	counts, _ := parsed["excluded"].(map[string]any)
	if counts == nil {
		t.Fatalf("no excluded map: %v", parsed)
	}
	for _, key := range []string{"not_listed", "sealed", "sealed_only", "regions", "providers", "max_rate", "snapshot", "max_hourly"} {
		if _, ok := counts[key]; !ok {
			t.Fatalf("excluded has no %q: %v", key, counts)
		}
	}
	sum := float64(0)
	for name, raw := range counts {
		v, _ := raw.(float64)
		if w, named := want[name]; named {
			if w != v {
				t.Fatalf("excluded[%q] = %v, want %v (whole map %v)", name, raw, w, counts)
			}
		} else if v != 0 {
			t.Fatalf("excluded[%q] = %v, want 0 (whole map %v)", name, raw, counts)
		}
		sum += v
	}
	if int(sum) != providers {
		t.Fatalf("excluded sums to %d, want %d: %v", int(sum), providers, counts)
	}
}

func TestAR2ExcludedCountsEveryProviderOnce(t *testing.T) {
	rows := []struct {
		name string
		body map[string]any
		want map[string]float64
	}{
		{"no wishes", map[string]any{"snapshot": "missing"},
			map[string]float64{"not_listed": 1, "sealed": 2, "snapshot": 3}},
		{"a sealed create", map[string]any{"sealed": true, "snapshot": "missing"},
			map[string]float64{"not_listed": 1, "snapshot": 5}},
		{"sealed_only", map[string]any{"sealed": true, "sealed_only": true, "snapshot": "missing"},
			map[string]float64{"not_listed": 1, "sealed_only": 3, "snapshot": 2}},
		{"regions", map[string]any{"sealed": true, "regions": []string{"eu-west"}, "snapshot": "missing"},
			map[string]float64{"not_listed": 1, "regions": 4, "snapshot": 1}},
		{"sealed_only and regions", map[string]any{"sealed": true, "sealed_only": true, "regions": []string{"eu-west"}, "snapshot": "missing"},
			map[string]float64{"not_listed": 1, "sealed_only": 3, "regions": 1, "snapshot": 1}},
		{"sealed only false is no wish", map[string]any{"sealed": true, "sealed_only": false, "snapshot": "missing"},
			map[string]float64{"not_listed": 1, "snapshot": 5}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			f := newUserFixture(t)
			ar2Store(t, f)
			code, parsed := ar2Create(t, f, row.body)
			if code != http.StatusConflict || parsed["error"] != "no_provider" {
				t.Fatalf("row %s: code %d body %v", row.name, code, parsed)
			}
			ar2CheckRow(t, parsed, row.want, len(ar2Providers))
		})
	}
}

func TestAR2SealedOnlyWishRoutesToSealedProviders(t *testing.T) {
	f := newUserFixture(t)
	ar2Store(t, f)
	code, parsed := ar2Create(t, f, map[string]any{"sealed": true, "sealed_only": true, "snapshot": "gang"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	if parsed["provider_app_id"] != "p2" {
		t.Fatalf("provider = %v", parsed["provider_app_id"])
	}
}

func TestAR2RegionWishRoutesToProvidersThatClaimIt(t *testing.T) {
	f := newUserFixture(t)
	ar2Store(t, f)
	code, parsed := ar2Create(t, f, map[string]any{"regions": []string{"eu-central"}, "snapshot": "gang"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	if parsed["provider_app_id"] != "p5" {
		t.Fatalf("provider = %v", parsed["provider_app_id"])
	}
}
