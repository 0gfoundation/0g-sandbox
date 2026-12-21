package acctbroker

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

type r4P6Account struct {
	verdicts map[string]Verdict
}

func (a *r4P6Account) LookupKey(ctx context.Context, address string) (Key, error) {
	return Key{}, ErrKeyUnknown
}

func (a *r4P6Account) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	return a.verdicts[accountID+"/"+principalID+"/"+keyID], nil
}

func (a *r4P6Account) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	outcomes := []ItemOutcome{}
	accounts := map[string]bool{}
	for _, it := range items {
		outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
		accounts[it.AccountID] = true
	}
	verdicts := []Verdict{}
	for acc := range accounts {
		bal := int64(1000000)
		verdicts = append(verdicts, Verdict{Serve: true,
			Scopes: []Scope{{Kind: "account", ID: acc, LeftMicros: &bal}}})
	}
	return outcomes, verdicts, nil
}

func (a *r4P6Account) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func (a *r4P6Account) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func r4P6Report(t *testing.T, b *Broker, windowStart int64, sbx, order, account, principal, key string) ItemAnswer {
	t.Helper()
	body := map[string]any{
		"window_start": windowStart,
		"window_end":   windowStart + 60,
		"items": []map[string]any{
			{"sandbox_id": sbx, "order_id": order, "account_id": account, "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": false},
		},
	}
	raw, _ := json.Marshal(body)
	_, _, answers, _, err := b.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil {
		t.Fatalf("handle usage: %v", err)
	}
	return answers[sbx]
}

func TestR4KeyStopSurvivesAnAccountServeDrain(t *testing.T) {
	f := newUsageFixture(t)
	now := f.br.Now().Unix()
	f.br.Accounts = &r4P6Account{verdicts: map[string]Verdict{
		"acc-1/pr-1/key-1": {Serve: true},
		"acc-1/pr-2/key-2": {Serve: true},
	}}
	if err := f.store.CreateOrder(context.Background(), &Order{
		ID: "ord-key-2", ProviderAppID: "prov-1", SandboxID: "sbx-key-2",
		AccountID: "acc-1", PrincipalID: "pr-2", KeyID: "key-2",
		CPU: 2, MemGB: 4, DiskGB: 10,
		Rate:  appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000},
		State: OrderOpen, CreatedAt: now - 7200, UpdatedAt: now - 7200, OpenedAt: now - 7200,
	}); err != nil {
		t.Fatal(err)
	}
	for _, tv := range []TripleVerdict{
		{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now},
		{AccountID: "acc-1", PrincipalID: "pr-2", KeyID: "key-2", Serve: false, Reason: "key_stopped", RefreshedAt: now},
	} {
		if err := f.store.SetTripleVerdict(context.Background(), tv); err != nil {
			t.Fatal(err)
		}
	}
	base := int64(1800000000 - 3600)
	if a := r4P6Report(t, f.br, base, "sbx-key-2", "ord-key-2", "acc-1", "pr-2", "key-2"); a.Verdict != "stop" || a.Reason != "key_stopped" {
		t.Fatalf("key-2's orders start out stopped: %+v", a)
	}
	if a := r4P6Report(t, f.br, base, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1"); a.Verdict != "continue" {
		t.Fatalf("sbx-1 not serving: %+v", a)
	}
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if a := r4P6Report(t, f.br, base+60, "sbx-key-2", "ord-key-2", "acc-1", "pr-2", "key-2"); a.Verdict != "stop" || a.Reason != "key_stopped" {
		t.Fatalf("the drain overwrote a key-level stop with the account verdict: %+v", a)
	}
	if a := r4P6Report(t, f.br, base+60, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1"); a.Verdict != "continue" {
		t.Fatalf("sbx-1 not serving after the drain: %+v", a)
	}
}
