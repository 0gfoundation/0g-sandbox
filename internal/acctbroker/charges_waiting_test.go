package acctbroker

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

type m2Accounts struct {
	mu       sync.Mutex
	applied  map[string]bool
	refused  map[string]string
	balances map[string]int64
	calls    [][]UsageItemReport
}

func newM2Accounts(balance int64) *m2Accounts {
	return &m2Accounts{applied: map[string]bool{}, refused: map[string]string{},
		balances: map[string]int64{"acc-1": balance}}
}

func (a *m2Accounts) LookupKey(context.Context, string) (Key, error) { return Key{}, ErrKeyUnknown }

func (a *m2Accounts) Verdict(_ context.Context, accountID, principalID, keyID string) (Verdict, error) {
	return Verdict{Serve: true, AccountID: accountID, PrincipalID: principalID, KeyID: keyID,
		Scopes: []Scope{{Kind: "account", ID: accountID}}}, nil
}

func (a *m2Accounts) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, entries)
}

func (a *m2Accounts) ReportUsage(_ context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, items)
	outcomes := []ItemOutcome{}
	seen := map[UsageItemReport]bool{}
	for _, it := range items {
		seen[it] = true
		if reason, refused := a.refused[it.EventID]; refused {
			outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "rejected", Reason: reason})
			continue
		}
		if a.applied[it.EventID] {
			outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "duplicate", Reason: "seen"})
			continue
		}
		a.applied[it.EventID] = true
		a.balances[it.AccountID] -= it.AmountMicros
		outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
	}
	verdicts := []Verdict{}
	for it := range seen {
		verdicts = append(verdicts, Verdict{Serve: true, AccountID: it.AccountID, PrincipalID: it.PrincipalID, KeyID: it.KeyID})
	}
	return outcomes, verdicts, nil
}

func (a *m2Accounts) Feed(context.Context, string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func (a *m2Accounts) ReclaimCheck(context.Context, string) (bool, error) { return false, nil }

func (a *m2Accounts) ForceRefusal(eventID, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refused[eventID] = reason
}

func (a *m2Accounts) ClearRefusal(eventID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.refused, eventID)
}

func (a *m2Accounts) Balance(accountID string) int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.balances[accountID]
}

func (a *m2Accounts) AppliedCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.applied)
}

func (a *m2Accounts) ForgetEverything() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.applied = map[string]bool{}
}

func newWaitingFixture(t *testing.T) (*usageFixture, *m2Accounts, *recordingAlerter) {
	t.Helper()
	f := newUsageFixture(t)
	client := newM2Accounts(100000000)
	f.br.Accounts = client
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	return f, client, rec
}

func m2Report(t *testing.T, br *Broker, ws int64, runSecs int) []AccountItem {
	t.Helper()
	body := map[string]any{
		"window_start": ws,
		"window_end":   ws + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": runSecs, "present": true, "closed": false},
		},
	}
	raw, _ := json.Marshal(body)
	code, _, _, items, err := br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	return items
}

func m2ItemsBySKU(items []AccountItem) map[string]AccountItem {
	out := map[string]AccountItem{}
	for _, it := range items {
		out[it.SKU] = it
	}
	return out
}

func m2Total(items []AccountItem) int64 {
	var total int64
	for _, it := range items {
		total += it.AmountMicros
	}
	return total
}

func m2OutboxRow(t *testing.T, f *usageFixture, ws int64) (sentAt, neverResend int64) {
	t.Helper()
	if err := f.store.db.QueryRow(`SELECT sent_at, never_resend FROM account_outbox
		WHERE provider_app_id='prov-1' AND sandbox_id='sbx-1' AND window_start=?`, ws).Scan(&sentAt, &neverResend); err != nil {
		t.Fatal(err)
	}
	return sentAt, neverResend
}

