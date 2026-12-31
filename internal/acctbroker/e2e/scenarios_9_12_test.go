package e2e_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/proxy"
)

func openOrder(t *testing.T, e *env) string {
	t.Helper()
	o := &acctbroker.Order{
		ID: "o-" + time.Now().Format("150405.000000000"), ProviderAppID: provApp,
		AccountID: acctID, PrincipalID: principalID, KeyID: e.private.userAddr,
		CPU: 2, MemGB: 4, DiskGB: 10, Rate: e.rate, State: acctbroker.OrderPlacing,
		CreatedAt: e.clock.Now().Unix(), UpdatedAt: e.clock.Now().Unix(),
	}
	if err := e.brok.store.CreateOrder(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	return o.ID
}

func TestS9LostCreateAnswer(t *testing.T) {
	e := readyEnv(t)
	orderID := openOrder(t, e)
	e.loseCreateAnswers.Store(1)
	code, raw, _ := e.directCreate(t, orderID)
	if code == http.StatusOK {
		t.Fatalf("the first create was supposed to lose its answer, got %d %s", code, raw)
	}
	code, raw, id := e.directCreate(t, orderID)
	if code != http.StatusOK || id == "" {
		t.Fatalf("DISAGREE: repeat create with the same order did not return the existing sandbox: %d %s", code, raw)
	}
	if n := e.daytonaF.count(); n != 1 {
		t.Fatalf("DISAGREE: %d sandboxes exist after a repeat create with the same order, want 1", n)
	}
	if err := e.brok.store.SetOrderOpen(t.Context(), orderID, id, 2, 4, 10, e.rate, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := e.brok.store.SetTripleVerdict(t.Context(), acctbroker.TripleVerdict{
		AccountID: acctID, PrincipalID: principalID, KeyID: e.private.userAddr,
		Serve: true, RefreshedAt: e.clock.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.prov.sampler.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	b0 := e.balance()
	e.runFor(3 * time.Minute)
	full := appauth.Amount(2*60*1000, e.rate.CPUKSecMicros) +
		appauth.Amount(4*60*1000, e.rate.MemGBKSecMicros) +
		appauth.Amount(10*1000, e.rate.DiskGBKMinMicros)
	if billed := b0 - e.balance(); billed != 3*full {
		t.Fatalf("DISAGREE: billed %d micro-USD for one sandbox over 3 minutes, want %d (billed once)", billed, 3*full)
	}
}

func TestS10SizeMismatch(t *testing.T) {
	e := readyEnv(t)
	e.daytonaF.setSizeOverride(5, 8, 20)
	b0 := e.balance()
	rawCreate, _ := json.Marshal(map[string]any{"snapshot": "snap-1"})
	code, body := e.userDo(t, http.MethodPost, "/api/sandbox", rawCreate)
	if code != http.StatusConflict {
		t.Fatalf("create on a provider that builds another size: %d %s, want 409", code, body)
	}
	var conflict struct {
		Error   string           `json:"error"`
		Sandbox map[string]int64 `json:"sandbox"`
		Order   map[string]int64 `json:"order"`
	}
	json.Unmarshal(body, &conflict)
	if conflict.Error != "size_mismatch" || conflict.Sandbox["cpu"] != 5 || conflict.Order["cpu"] != 2 {
		t.Fatalf("answer = %s, want size_mismatch with both sizes", body)
	}
	e.daytonaF.setSizeOverride(0, 0, 0)
	e.brokerPass()
	e.runFor(3 * time.Minute)
	if n := e.daytonaF.count(); n != 0 {
		t.Fatalf("%d sandboxes left at the provider after a size mismatch", n)
	}
	if billed := b0 - e.balance(); billed != 0 {
		t.Fatalf("a size-mismatched create billed %d micro-USD", billed)
	}
}

func TestS10BProviderReportsWrongSize(t *testing.T) {
	e := readyEnv(t)
	e.daytonaF.setSizeOverride(5, 8, 20)
	orderID := openOrder(t, e)
	code, raw, id := e.directCreate(t, orderID)
	if code != http.StatusOK {
		t.Fatalf("direct create: %d %s", code, raw)
	}
	e.daytonaF.setSizeOverride(0, 0, 0)
	if err := e.brok.store.SetOrderOpen(t.Context(), orderID, id, 2, 4, 10, e.rate, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := e.brok.store.SetTripleVerdict(t.Context(), acctbroker.TripleVerdict{
		AccountID: acctID, PrincipalID: principalID, KeyID: e.private.userAddr,
		Serve: true, RefreshedAt: e.clock.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	b0 := e.balance()
	e.runFor(2 * time.Minute)
	if billed := b0 - e.balance(); billed != 0 {
		t.Fatalf("DISAGREE: %d micro-USD billed for a sandbox whose reported spec (cpu 5) does not match the order's recorded values, want 0", billed)
	}
	var sawMismatch bool
	e.mu.Lock()
	for _, a := range e.usageAnswers {
		if contains(a, `"reason":"spec_mismatch"`) {
			sawMismatch = true
		}
	}
	e.usageAnswers = nil
	e.mu.Unlock()
	if !sawMismatch {
		t.Fatal("DISAGREE: the broker never answered spec_mismatch for the wrong-size sandbox")
	}
}

func TestS11RateChange(t *testing.T) {
	e := readyEnv(t)
	newRate := e.rate
	newRate.CPUKSecMicros = 4000
	e.prov.handler.Account.Rate = acctRateOf(newRate)
	orderID := openOrder(t, e)
	payloadOld, _ := json.Marshal(map[string]any{
		"account_id": acctID, "principal_id": principalID, "key_id": e.private.userAddr,
		"order_id": orderID, "rate": e.rate,
	})
	code, raw := e.agentDo(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-1"}`), payloadOld)
	if code != http.StatusConflict || !contains(string(raw), "rate_mismatch") {
		t.Fatalf("DISAGREE: create with the stale quoted rate answered %d %s, want 409 rate_mismatch", code, raw)
	}
	var c struct {
		Rate *appauth.Rate `json:"rate"`
	}
	if err := json.Unmarshal(raw, &c); err != nil || c.Rate == nil || *c.Rate != newRate {
		t.Fatalf("DISAGREE: rate_mismatch body = %s, want the provider's current rate %+v", raw, newRate)
	}
	e.prov.handler.Account.Rate = acctRateOf(newRate)
	if err := e.brok.broker.RefreshListings(t.Context()); err != nil {
		t.Fatal(err)
	}
	listing, err := e.brok.store.GetListing(t.Context(), provApp)
	if err != nil || listing.Rate != newRate {
		t.Fatalf("DISAGREE: listing rate after refresh = %+v %v, want the provider's new rate %+v", listing, err, newRate)
	}
	payloadNew, _ := json.Marshal(map[string]any{
		"account_id": acctID, "principal_id": principalID, "key_id": e.private.userAddr,
		"order_id": orderID, "rate": newRate,
	})
	code, raw, id := e.directCreate2(t, orderID, payloadNew)
	if code != http.StatusOK || id == "" {
		t.Fatalf("DISAGREE: create at the new rate answered %d %s, want 200", code, raw)
	}
	if err := e.brok.store.SetOrderOpen(t.Context(), orderID, id, 2, 4, 10, newRate, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := e.brok.store.SetTripleVerdict(t.Context(), acctbroker.TripleVerdict{
		AccountID: acctID, PrincipalID: principalID, KeyID: e.private.userAddr,
		Serve: true, RefreshedAt: e.clock.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.prov.sampler.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	b0 := e.balance()
	e.runFor(time.Minute)
	fullNew := appauth.Amount(2*60*1000, newRate.CPUKSecMicros) +
		appauth.Amount(4*60*1000, newRate.MemGBKSecMicros) +
		appauth.Amount(10*1000, newRate.DiskGBKMinMicros)
	if billed := b0 - e.balance(); billed != fullNew {
		t.Fatalf("DISAGREE: the window after the rate change billed %d micro-USD, want %d at the new locked rate", billed, fullNew)
	}
}

func TestS12RestartBothSides(t *testing.T) {
	e := readyEnv(t)
	_, id := e.establishAccountSandbox(t)
	e.runFor(45 * time.Second)
	e.runFor(15 * time.Second)
	full := appauth.Amount(2*60*1000, e.rate.CPUKSecMicros) +
		appauth.Amount(4*60*1000, e.rate.MemGBKSecMicros) +
		appauth.Amount(10*1000, e.rate.DiskGBKMinMicros)
	if spent := startBalance - e.balance(); spent != full {
		t.Fatalf("first window billed %d, want %d", spent, full)
	}
	e.startProvider()
	e.startBroker()
	b1 := e.balance()
	e.runFor(time.Minute)
	e.runFor(time.Minute)
	if windows := (startBalance - e.balance() - full) / full; windows != 2 {
		t.Fatalf("DISAGREE: after a provider and broker restart, 2 windows billed %d micro-USD (%d windows, some lost or billed twice)", b1-e.balance(), windows)
	}
	e.mu.Lock()
	seen := map[int64]bool{}
	for _, r := range e.usageReports {
		var rep struct {
			WindowStart int64 `json:"window_start"`
		}
		json.Unmarshal([]byte(r), &rep)
		if rep.WindowStart%60 != 0 {
			t.Fatalf("window_start %d not on a minute boundary after restart", rep.WindowStart)
		}
		if seen[rep.WindowStart] {
			t.Fatalf("DISAGREE: window %d reported twice after the restart", rep.WindowStart)
		}
		seen[rep.WindowStart] = true
	}
	e.mu.Unlock()
	e.brokerPass()
	if after := startBalance - e.balance(); after != 3*full {
		t.Fatalf("DISAGREE: total billed after a drain pass %d, want %d (no window billed twice)", after, 3*full)
	}
	if state := e.daytonaF.state(id); state != "started" {
		t.Fatalf("sandbox %s state after restart = %q, want started", id, state)
	}
	if _, err := e.brok.store.FindOrderBySandbox(t.Context(), provApp, id); err != nil {
		t.Fatalf("the broker lost the order of %s across the restart", id)
	}
}

type proxyRate = proxy.AccountRate

func acctRateOf(r appauth.Rate) proxy.AccountRate {
	return proxy.AccountRate{CPUKSecMicros: r.CPUKSecMicros, MemGBKSecMicros: r.MemGBKSecMicros, DiskGBKMinMicros: r.DiskGBKMinMicros}
}
