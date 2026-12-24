package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func entriesEqualPrices(t *testing.T, name string, row map[string]any, rate appauth.Rate) {
	t.Helper()
	running := appauth.HourlyCost(2, 4, 10, &rate)
	stopped := appauth.HourlyCost(0, 0, 10, &rate)
	if got, _ := row["hourly_micros"].(float64); int64(got) != running {
		t.Fatalf("%s hourly_micros = %v, want %d", name, row["hourly_micros"], running)
	}
	if got, _ := row["stopped_hourly_micros"].(float64); int64(got) != stopped {
		t.Fatalf("%s stopped_hourly_micros = %v, want %d", name, row["stopped_hourly_micros"], stopped)
	}
}

func TestEveryRouteShowsTheSamePrices(t *testing.T) {
	f := stopTestFixture(t)
	setStopClock(f, stopTestT0)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	var created map[string]any
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	code, body = f.call(t, http.MethodGet, "/api/sandbox", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list: %d %s", code, body)
	}
	var list []map[string]any
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("list = %s", body)
	}
	sbx, _ := list[0]["id"].(string)
	code, body = f.call(t, http.MethodGet, "/api/sandbox/"+sbx, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("get: %d %s", code, body)
	}
	var one map[string]any
	if err := json.Unmarshal(body, &one); err != nil {
		t.Fatal(err)
	}
	code, body = f.call(t, http.MethodGet, "/v1/account", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("account: %d %s", code, body)
	}
	var account map[string]any
	if err := json.Unmarshal(body, &account); err != nil {
		t.Fatal(err)
	}
	sandboxes, _ := account["sandboxes"].([]any)
	if len(sandboxes) != 1 {
		t.Fatalf("account sandboxes = %v", account["sandboxes"])
	}
	inAccount, _ := sandboxes[0].(map[string]any)
	rate := appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}
	for name, row := range map[string]map[string]any{"create": created, "list": list[0], "get": one, "account": inAccount} {
		entriesEqualPrices(t, name, row, rate)
	}
	for _, field := range []string{"provider_app_id", "ordered_at", "rate"} {
		if _, ok := one[field]; !ok {
			t.Fatalf("the get answer lacks %s: %v", field, one)
		}
	}
}

func TestZeroRatesPriceAStoppedSandboxAtZero(t *testing.T) {
	f := stopTestFixture(t)
	now := f.br.Now()
	l := &Listing{AppID: "prov-zero", URL: "https://prov-zero.example", Registry: f.br.Registry, ChainID: f.br.ChainID,
		Owner: strings.ToLower(f.ownerAddr.Hex()), Nonce: "prov-zero", ExpiresAt: now.Add(time.Hour).Unix(),
		State: ListingListed, Rate: appauth.Rate{}, BrokerAppID: "broker-1", FirstListedAt: now.Unix() - 3600,
		CreatedAt: now.Unix(), UpdatedAt: now.Unix(), Admission: AdmissionAdmitted}
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), "prov-zero",
		[]SnapshotSize{{Name: "agentdna-base", CPU: 2, MemGB: 4, DiskGB: 10}}); err != nil {
		t.Fatal(err)
	}
	raw, err := f.br.ListPublicListings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Listings []struct {
			AppID     string `json:"app_id"`
			Snapshots []struct {
				Name    string `json:"name"`
				Hourly  int64  `json:"hourly_micros"`
				Stopped int64  `json:"stopped_hourly_micros"`
			} `json:"snapshots"`
		} `json:"listings"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, l := range resp.Listings {
		if l.AppID != "prov-zero" {
			continue
		}
		found = true
		if len(l.Snapshots) != 1 {
			t.Fatalf("prov-zero snapshots = %+v", l.Snapshots)
		}
		if l.Snapshots[0].Hourly != 0 || l.Snapshots[0].Stopped != 0 {
			t.Fatalf("a zero rate table is not free: %+v", l.Snapshots[0])
		}
	}
	if !found {
		t.Fatalf("prov-zero is not in the price list: %s", raw)
	}
}

func TestEntriesTellAStopInForce(t *testing.T) {
	f := stopTestFixture(t)
	setStopClock(f, stopTestT0)
	sbx, ord := stopTestCreate(t, f)
	f.srv1.Close()
	if code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil); code != http.StatusAccepted {
		t.Fatal("the stop did not count")
	}
	setStopClock(f, stopTestT0+500)
	if code, _, _ := stopTestReport(t, f, ord, sbx, stopTestT0, 60); code != http.StatusOK {
		t.Fatal("the report of a stopped sandbox failed")
	}
	for name, path := range map[string]string{"list": "/api/sandbox", "account": "/v1/account"} {
		code, body := f.call(t, http.MethodGet, path, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, code, body)
		}
		if strings.Contains(string(body), `"stop_asked_at"`) || strings.Contains(string(body), `"stop_reason"`) {
			continue
		}
		t.Fatalf("%s does not tell the stop: %s", name, body)
	}
	code, body := f.call(t, http.MethodGet, "/api/sandbox", nil, nil)
	if code != http.StatusOK {
		t.Fatal(code)
	}
	var list []map[string]any
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if got, _ := list[0]["stop_asked_at"].(float64); int64(got) != stopTestT0 {
		t.Fatalf("stop_asked_at = %v, want %d", list[0]["stop_asked_at"], stopTestT0)
	}
	if got, _ := list[0]["run_charged_until"].(float64); int64(got) != stopTestT0+120 {
		t.Fatalf("run_charged_until = %v, want %d", list[0]["run_charged_until"], stopTestT0+120)
	}
	if list[0]["stop_reason"] != "stop_asked" {
		t.Fatalf("stop_reason = %v", list[0]["stop_reason"])
	}
}
