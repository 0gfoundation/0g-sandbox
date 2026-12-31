package acctbroker

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

func reportOfADay(t *testing.T, f *userFixture, clock *accClock, sbx, orderID string, runSecs int64) map[string]ItemAnswer {
	t.Helper()
	start := clock.at.Load()/60*60 - 60
	item := map[string]any{"sandbox_id": sbx, "order_id": orderID, "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
		"run_secs": runSecs, "present": true, "closed": false}
	raw, err := json.Marshal(map[string]any{"window_start": start, "window_end": start + 60, "items": []any{item}})
	if err != nil {
		t.Fatal(err)
	}
	code, body, answers, _, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("report at %d: %d %s %v", clock.at.Load(), code, body, err)
	}
	return answers
}

func TestReportsKeepGoingForAlmostADayOfOutage(t *testing.T) {
	f, _, clock := accFixture(t)
	id := f.accCreate(t)
	f.accServe(t, clock, true, "")
	if answers := reportOfADay(t, f, clock, id, firstOrderOfDay(f), 60); answers[id].Verdict != "continue" {
		t.Fatalf("the running sandbox: %+v", answers[id])
	}
	clock.to(clock.at.Load() + 23*3600 + 59*60)
	if answers := reportOfADay(t, f, clock, id, firstOrderOfDay(f), 60); answers[id].Verdict != "continue" {
		t.Fatalf("23 h 59 min into the outage the answer is %+v, want continue and the minute written down", answers[id])
	}
	clock.to(clock.at.Load() + 2*60)
	if answers := reportOfADay(t, f, clock, id, firstOrderOfDay(f), 60); answers[id].Verdict != "stop" || answers[id].Reason != "account_unreachable" {
		t.Fatalf("a minute past the day the answer is %+v, want account_unreachable", answers[id])
	}
}

func firstOrderOfDay(f *userFixture) string {
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
	return orders[0].ID
}

func TestTheUnreachableAlertNamesTheFirstStop(t *testing.T) {
	f, _, clock := accFixture(t)
	seedOrderOfADay := func(account, principal, keyID string, refreshed int64) {
		o := openOrder("day-"+account+"-"+time.Unix(refreshed, 0).Format("150405"), "prov-1", "sbx-"+account+"-"+time.Unix(refreshed, 0).Format("150405"), account, principal, keyID)
		o.OpenedAt, o.CreatedAt, o.UpdatedAt = refreshed, refreshed, refreshed
		if err := f.store.CreateOrder(context.Background(), o); err != nil {
			t.Fatal(err)
		}
		if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: account, PrincipalID: principal, KeyID: keyID,
			Serve: true, RefreshedAt: refreshed, WrittenAt: refreshed}); err != nil {
			t.Fatal(err)
		}
	}
	seedOrderOfADay("acc-1", "pr-1", f.addr, accT0)
	first := "day-acc-1-" + time.Unix(accT0, 0).Format("150405")
	seedOrderOfADay("acc-2", "pr-2", strings.ToLower(otherKey().Hex()), accT0+3600)
	closed := openOrder("day-closed", "prov-1", "sbx-day-closed", "acc-1", "pr-1", f.addr)
	closed.State = OrderClosed
	closed.OpenedAt, closed.CreatedAt, closed.UpdatedAt, closed.ClosedAt = accT0-3600, accT0-3600, accT0-3600, accT0-3600
	if err := f.store.CreateOrder(context.Background(), closed); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr,
		Serve: false, RefreshedAt: accT0 - 3600, WrittenAt: accT0 - 3600}); err != nil {
		t.Fatal(err)
	}
	expect := accT0 + f.br.accountStaleSecs()
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.br.Accounts = failingFeedOfDay{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		f.br.FollowFeed(ctx, nil)
		close(done)
	}()
	clock.to(accT0 + 5*60 + 1)
	deadline := time.Now().Add(10 * time.Second)
	var told []recordedAlert
	for time.Now().Before(deadline) {
		if told = rec.ofKind(alert.KindAccountUnreachable); len(told) > 0 {
			break
		}
		clock.to(clock.at.Load() + 60)
		time.Sleep(2 * time.Millisecond)
	}
	if len(told) == 0 {
		t.Fatal("the unreachable alert never came")
	}
	details := told[0].details
	if details["first_stop_at"] != expect {
		t.Fatalf("the alert says the first stop is at %v, want %d; details %+v", details["first_stop_at"], expect, details)
	}
	if details["first_order"] != first {
		t.Fatalf("the alert names %+v as the first sandbox to be stopped, want %s", details["first_order"], first)
	}
}

type failingFeedOfDay struct{}

func (failingFeedOfDay) LookupKey(ctx context.Context, address string) (Key, error) {
	return Key{}, errOfDay()
}
func (failingFeedOfDay) Verdict(ctx context.Context, a, p, k string) (Verdict, error) {
	return Verdict{}, errOfDay()
}
func (failingFeedOfDay) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return nil, errOfDay()
}
func (failingFeedOfDay) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, errOfDay()
}
func (failingFeedOfDay) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, errOfDay()
}
func (failingFeedOfDay) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", errOfDay()
}

func errOfDay() error { return &dayAway{} }

type dayAway struct{}

func (*dayAway) Error() string { return "the account service is away" }

func TestAMarkedKeyWhoseLookupsFailComesBackUnreachableADayAfterTheMark(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	clock := &accClock{}
	clock.to(accT0)
	f.br.Now = func() time.Time { return time.Unix(clock.at.Load(), 0) }
	o := openOrder("day-mark", "prov-1", "sbx-day-mark", "acc-1", "pr-1", f.addr)
	o.OpenedAt, o.CreatedAt, o.UpdatedAt = accT0, accT0, accT0
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr,
		Serve: true, RefreshedAt: accT0, WrittenAt: accT0}); err != nil {
		t.Fatal(err)
	}
	mark := AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr, Type: "verdict"}
	if _, err := f.store.MoveFeedCursor(context.Background(), "0", "1", accT0, false, []AccountEvent{mark}); err != nil {
		t.Fatal(err)
	}
	f.br.Accounts = failingFeedOfDay{}
	clock.to(accT0 + 23*3600 + 59*60)
	if answers := reportOfADay(t, f, clock, "sbx-day-mark", "day-mark", 60); answers["sbx-day-mark"].Verdict != "continue" {
		t.Fatalf("before the day is over the answer is %+v", answers["sbx-day-mark"])
	}
	clock.to(accT0 + 24*3600 + 60)
	if answers := reportOfADay(t, f, clock, "sbx-day-mark", "day-mark", 60); answers["sbx-day-mark"].Reason != "account_unreachable" {
		t.Fatalf("a day after the mark the answer is %+v, want account_unreachable", answers["sbx-day-mark"])
	}
}
