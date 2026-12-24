package acctbroker

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func ageFixture(t *testing.T, ageAgo time.Duration, runSecs int64) (int, map[string]ItemAnswer, []AccountItem) {
	t.Helper()
	f := newUsageFixture(t)
	f.br.Now = func() time.Time { return time.Unix(1800000000, 0) }
	widenFirstListed(t, f)
	windowStart := int64(1800000000) - int64(ageAgo/time.Second)
	windowStart -= windowStart % 60
	body := map[string]any{
		"window_start": windowStart, "window_end": windowStart + 60,
		"items": []map[string]any{{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1",
			"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": runSecs, "present": true, "closed": false}},
	}
	raw, _ := json.Marshal(body)
	code, resp, answers, billed, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil {
		t.Fatalf("handle usage: %d %s %v", code, resp, err)
	}
	return code, answers, billed
}

func TestReportAgeLimitSixHoursTen(t *testing.T) {
	for _, tc := range []struct {
		age  time.Duration
		want int
	}{
		{time.Hour, 200},
		{6 * time.Hour, 200},
		{6*time.Hour + 9*time.Minute, 200},
		{6*time.Hour + 11*time.Minute, 400},
	} {
		code, answers, _ := ageFixture(t, tc.age, 60)
		if code != tc.want {
			t.Fatalf("a window %s old: %d, want %d", tc.age, code, tc.want)
		}
		if code == 200 && answers["sbx-1"] != (ItemAnswer{Verdict: "continue"}) {
			t.Fatalf("a window %s old answered %v", tc.age, answers["sbx-1"])
		}
	}
}

