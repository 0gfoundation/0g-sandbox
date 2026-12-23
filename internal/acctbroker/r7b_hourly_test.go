package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func TestR7bMaxHourlyMicrosExcludesCostlyCandidates(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	rate := appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}
	hourly := appauth.HourlyCost(2, 4, 10, &rate)
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base",
		"max_hourly_micros": hourly - 1})
	if code != http.StatusConflict || parsed["error"] != "no_provider" {
		t.Fatalf("create under a too-low ceiling: code %d body %v", code, parsed)
	}
	if r6Excluded(parsed)["max_hourly"] != float64(2) {
		t.Fatalf("excluded counts = %v, want max_hourly=2", r6Excluded(parsed))
	}
}

func TestR7bCreateResponseCarriesSizeRateAndHourlyMicros(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	size, _ := parsed["size"].(map[string]any)
	if size == nil || size["cpu"] != float64(2) || size["mem_gb"] != float64(4) || size["disk_gb"] != float64(10) {
		t.Fatalf("create answer size = %v", parsed)
	}
	hourly := appauth.HourlyCost(2, 4, 10, &appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100})
	if parsed["hourly_micros"] != float64(hourly) {
		t.Fatalf("create answer hourly_micros = %v, want %d", parsed["hourly_micros"], hourly)
	}
	if parsed["rate"] == nil {
		t.Fatalf("create answer carries no rate: %v", parsed)
	}
}

func TestR7bListingsShowSnapshotsWithSizeAndHourlyMicros(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	resp, err := f.br.ListPublicListings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Listings []struct {
			AppID     string `json:"app_id"`
			Snapshots []struct {
				Name         string `json:"name"`
				CPU          int64  `json:"cpu"`
				MemGB        int64  `json:"mem_gb"`
				DiskGB       int64  `json:"disk_gb"`
				HourlyMicros int64  `json:"hourly_micros"`
			} `json:"snapshots"`
		} `json:"listings"`
	}
	if err := json.Unmarshal(resp, &parsed); err != nil {
		t.Fatal(err)
	}
	hourly := appauth.HourlyCost(2, 4, 10, &appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100})
	found := false
	for _, l := range parsed.Listings {
		if l.AppID != "prov-1" {
			continue
		}
		found = true
		for _, sn := range l.Snapshots {
			if sn.Name == "agentdna-base" && sn.CPU == 2 && sn.MemGB == 4 && sn.DiskGB == 10 && sn.HourlyMicros == hourly {
				return
			}
		}
		t.Fatalf("prov-1 snapshots = %+v, want agentdna-base 2/4/10 with hourly %d", l.Snapshots, hourly)
	}
	if !found {
		t.Fatal("prov-1 missing from the public listings")
	}
}
