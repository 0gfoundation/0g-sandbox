package acctbroker

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func TestD9bImpossibleSizesAreLeftOutOfThePublicList(t *testing.T) {
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	br := &Broker{Store: store, AppID: "broker-1", Now: func() time.Time { return time.Unix(1800000000, 0) }}
	l := &Listing{AppID: "prov-1", URL: "https://prov-1.example", Registry: "0x1234567890123456789012345678901234567890",
		ChainID: 16602, Owner: strings.ToLower("0x7777"), Nonce: "n", ExpiresAt: time.Now().Add(time.Hour).Unix(),
		State: ListingListed, Admission: AdmissionAdmitted, Rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		BrokerAppID: "broker-1", FirstListedAt: 1, CreatedAt: 1, UpdatedAt: 1}
	if err := store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	snaps := []SnapshotSize{
		{Name: "agentdna-base", State: "active", CPU: 2, MemGB: 4, DiskGB: 10},
		{Name: "zero-cpu", State: "active", CPU: 0, MemGB: 4, DiskGB: 10},
		{Name: "negative-cpu", State: "active", CPU: -3, MemGB: 4, DiskGB: 10},
		{Name: "negative-price", State: "active", CPU: -2, MemGB: -4, DiskGB: -10},
		{Name: "huge-cpu", State: "active", CPU: 1 << 60, MemGB: 4, DiskGB: 10},
		{Name: "huge-disk", State: "active", CPU: 2, MemGB: 4, DiskGB: 1 << 60},
	}
	if _, err := store.ReplaceProviderSnapshots(context.Background(), "prov-1", snaps); err != nil {
		t.Fatal(err)
	}
	resp, err := br.ListPublicListings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Listings []struct {
			Snapshots []struct {
				Name         string `json:"name"`
				HourlyMicros int64  `json:"hourly_micros"`
			} `json:"snapshots"`
		} `json:"listings"`
	}
	if err := json.Unmarshal(resp, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Listings) != 1 {
		t.Fatalf("public list has %d listings, want 1", len(parsed.Listings))
	}
	var names []string
	for _, sn := range parsed.Listings[0].Snapshots {
		names = append(names, sn.Name)
		if sn.HourlyMicros < 0 {
			t.Fatalf("snapshot %s is shown with a negative price", sn.Name)
		}
	}
	if len(names) != 1 || names[0] != "agentdna-base" {
		t.Fatalf("the public list shows snapshots routing would refuse: %v", names)
	}
}