func TestAfterABreakOfFiveHoursEveryWindowIsChargedOnce(t *testing.T) {
	f := newUsageFixture(t)
	f.br.Now = func() time.Time { return time.Unix(1800000000, 0) }
	widenFirstListed(t, f)
	charge := func(start int64) []AccountItem {
		body := map[string]any{"window_start": start, "window_end": start + 60,
			"items": []map[string]any{{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1",
				"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 30, "present": true, "closed": false}}}
		raw, _ := json.Marshal(body)
		code, resp, _, billed, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
		if err != nil || code != 200 {
			t.Fatalf("report at %d: %d %s %v", start, code, resp, err)
		}
		return billed
	}
	first := charge(1800000000 - 5*3600)
	if got := qtyOf(first, "sandbox.cpu"); got != 60000 {
		t.Fatalf("the window after the break charged %d", got)
	}
	again := charge(1800000000 - 5*3600)
	if len(again) != 0 || qtyOf(again, "sandbox.cpu") != 0 {
		t.Fatalf("a repeat was charged again: %+v", again)
	}
}

type priced struct {
	oldRate  appauth.Rate
	newRate  appauth.Rate
	oldSnaps []SnapshotSize
	newSnaps []SnapshotSize
	listed   bool
}

func runPriceCheck(t *testing.T, c priced) *stopAlerter {
	t.Helper()
	f := newUsageFixture(t)
	now := f.br.Now()
	state := ListingState("suspended")
	if c.listed {
		state = ListingListed
	}
	l := &Listing{AppID: "prov-p", URL: "https://prov-p.example", Registry: f.br.Registry, ChainID: f.br.ChainID,
		Owner: "0xowner", Nonce: "n1",
		ExpiresAt: now.Add(time.Hour).Unix(), State: state, Rate: c.oldRate, BrokerAppID: "broker-1",
		FirstListedAt: now.Unix() - 3600, CreatedAt: now.Unix(), UpdatedAt: now.Unix(), Admission: AdmissionAdmitted}
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), "prov-p", c.oldSnaps); err != nil {
		t.Fatal(err)
	}
	rec := &stopAlerter{}
	f.br.SetAlerter(rec)
	fresh, err := f.store.GetListing(context.Background(), "prov-p")
	if err != nil {
		t.Fatal(err)
	}
	find := finding{info: &ProviderInfo{Rate: c.newRate, BrokerAppID: "broker-1"}, snaps: c.newSnaps, answered: true}
	f.br.storeFinding(context.Background(), *fresh, "", find)
	return rec
}

func TestProviderPriceRaisedAlert(t *testing.T) {
	oldSnaps := []SnapshotSize{{Name: "agentdna-base", CPU: 2, MemGB: 4, DiskGB: 10}}
	for _, tc := range []struct {
		name     string
		c        priced
		wantBool int
	}{
		{name: "49 per cent is no alert", c: priced{oldRate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
			newRate: appauth.Rate{CPUKSecMicros: 149, MemGBKSecMicros: 149, DiskGBKMinMicros: 149}, oldSnaps: oldSnaps,
			newSnaps: oldSnaps, listed: true}, wantBool: 0},
		{name: "50 per cent alerts", c: priced{oldRate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
			newRate: appauth.Rate{CPUKSecMicros: 150, MemGBKSecMicros: 150, DiskGBKMinMicros: 150}, oldSnaps: oldSnaps,
			newSnaps: oldSnaps, listed: true}, wantBool: 1},
		{name: "a lower price does not alert", c: priced{oldRate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
			newRate: appauth.Rate{CPUKSecMicros: 50, MemGBKSecMicros: 50, DiskGBKMinMicros: 50}, oldSnaps: oldSnaps,
			newSnaps: oldSnaps, listed: true}, wantBool: 0},
		{name: "a new snapshot does not alert", c: priced{oldRate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
			newRate:  appauth.Rate{CPUKSecMicros: 200, MemGBKSecMicros: 200, DiskGBKMinMicros: 200},
			oldSnaps: oldSnaps, newSnaps: []SnapshotSize{{Name: "beta", CPU: 2, MemGB: 4, DiskGB: 10}}, listed: true}, wantBool: 0},
		{name: "from free to anything alerts", c: priced{oldRate: appauth.Rate{},
			newRate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}, oldSnaps: oldSnaps,
			newSnaps: oldSnaps, listed: true}, wantBool: 1},
		{name: "the same price again does not alert", c: priced{oldRate: appauth.Rate{CPUKSecMicros: 150, MemGBKSecMicros: 150, DiskGBKMinMicros: 150},
			newRate: appauth.Rate{CPUKSecMicros: 150, MemGBKSecMicros: 150, DiskGBKMinMicros: 150}, oldSnaps: oldSnaps,
			newSnaps: oldSnaps, listed: true}, wantBool: 0},
		{name: "a provider that stays free does not alert", c: priced{oldRate: appauth.Rate{}, newRate: appauth.Rate{}, oldSnaps: oldSnaps,
			newSnaps: oldSnaps, listed: true}, wantBool: 0},
		{name: "a provider that was not listed does not alert", c: priced{oldRate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
			newRate: appauth.Rate{CPUKSecMicros: 300, MemGBKSecMicros: 300, DiskGBKMinMicros: 300}, oldSnaps: oldSnaps,
			newSnaps: oldSnaps, listed: false}, wantBool: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := runPriceCheck(t, tc.c)
			if got := rec.ofKind(alert.KindProviderPriceRaised); got != tc.wantBool {
				t.Fatalf("alerts of the kind = %d, want %d", got, tc.wantBool)
			}
		})
	}
}

func TestTwoRaisedSnapshotsMakeOneAlert(t *testing.T) {
	oldSnaps := []SnapshotSize{{Name: "a", CPU: 2, MemGB: 4, DiskGB: 10}, {Name: "b", CPU: 1, MemGB: 1, DiskGB: 1}}
	newSnaps := []SnapshotSize{{Name: "a", CPU: 4, MemGB: 8, DiskGB: 10}, {Name: "b", CPU: 2, MemGB: 2, DiskGB: 2}}
	rec := runPriceCheck(t, priced{oldRate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		newRate:  appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		oldSnaps: oldSnaps, newSnaps: newSnaps, listed: true})
	if got := rec.ofKind(alert.KindProviderPriceRaised); got != 1 {
		t.Fatalf("two raised snapshots made %d alerts", got)
	}
}

func widenFirstListed(t *testing.T, f *usageFixture) {
	t.Helper()
	l, err := f.store.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	l.FirstListedAt -= 7 * 3600
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE orders SET created_at=created_at-?`, 7*3600); err != nil {
		t.Fatal(err)
	}
}
