package e2e_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func readyEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t, appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000})
	e.brokerPass()
	e.submitListing(t)
	return e
}

func listingState(t *testing.T, e *env) acctbroker.ListingState {
	t.Helper()
	l, err := e.brok.store.GetListing(t.Context(), provApp)
	if err != nil {
		t.Fatal(err)
	}
	return l.State
}

func TestS1Listing(t *testing.T) {
	e := readyEnv(t)
	if listingState(t, e) != acctbroker.ListingListed {
		t.Fatalf("listing state = %q, want listed", listingState(t, e))
	}
	resp, err := http.Get(e.providerURL() + "/api/info")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var info struct {
		Account struct {
			BrokerAppID string       `json:"broker_app_id"`
			Rate        appauth.Rate `json:"rate"`
		} `json:"account"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	if info.Account.BrokerAppID != brokerApp {
		t.Fatalf("info account.broker_app_id = %q, want %q", info.Account.BrokerAppID, brokerApp)
	}
	if info.Account.Rate != e.rate {
		t.Fatalf("info rate = %+v, want %+v", info.Account.Rate, e.rate)
	}
}

func TestS2HappyPath(t *testing.T) {
	e := readyEnv(t)
	create := map[string]any{"snapshot": "snap-1", "name": "agent-1", "env": map[string]string{"K": "v"}, "labels": map[string]string{"team": "x"}}
	raw, _ := json.Marshal(create)
	code, body := e.userDo(t, http.MethodPost, "/api/sandbox", raw)
	if code != http.StatusOK {
		t.Fatalf("user create via the broker: %d %s", code, body)
	}
	var resp struct {
		ID            string       `json:"id"`
		ProviderAppID string       `json:"provider_app_id"`
		Rate          appauth.Rate `json:"rate"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ProviderAppID != provApp {
		t.Fatalf("routing picked %q, want %q", resp.ProviderAppID, provApp)
	}
	if resp.Rate != e.rate {
		t.Fatalf("locked rate = %+v, want %+v", resp.Rate, e.rate)
	}
	labels := e.daytonaF.labels(resp.ID)
	for k, v := range map[string]string{"daytona-owner": "acct:" + acctID, "0g-billing": "account", "0g-principal": principalID, "0g-rate": "1000:2000:3000", "team": "x"} {
		if labels[k] != v {
			t.Fatalf("label %s = %q, want %q (all labels: %v)", k, labels[k], v, labels)
		}
	}
	e.runFor(time.Minute)
	threeMinuteBilling(t, e, resp.ID)
}

func TestS2BHappyPathBilling(t *testing.T) {
	e := readyEnv(t)
	orderID, id := e.establishAccountSandbox(t)
	labels := e.daytonaF.labels(id)
	want := map[string]string{
		"daytona-owner": "acct:" + acctID, "0g-billing": "account",
		"0g-principal": principalID, "0g-key": e.private.userAddr,
		"0g-order": orderID, "0g-rate": "1000:2000:3000",
	}
	for k, v := range want {
		if labels[k] != v {
			t.Fatalf("label %s = %q, want %q (all labels: %v)", k, labels[k], v, labels)
		}
	}
	threeMinuteBilling(t, e, id)
}

func threeMinuteBilling(t *testing.T, e *env, id string) {
	t.Helper()
	b0 := e.balance()
	e.runFor(3 * time.Minute)
	expectedPerWindow := appauth.Amount(2*60*1000, e.rate.CPUKSecMicros) +
		appauth.Amount(4*60*1000, e.rate.MemGBKSecMicros) +
		appauth.Amount(10*1000, e.rate.DiskGBKMinMicros)
	billed := b0 - e.balance()
	windows := billed / expectedPerWindow
	t.Logf("happy path: expected %d micro-USD per full window, actual billed %d micro-USD (%d windows)", expectedPerWindow, billed, windows)
	if billed != 3*expectedPerWindow {
		t.Fatalf("DISAGREE: billed %d micro-USD after 3 minutes, want exactly 3 full windows = %d (rate %+v)", billed, 3*expectedPerWindow, e.rate)
	}
	if e.daytonaF.state(id) != "started" {
		t.Fatalf("sandbox state = %q, want started", e.daytonaF.state(id))
	}
	if _, err := e.brok.store.FindOrderBySandbox(t.Context(), provApp, id); err != nil {
		t.Fatalf("broker has no order for %s", id)
	}
	e.brokerPass()
	after := b0 - e.balance()
	if after != billed {
		t.Fatalf("DISAGREE: an extra broker pass billed %d more micro-USD", after-billed)
	}
}
