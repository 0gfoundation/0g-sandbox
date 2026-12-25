package acctbroker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

func feedPlace(t *testing.T, s *SQLiteStore) string {
	t.Helper()
	place, err := s.FeedCursor(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return place
}

type reportingClient struct {
	*k5Client
	report func(items []UsageItemReport) ([]ItemOutcome, []Verdict, error)
}

func (c *reportingClient) ReportUsage(_ context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return c.report(items)
}

func TestAVerdictThatCameWithAReportIsAsOldAsTheReport(t *testing.T) {
	f, c := k5Fixture(t, nil)
	clock := &clockBox{t: f.br.Now()}
	f.br.Now = clock.Now
	f.br.Accounts = &reportingClient{c, func(items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
		clock.advance(2 * time.Second)
		newer := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Reason: "no_funds",
			RefreshedAt: clock.Now().Unix(), WrittenAt: clock.Now().Unix() + 2, Cursor: 9}
		if err := f.store.SetTripleVerdict(context.Background(), newer); err != nil {
			t.Error(err)
		}
		clock.advance(2 * time.Second)
		var out []ItemOutcome
		for _, it := range items {
			out = append(out, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
		}
		return out, []Verdict{{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, Cursor: 5}}, nil
	}}
	f.report(t, nil)
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := p3TripleRow(t, f); got.Serve || got.Cursor != 9 {
		t.Fatalf("stored %+v: a yes from before the money ran out covers the no", got)
	}
}

// The service leaves out what is not ours and still moves the place past it.
func TestAnAnswerWithoutEventsMovesTheFeedsPlace(t *testing.T) {
	var asked []string
	f, _ := k5Fixture(t, func(_ context.Context, cursor string) ([]AccountEvent, string, error) {
		asked = append(asked, cursor)
		return nil, "12", nil
	})
	for i := 0; i < 2; i++ {
		if err := f.br.PollFeed(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(asked) != 2 || asked[1] != "12" {
		t.Fatalf("the feed was asked from %q, want the second time from 12", asked)
	}
}

func TestAfterALostPlaceAPayerIsReadOnceHoweverManySandboxes(t *testing.T) {
	f, c := k5Fixture(t, func(context.Context, string) ([]AccountEvent, string, error) { return nil, "7", ErrFeedGone })
	p1Wallet(t, f, "ord-1", "0xwallet-a")
	for _, id := range []string{"a", "b", "c", "d"} {
		p4SeedOrder(t, f, "ord-"+id, "sbx-"+id, "acc-1", "pr-1", "key-1", "0xwallet-a")
	}
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, address := range c.p1.lookups {
		if address == "0xwallet-a" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("a payer with five sandboxes was looked up %d times", n)
	}
}

type silentClient struct{ *k5Client }

func (silentClient) LookupKey(ctx context.Context, _ string) (Key, error) {
	<-ctx.Done()
	return Key{}, ctx.Err()
}

func (silentClient) Verdict(ctx context.Context, _, _, _ string) (Verdict, error) {
	<-ctx.Done()
	return Verdict{}, ctx.Err()
}

func (a silentClient) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, entries)
}

func TestTheFeedsPlaceDoesNotWaitForPayersThatCannotBeRead(t *testing.T) {
	old := feedReadBudget
	feedReadBudget = 50 * time.Millisecond
	t.Cleanup(func() { feedReadBudget = old })
	f, c := k5Fixture(t, func(context.Context, string) ([]AccountEvent, string, error) { return nil, "7", ErrFeedGone })
	f.br.Accounts = silentClient{c}
	p1Wallet(t, f, "ord-1", "0xwallet-a")
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if place := feedPlace(t, f.store); place != "7" {
		t.Fatalf("the place is %q: everybody would be read again for ever", place)
	}
	if usable, refreshedAt, ok := p1KeyState(t, f, "key-1"); ok && (usable != 1 && refreshedAt != 0) {
		t.Fatalf("a payer that could not be read counts as looked up: usable=%d refreshed=%d", usable, refreshedAt)
	}
}

func TestAPayerTheFeedCouldNotReadIsReadByTheNextPass(t *testing.T) {
	old := feedReadBudget
	feedReadBudget = 50 * time.Millisecond
	t.Cleanup(func() { feedReadBudget = old })
	f, c := k5Fixture(t, func(context.Context, string) ([]AccountEvent, string, error) { return nil, "7", ErrFeedGone })
	p1Wallet(t, f, "ord-1", "0xwallet-a")
	if _, err := f.store.db.Exec(`UPDATE orders SET opened_at=? WHERE id='ord-1'`, f.br.Now().Unix()-600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE triple_verdicts SET refreshed_at=? WHERE key_id='key-2'`, f.br.Now().Unix()-600); err != nil {
		t.Fatal(err)
	}
	f.br.Accounts = silentClient{c}
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.br.Accounts = c
	before := len(c.p1.lookups)
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := len(c.p1.lookups) - before; got != 1 {
		t.Fatalf("the next pass looked up %d payers, want the one the feed could not read (all=%v)", got, c.p1.lookups)
	}
}

func TestASecondOutageWithinTheHourIsToldToo(t *testing.T) {
	old := feedFirstRetry
	feedFirstRetry = time.Millisecond
	t.Cleanup(func() { feedFirstRetry = old })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &clockBox{}
	turn := 0
	f, _ := k5Fixture(t, func(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
		turn++
		switch turn {
		case 1, 2, 4, 5:
			clock.advance(6 * time.Minute)
			return nil, "", errors.New("down")
		case 3:
			return []AccountEvent{k5Event}, "3", nil
		}
		cancel()
		return nil, "", ctx.Err()
	})
	clock.t = f.br.Now()
	f.br.Now = clock.Now
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.br.FollowFeed(ctx, nil)
	told := 0
	for _, a := range rec.alerts {
		if a.kind == alert.KindAccountUnreachable {
			told++
		}
	}
	if told != 2 {
		t.Fatalf("two outages were told %d times", told)
	}
}

func TestTheSameEventsAgainAndAgainDoNotSpin(t *testing.T) {
	old := feedPauseOnEmpty
	feedPauseOnEmpty = 60 * time.Millisecond
	t.Cleanup(func() { feedPauseOnEmpty = old })
	f, c := k5Fixture(t, func(context.Context, string) ([]AccountEvent, string, error) {
		return []AccountEvent{k5Event}, "5", nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	f.br.FollowFeed(ctx, nil)
	if got := c.callCount(); got > 8 {
		t.Fatalf("the feed was asked %d times in 300 ms", got)
	}
}

type breakingStore struct {
	Store
	broken bool
}

func (s *breakingStore) MoveFeedCursor(ctx context.Context, place, next string, at int64, lost bool, events []AccountEvent) ([]payer, error) {
	if s.broken {
		panic("the store broke")
	}
	return s.Store.MoveFeedCursor(ctx, place, next, at, lost, events)
}

func TestAPanicWhileThePayersAreReadIsAnError(t *testing.T) {
	f, _ := k5Fixture(t, func(context.Context, string) ([]AccountEvent, string, error) {
		return []AccountEvent{k5Event}, "9", nil
	})
	store := &breakingStore{Store: f.br.Store, broken: true}
	f.br.Store = store
	if err := f.br.PollFeed(context.Background()); err == nil {
		t.Fatal("a panic of the turn was not told")
	}
	if at := feedPlace(t, f.store); at != "" {
		t.Fatalf("the place moved to %q although nobody was read", at)
	}
	store.broken = false
	if err := f.br.PollFeed(context.Background()); err != nil || feedPlace(t, f.store) != "9" {
		t.Fatalf("the next turn: %v, place %q", err, feedPlace(t, f.store))
	}
}
