package e2e_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

var cheapRate = appauth.Rate{CPUKSecMicros: 500, MemGBKSecMicros: 1000, DiskGBKMinMicros: 1500}

func hourly(rate appauth.Rate) int64 {
	return appauth.HourlyCost(2, 4, 10, &rate)
}

func (e *env) placedAt(t *testing.T, body, provider string) string {
	t.Helper()
	code, out := e.user(t, http.MethodPost, "/api/sandbox", body)
	id, _ := out["id"].(string)
	if code != http.StatusOK || id == "" || out["provider_app_id"] != provider {
		t.Fatalf("create %s: %d %v, want a sandbox at %s", body, code, out, provider)
	}
	return id
}

func (e *env) minuteAt(rate appauth.Rate) int64 {
	return appauth.Amount(2*60*1000, rate.CPUKSecMicros) + appauth.Amount(4*60*1000, rate.MemGBKSecMicros) +
		appauth.Amount(10*1000, rate.DiskGBKMinMicros)
}

func (e *env) openOrders(t *testing.T) []acctbroker.Order {
	t.Helper()
	all, err := e.brok.store.ListOrdersByAccount(t.Context(), acctID)
	if err != nil {
		t.Fatal(err)
	}
	var open []acctbroker.Order
	for _, o := range all {
		if o.State == acctbroker.OrderOpen {
			open = append(open, o)
		}
	}
	return open
}

func TestS32TheCheapestProviderWithinTheLimits(t *testing.T) {
	e := readyEnv(t)
	e.openShop(t, cheapRate, "two-", "")
	e.placedAt(t, `{"snapshot":"snap-1"}`, shopApp)
	e.placedAt(t, `{"snapshot":"snap-1","providers":["prov-app"]}`, provApp)
	e.placedAt(t, `{"snapshot":"snap-1","provider_app_id":"prov-app"}`, provApp)
	e.placedAt(t, fmt.Sprintf(`{"snapshot":"snap-1","max_hourly_micros":%d}`, hourly(cheapRate)), shopApp)
	code, out := e.user(t, http.MethodPost, "/api/sandbox", fmt.Sprintf(`{"snapshot":"snap-1","max_hourly_micros":%d}`, hourly(cheapRate)-1))
	excluded, _ := out["excluded"].(map[string]any)
	if code != http.StatusConflict || out["error"] != "no_provider" || excluded["max_hourly"] != float64(2) {
		t.Fatalf("a ceiling under both prices: %d %v, want 409 no_provider with two excluded by max_hourly", code, out)
	}
	e.runFor(time.Minute)
	b0 := e.balance()
	e.runFor(3 * time.Minute)
	want := 3 * (2*e.minuteAt(cheapRate) + 2*e.minuteAt(e.rate))
	if got := b0 - e.balance(); got != want {
		t.Fatalf("three minutes of two sandboxes at each provider billed %d, want %d: each at its own provider's price", got, want)
	}
}

