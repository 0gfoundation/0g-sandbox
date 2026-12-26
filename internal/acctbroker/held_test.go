package acctbroker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

// capAccounts charges what an account spends in an hour up to a cap. What is past it is held: kept, counted nowhere and
// not charged until the operator releases it.
type capAccounts struct {
	*m3Accounts
	mu      sync.Mutex
	money   int64
	cap     int64
	payer   string
	hours   map[int64]int64
	charged map[string]bool
	held    map[string]int64
	heldAcc map[string]string
	refuse  map[string]string
	away    bool
	calls   [][]UsageItemReport
}

func newCapAccounts(money, limit int64) *capAccounts {
	return &capAccounts{money: money, cap: limit, payer: "acc-1", hours: map[int64]int64{}, charged: map[string]bool{},
		held: map[string]int64{}, heldAcc: map[string]string{}, refuse: map[string]string{}}
}

func (a *capAccounts) verdict() Verdict {
	money := a.money
	return Verdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", PayerID: a.payer, Serve: money > 0, Reason: map[bool]string{false: "no_funds"}[money > 0],
		Scopes: []Scope{{Kind: "payer", ID: a.payer, LeftMicros: &money}}}
}

func (a *capAccounts) Verdict(context.Context, string, string, string) (Verdict, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.away {
		return Verdict{}, errors.New("away")
	}
	return a.verdict(), nil
}

func (a *capAccounts) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, entries)
}

func (a *capAccounts) ReportUsage(_ context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.away {
		return nil, nil, errors.New("away")
	}
	a.calls = append(a.calls, items)
	var out []ItemOutcome
	for _, it := range items {
		hour := it.WindowStart / 3600
		switch reason, refused := a.refuse[it.EventID]; {
		case refused:
			out = append(out, ItemOutcome{EventID: it.EventID, Outcome: "rejected", Reason: reason})
		case a.charged[it.EventID]:
			out = append(out, ItemOutcome{EventID: it.EventID, Outcome: "duplicate"})
		case a.held[it.EventID] != 0 || a.hours[hour]+it.AmountMicros > a.cap:
			a.held[it.EventID] = it.AmountMicros
			a.heldAcc[it.EventID] = it.AccountID
			out = append(out, ItemOutcome{EventID: it.EventID, Outcome: "held", Reason: "account_window"})
		default:
			a.hours[hour] += it.AmountMicros
			a.money -= it.AmountMicros
			a.charged[it.EventID] = true
			out = append(out, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
		}
	}
	return out, []Verdict{a.verdict()}, nil
}

func (a *capAccounts) release() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.releaseLocked(func(string) bool { return true })
}

func (a *capAccounts) releaseAccount(account string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.releaseLocked(func(id string) bool { return a.heldAcc[id] == account })
}

func (a *capAccounts) releaseBut(keep map[string]bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.releaseLocked(func(id string) bool { return !keep[id] })
}

func (a *capAccounts) releaseLocked(should func(string) bool) {
	for id, micros := range a.held {
		if !should(id) {
			continue
		}
		a.charged[id] = true
		a.money -= micros
		delete(a.held, id)
	}
}

func (a *capAccounts) take(ids ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, id := range ids {
		a.charged[id] = true
		delete(a.held, id)
	}
}

func (a *capAccounts) refuseItem(id, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refuse[id] = reason
}

func (a *capAccounts) forget() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.charged = map[string]bool{}
	a.held = map[string]int64{}
	a.heldAcc = map[string]string{}
	a.hours = map[int64]int64{}
}

func (a *capAccounts) stopRefusing(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.refuse, id)
}

func (a *capAccounts) lastCallWindows() []int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.calls) == 0 {
		return nil
	}
	seen := map[int64]bool{}
	var out []int64
	for _, it := range a.calls[len(a.calls)-1] {
		if !seen[it.WindowStart] {
			seen[it.WindowStart] = true
			out = append(out, it.WindowStart)
		}
	}
	return out
}

func heldFixture(t *testing.T, money, limit int64) (*usageFixture, *capAccounts, *clockBox, *recordingAlerter) {
	t.Helper()
	f := newUsageFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = clock.Now
	f.br.MaxItemAge = 7 * 86400
	client := newCapAccounts(money, limit)
	f.br.Accounts = client
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	w2Left(t, f, money, clock)
	return f, client, clock, rec
}