func TestAChargeTheServiceCannotTakeTodayIsNotLost(t *testing.T) {
	for _, reason := range []string{"unknown_sku", "over_item_max", "in_future"} {
		for _, tc := range []struct {
			name    string
			runSecs int
		}{{"alone in its minute", 0}, {"beside two applied items", 60}} {
			t.Run(reason+" "+tc.name, func(t *testing.T) {
				f, client, rec := newWaitingFixture(t)
				now := f.br.Now().Unix()
				ws := now - 120
				items := m2Report(t, f.br, ws, tc.runSecs)
				disk := m2ItemsBySKU(items)["disk"]
				if disk.EventID == "" {
					t.Fatalf("no disk charge in the minute: %+v", items)
				}
				client.ForceRefusal(disk.EventID, reason)
				if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
					t.Fatal(err)
				}
				sentAt, neverResend := m2OutboxRow(t, f, ws)
				if sentAt != 0 || neverResend != 0 {
					t.Fatalf("the minute was written off: sent_at=%d never_resend=%d", sentAt, neverResend)
				}
				waiting := rec.ofKind(alert.Kind("account_items_waiting"))
				if len(waiting) != 1 {
					t.Fatalf("alerts of the waiting kind: %d, want 1", len(waiting))
				}
				details := waiting[0].details
				if details["reason"] != reason || details["account"] != "acc-1" || details["event_id"] != disk.EventID {
					t.Fatalf("the alert names nothing: %v", details)
				}
				if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
					t.Fatal(err)
				}
				if waiting = rec.ofKind(alert.Kind("account_items_waiting")); len(waiting) != 1 {
					t.Fatalf("a second pass alerted again: %d, want 1", len(waiting))
				}
				if tc.runSecs == 60 {
					cpu := m2ItemsBySKU(items)["cpu"]
					if !client.applied[cpu.EventID] {
						t.Fatal("the applied item beside the waiting one was not applied")
					}
				}
				client.ClearRefusal(disk.EventID)
				f.br.Now = func() time.Time { return time.Unix(now+700, 0) }
				if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
					t.Fatal(err)
				}
				sentAt, neverResend = m2OutboxRow(t, f, ws)
				if sentAt == 0 || neverResend != 0 {
					t.Fatalf("the minute never settled after the setting was right: sent_at=%d never_resend=%d", sentAt, neverResend)
				}
				var charged int64
				var refusedRaw []byte
				if err := f.store.db.QueryRow(`SELECT charged, refused_items FROM usage_windows
					WHERE provider_app_id='prov-1' AND sandbox_id='sbx-1' AND window_start=?`, ws).Scan(&charged, &refusedRaw); err != nil {
					t.Fatal(err)
				}
				if charged != 1 || string(refusedRaw) != "[]" {
					t.Fatalf("charged=%d refused=%s, want the minute charged once and nothing refused", charged, refusedRaw)
				}
				m2Report(t, f.br, ws+60, 0)
				f.br.Now = func() time.Time { return time.Unix(now+32*86400, 0) }
				if err := f.br.CleanOldRows(context.Background()); err != nil {
					t.Fatal(err)
				}
				var minutes, micros int64
				if err := f.store.db.QueryRow(`SELECT minutes, account_micros FROM usage_days`).Scan(&minutes, &micros); err != nil {
					t.Fatal(err)
				}
				if minutes != 1 || micros != m2Total(items) {
					t.Fatalf("the day holds minutes=%d micros=%d, want 1 and %d", minutes, micros, m2Total(items))
				}
			})
		}
	}
}

func TestTheWaitingAlertHoldsAnHourAndHoldsUpNothing(t *testing.T) {
	f, client, rec := newWaitingFixture(t)
	f.br.MaxItemAge = 7 * 86400
	now := f.br.Now().Unix()
	waitingWS := now - 120
	items := m2Report(t, f.br, waitingWS, 0)
	client.ForceRefusal(m2ItemsBySKU(items)["disk"].EventID, "unknown_sku")
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	laterWS := now - 60
	later := m2Report(t, f.br, laterWS, 60)
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if sentAt, _ := m2OutboxRow(t, f, laterWS); sentAt == 0 {
		t.Fatal("a minute that waits for a setting held up a later minute of its account")
	}
	if _, neverResend := m2OutboxRow(t, f, waitingWS); neverResend != 0 {
		t.Fatal("the waiting minute was written off")
	}
	f.br.Now = func() time.Time { return time.Unix(now+3600, 0) }
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if n := len(rec.ofKind(alert.Kind("account_items_waiting"))); n != 2 {
		t.Fatalf("alerts an hour apart: %d, want 2", n)
	}
	if got := client.Balance("acc-1"); got != 100000000-m2Total(later) {
		t.Fatalf("balance %d, want the applied minute taken and the waiting one not", got)
	}
}

func TestARefusalThatSaysSomethingAboutTheItemStaysTheLastWord(t *testing.T) {
	f, client, _ := newWaitingFixture(t)
	now := f.br.Now().Unix()
	ws := now - 120
	items := m2Report(t, f.br, ws, 60)
	client.ForceRefusal(m2ItemsBySKU(items)["disk"].EventID, "bad_item")
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if sentAt, neverResend := m2OutboxRow(t, f, ws); sentAt == 0 && neverResend != 1 {
		t.Fatalf("sent_at=%d never_resend=%d, want kept and never re-sent", sentAt, neverResend)
	}
	calls := len(client.calls)
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if len(client.calls) != calls {
		t.Fatal("an item refused for what it is was sent again")
	}
}
