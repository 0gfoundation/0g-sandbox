package acctbroker

import (
	"context"
	"encoding/json"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func r4P3Report(t *testing.T, b *Broker, windowStart int64) ItemAnswer {
	t.Helper()
	body := map[string]any{
		"window_start": windowStart,
		"window_end":   windowStart + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 45, "present": true, "closed": false},
		},
	}
	raw, _ := json.Marshal(body)
	code, _, answers, _, err := b.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	a, ok := answers["sbx-1"]
	if !ok {
		t.Fatal("no answer for sbx-1")
	}
	return a
}

func r4P3Fixture(t *testing.T) (*usageFixture, int64) {
	t.Helper()
	f := newUsageFixture(t)
	now := f.br.Now().Unix()
	f.br.Accounts = &stubAccount{
		verdicts: map[string]Verdict{
			"acc-1/pr-1/key-1": {Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1"}}},
		},
	}
	return f, now
}

func TestR4VerdictSixteenMinutesOldStopsWithAccountUnreachable(t *testing.T) {
	f, now := r4P3Fixture(t)
	f.br.Accounts.(*stubAccount).failFor.Store(1)
	seed := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now - 16*60}
	if err := f.store.SetTripleVerdict(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	a := r4P3Report(t, f.br, now-60)
	if a.Verdict != "stop" || a.Reason != "account_unreachable" {
		t.Fatalf("16-minute-old cached verdict answered %s %q, want stop account_unreachable", a.Verdict, a.Reason)
	}
}

func TestR4FreshVerdictNeedsNoReadWhileTheAccountHangs(t *testing.T) {
	f, _ := r4P3Fixture(t)
	f.br.Accounts = &r4HangingAccounts{inner: f.br.Accounts}
	seed := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: f.br.Now().Unix() - 301}
	if err := f.store.SetTripleVerdict(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	done := make(chan ItemAnswer, 1)
	go func() { done <- r4P3Report(t, f.br, f.br.Now().Unix()-60) }()
	select {
	case a := <-done:
		if a.Verdict != "continue" {
			t.Fatalf("cached serve within the staleness budget answered %s %q, want continue", a.Verdict, a.Reason)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("report handling waited on the account service")
	}
	if calls := f.br.Accounts.(*r4HangingAccounts).calls.Load(); calls != 0 {
		t.Fatalf("report handling read the account service %d times, want 0", calls)
	}
}

func TestR4RecoveredAccountServesAgainAfterTheRefresherRan(t *testing.T) {
	f, now := r4P3Fixture(t)
	seed := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: false, Reason: "over_budget", RefreshedAt: now - 16*60}
	if err := f.store.SetTripleVerdict(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	if a := r4P3Report(t, f.br, now-120); a.Reason != "over_budget" && a.Reason != "account_unreachable" {
		t.Fatalf("stale stop answered %s %q", a.Verdict, a.Reason)
	}
	m := reflect.ValueOf(f.br).MethodByName("RefreshOpenOrderTriples")
	if !m.IsValid() {
		t.Fatal("the broker has no RefreshOpenOrderTriples method")
	}
	if out := m.Call([]reflect.Value{reflect.ValueOf(context.Background())}); len(out) > 0 && !out[0].IsNil() {
		t.Fatalf("RefreshOpenOrderTriples failed: %v", out[0])
	}
	cached, err := f.store.TripleVerdicts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	freshened := false
	for _, tv := range cached {
		if tv.AccountID == "acc-1" && tv.PrincipalID == "pr-1" && tv.KeyID == "key-1" && tv.Serve && tv.RefreshedAt >= now {
			freshened = true
		}
	}
	if !freshened {
		t.Fatal("the refresher did not refresh the open order's triple")
	}
	if a := r4P3Report(t, f.br, now-60); a.Verdict != "continue" {
		t.Fatalf("after the account came back the next report answered %s %q, want continue", a.Verdict, a.Reason)
	}
}

type r4HangingAccounts struct {
	inner AccountClient
	calls atomic.Int64
}

func (h *r4HangingAccounts) LookupKey(ctx context.Context, address string) (Key, error) {
	h.calls.Add(1)
	return h.inner.LookupKey(ctx, address)
}

func (h *r4HangingAccounts) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	h.calls.Add(1)
	<-make(chan struct{})
	return Verdict{}, nil
}

func (h *r4HangingAccounts) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	h.calls.Add(1)
	return nil, nil, nil
}

func (h *r4HangingAccounts) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return h.inner.Feed(ctx, cursor)
}

func (h *r4HangingAccounts) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return h.inner.ReclaimCheck(ctx, accountID)
}