func waitingOfAll(t *testing.T, f *usageFixture) int64 {
	t.Helper()
	groups, err := f.store.WaitingChargesByTriple(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var micros int64
	for _, g := range groups {
		micros += g.Micros
	}
	return micros
}

func TestAHeldChargeCountsAgainstTheMoneyUntilItIsReleased(t *testing.T) {
	const minute = 630
	f, client, clock, _ := heldFixture(t, 10*minute, 2*minute)
	ran := 0
	for ; ran < 40; ran++ {
		clock.advance(time.Minute)
		ans, _ := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", clock.Now().Unix()/60*60-60, 60)
		if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
		if ans.Verdict == "stop" {
			if ans.Reason != "no_funds" {
				t.Fatalf("stopped for %q, want no_funds", ans.Reason)
			}
			break
		}
	}
	if ran != 10 { // the answer to the eleventh report is the first that knows of ten charged minutes
		t.Fatalf("money for 10 minutes was good for %d while the account service held what was past its cap", ran)
	}
	if got := waitingOfAll(t, f); got != 9*minute {
		t.Fatalf("%d micros wait, want the %d that are held", got, 9*minute)
	}
	client.release()
	clock.advance(11 * time.Minute)
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := waitingOfAll(t, f); got != 0 {
		t.Fatalf("%d micros still wait after the release", got)
	}
	left := (*Scope)(nil)
	for _, tv := range mustTripleVerdicts(t, f) {
		if tv.AccountID == "acc-1" && len(tv.Scopes) == 1 {
			left = &tv.Scopes[0]
		}
	}
	if left == nil || left.LeftMicros == nil || *left.LeftMicros != -minute {
		t.Fatalf("after the release the stored remainder is %+v, want the minute that ran past the money", left)
	}
	if minutes, micros := chargedDays(t, f, clock); minutes != 11 || micros != 11*minute {
		t.Fatalf("the days hold %d minutes and %d micros, want 11 and %d", minutes, micros, 11*minute)
	}
}

// chargedDays is what the days' totals say once every minute has gone into them.
func chargedDays(t *testing.T, f *usageFixture, clock *clockBox) (minutes, micros int64) {
	t.Helper()
	if _, err := f.store.db.Exec(`UPDATE orders SET state='closed', closed_at=1`); err != nil { // the last minute of an open order is kept
		t.Fatal(err)
	}
	clock.advance(40 * 24 * time.Hour)
	if err := f.br.CleanOldRows(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.store.db.QueryRow(`SELECT COALESCE(SUM(minutes),0), COALESCE(SUM(account_micros),0) FROM usage_days`).Scan(&minutes, &micros); err != nil {
		t.Fatal(err)
	}
	return minutes, micros
}

func TestAChargeHeldForGoodIsWrittenOffAtItsAge(t *testing.T) {
	const minute = 630
	f, client, clock, rec := heldFixture(t, 1000*minute, 0)
	w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", clock.Now().Unix()-60, 60)
	for range 3 {
		if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	if len(client.calls) != 1 {
		t.Fatalf("a held charge went out %d times at once, want once and again ten minutes later", len(client.calls))
	}
	for after, want := range map[time.Duration]int{29 * time.Second: 0, 31 * time.Second: 1, 11 * time.Minute: 1} {
		line, err := f.store.PendingOutboxAccounts(context.Background(), 0, clock.Now().Add(after).Unix())
		if err != nil || len(line) != want {
			t.Fatalf("%s later %d accounts stand in the line (%v), want %d", after, len(line), err, want)
		}
	}
	clock.advance(6 * 24 * time.Hour)
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := waitingOfAll(t, f); len(client.calls) != 2 || got != minute {
		t.Fatalf("after six days: %d calls and %d micros wait, want 2 and %d", len(client.calls), got, minute)
	}
	clock.advance(25 * time.Hour)
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := waitingOfAll(t, f); got != 0 {
		t.Fatalf("after a week %d micros still wait", got)
	}
	told := rec.ofKind(alert.KindAccountItemRejected)
	if len(told) != 3 || told[0].details["outcome"] != "held" || told[0].details["account"] != "acc-1" {
		t.Fatalf("the write-off was told as %+v, want each of the three items with its account and that it was held", told)
	}
	calls := len(client.calls)
	clock.advance(time.Hour)
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if len(client.calls) != calls {
		t.Fatal("a charge that was written off went out again")
	}
	if _, micros := chargedDays(t, f, clock); micros != 0 {
		t.Fatalf("the days hold %d micros that nobody was charged", micros)
	}
}