func TestS33TheCheapestIsUnreachable(t *testing.T) {
	e := readyEnv(t)
	s := e.openShop(t, cheapRate, "two-", "")
	s.close()
	id := e.placedAt(t, `{"snapshot":"snap-1"}`, provApp)
	e.runFor(5 * time.Minute)
	if open := e.openOrders(t); len(open) != 1 || open[0].SandboxID != id {
		t.Fatalf("open orders = %+v, want only %s", open, id)
	}
	if n := s.daytonaF.createCount(); n != 0 {
		t.Fatalf("the unreachable provider's Daytona saw %d creates", n)
	}
	s.open(s.addr)
	e.runFor(5 * time.Minute)
	if n := s.daytonaF.createCount(); n != 0 {
		t.Fatalf("back on the network, the provider got %d creates of an order that went elsewhere", n)
	}
	if err := e.brok.broker.RefreshListings(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.placedAt(t, `{"snapshot":"snap-1"}`, shopApp)
}

func TestS34TheCheapestRaisesItsPrice(t *testing.T) {
	e := readyEnv(t)
	s := e.openShop(t, cheapRate, "two-", "")
	old := e.placedAt(t, `{"snapshot":"snap-1"}`, shopApp)
	s.setRate(appauth.Rate{CPUKSecMicros: 9000, MemGBKSecMicros: 9000, DiskGBKMinMicros: 9000})
	e.placedAt(t, `{"snapshot":"snap-1"}`, provApp)
	if err := e.brok.broker.RefreshListings(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := s.daytonaF.createCount()
	e.placedAt(t, `{"snapshot":"snap-1"}`, provApp)
	if n := s.daytonaF.createCount(); n != before {
		t.Fatalf("the dearer provider got a create after the refresh")
	}
	if o := e.orderOf(t, old); o.Rate != cheapRate {
		t.Fatalf("the running sandbox's rate became %+v, want the one it was created at", o.Rate)
	}
	e.runFor(time.Minute)
	b0 := e.balance()
	e.runFor(2 * time.Minute)
	if got, want := b0-e.balance(), 2*(e.minuteAt(cheapRate)+2*e.minuteAt(e.rate)); got != want {
		t.Fatalf("two minutes billed %d, want %d: the running sandbox at its old price", got, want)
	}
}

func TestS35TheCheapestIsCutOffFromTheBroker(t *testing.T) {
	e := readyEnv(t)
	s := e.openShop(t, cheapRate, "two-", "http://127.0.0.1:1")
	e.placedAt(t, `{"snapshot":"snap-1"}`, shopApp)
	e.runFor(12 * time.Minute)
	if err := s.side.rdb.Set(t.Context(), "acct:report:started_at", time.Now().Add(-12*time.Minute).Unix(), 0).Err(); err != nil {
		t.Fatal(err)
	}
	e.placedAt(t, `{"snapshot":"snap-1"}`, provApp)
	s.daytonaF.mu.Lock()
	defer s.daytonaF.mu.Unlock()
	for id, sb := range s.daytonaF.boxes {
		if sb.State != "stopped" {
			t.Errorf("%s at the provider without its broker is %s, want stopped", id, sb.State)
		}
	}
}

func TestS36AProviderAnswersWithAnotherProvidersSandboxID(t *testing.T) {
	e := readyEnv(t)
	s := e.openShop(t, cheapRate, "sbx-", "")
	mine := e.placedAt(t, `{"snapshot":"snap-1","providers":["prov-app"]}`, provApp)
	code, out := e.user(t, http.MethodPost, "/api/sandbox", `{"snapshot":"snap-1","providers":["prov-2"]}`)
	if code >= 200 && code < 300 {
		t.Errorf("the second provider answered with the first one's id %s and the user got %d %v, want an error", mine, code, out)
	}
	if code, out := e.user(t, http.MethodDelete, "/api/sandbox/"+mine, ""); code >= 300 {
		t.Fatalf("delete: %d %v", code, out)
	}
	e.runFor(5 * time.Minute)
	if n := e.daytonaF.count(); n != 0 {
		t.Errorf("the user deleted %s; it still runs at the provider that has it", mine)
	}
	if n := s.daytonaF.count(); n != 0 {
		t.Errorf("the second provider still holds the sandbox it answered with")
	}
	b0 := e.balance()
	e.runFor(3 * time.Minute)
	if got := b0 - e.balance(); got != 0 {
		t.Errorf("%d micro-USD billed in three minutes after the delete", got)
	}
}

func TestS37ASuspendedKeyComesBack(t *testing.T) {
	for _, event := range []string{"key", "suspension", "none"} {
		e := readyEnv(t)
		id := e.placed(t, `{"snapshot":"snap-1"}`)
		e.runFor(time.Minute)
		e.suspendKey(e.private.userAddr, true)
		if code, out := e.user(t, http.MethodGet, "/api/sandbox/"+id, ""); code != http.StatusForbidden {
			t.Fatalf("a suspended key reads a sandbox: %d %v, want 403", code, out)
		}
		e.runFor(3 * time.Minute)
		e.suspendKey(e.private.userAddr, false)
		if event != "none" {
			e.pushKeyEvent(event)
		}
		e.runFor(6 * time.Minute)
		if code, out := e.user(t, http.MethodPost, "/api/sandbox/"+id+"/start", ""); code != http.StatusOK {
			t.Errorf("event %s: start six minutes after the key came back: %d %v, want 200", event, code, out)
		}
		e.runFor(3 * time.Minute)
		answers := e.lastAnswer(t, id)
		if answers != "continue" {
			t.Errorf("event %s: the broker's verdict is %s, want continue", event, answers)
		}
	}
}

func (e *env) lastAnswer(t *testing.T, id string) string {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	last := ""
	for _, raw := range e.usageAnswers {
		var a struct {
			Sandboxes map[string]struct {
				Verdict string `json:"verdict"`
				Reason  string `json:"reason"`
			} `json:"sandboxes"`
		}
		if json.Unmarshal([]byte(raw), &a) != nil {
			continue
		}
		if v, ok := a.Sandboxes[id]; ok {
			last = v.Verdict
			if v.Reason != "" {
				last += " (" + v.Reason + ")"
			}
		}
	}
	return last
}
