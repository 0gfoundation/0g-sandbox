package acctbroker

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

func k7Report(t *testing.T, b *Broker, windowStart int64) ([]AccountItem, ItemAnswer) {
	t.Helper()
	body := map[string]any{
		"window_start": windowStart,
		"window_end":   windowStart + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": false},
		},
	}
	raw, _ := json.Marshal(body)
	code, _, answers, items, err := b.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	return items, answers["sbx-1"]
}

func countSKU(items []AccountItem, sku string) int {
	n := 0
	for _, it := range items {
		if it.SKU == sku {
			n++
		}
	}
	return n
}

// k7Minutes reports one minute after the other, each 5 s after it ended.
type k7Minutes struct {
	f    *usageFixture
	next int64
}

func newK7Minutes(t *testing.T) *k7Minutes {
	return &k7Minutes{f: newUsageFixture(t), next: 1800000000}
}

func (m *k7Minutes) serve(t *testing.T, serve bool, reason string) {
	t.Helper()
	if err := m.f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		Serve: serve, Reason: reason, RefreshedAt: m.next}); err != nil {
		t.Fatal(err)
	}
}

// billed says for each of the next n minutes whether its run seconds were billed.
func (m *k7Minutes) billed(t *testing.T, n int, verdict string) string {
	t.Helper()
	out := ""
	for i := 0; i < n; i++ {
		at := m.next + 65
		m.f.br.Now = func() time.Time { return time.Unix(at, 0) }
		items, answer := k7Report(t, m.f.br, m.next)
		if answer.Verdict != verdict || countSKU(items, "sandbox.disk") != 1 {
			t.Fatalf("minute %d answered %+v, want %s and its disk billed: %+v", i, answer, verdict, items)
		}
		out += map[int]string{0: "-", 1: "x"}[countSKU(items, "sandbox.cpu")]
		m.next += 60
	}
	return out
}

func TestK7ProviderPaidAtMostFiveMinutesPastAStop(t *testing.T) {
	m := newK7Minutes(t)
	rec := &recordingAlerter{}
	m.f.br.SetAlerter(rec)
	m.serve(t, false, "over_budget")
	// Told 5 s after the end of the first minute, when the second had begun.
	if got := m.billed(t, 10, "stop"); got != "xx"+"xxxxx"+"---" {
		t.Fatalf("minutes past a stop: %s", got)
	}
	if n := len(rec.ofKind(alert.KindProviderIgnoresStop)); n != 1 {
		t.Fatalf("alerts for a provider ignoring stop = %d, want 1", n)
	}
	m.serve(t, true, "")
	if got := m.billed(t, 1, "continue"); got != "x" {
		t.Fatal("run seconds did not come back after the top-up")
	}
	m.serve(t, false, "over_budget")
	if got := m.billed(t, 9, "stop"); got != "xx"+"xxxxx"+"--" {
		t.Fatalf("minutes past the second stop: %s", got)
	}
	if n := len(rec.ofKind(alert.KindProviderIgnoresStop)); n != 2 {
		t.Fatalf("alerts after the second overrun = %d, want 2", n)
	}
}

func TestK7ContinueResetsTheCount(t *testing.T) {
	m := newK7Minutes(t)
	m.serve(t, false, "over_budget")
	if got := m.billed(t, 6, "stop"); got != "xxxxxx" {
		t.Fatalf("before the cap: %s", got)
	}
	m.serve(t, true, "")
	m.billed(t, 1, "continue")
	m.serve(t, false, "over_budget")
	if got := m.billed(t, 8, "stop"); got != "xxxxxxx-" {
		t.Fatalf("the count was not reset by the continue window: %s", got)
	}
}

// What began before the provider was told is no overrun, however late it comes.
func TestK7MinutesFromBeforeTheStopAreNoOverrun(t *testing.T) {
	f := newUsageFixture(t)
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	now := f.br.Now().Unix()
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		Reason: "no_funds", RefreshedAt: now}); err != nil {
		t.Fatal(err)
	}
	for i := int64(0); i < 30; i++ {
		items, answer := k7Report(t, f.br, now-1800+60*i)
		if answer.Verdict != "stop" || countSKU(items, "sandbox.cpu") != 1 {
			t.Fatalf("minute %d of thirty that came at once: %+v, %d of cpu billed", i, answer, countSKU(items, "sandbox.cpu"))
		}
	}
	if n := len(rec.ofKind(alert.KindProviderIgnoresStop)); n != 0 {
		t.Fatalf("%d alerts about a provider that had not been told anything", n)
	}
}
