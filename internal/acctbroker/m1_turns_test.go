package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

type m1End string

const (
	m1Answers m1End = "answers"
	m1Hangs   m1End = "hangs"
	m1Fails   m1End = "fails"
	// Answers, but the first item of the account's tenth minute never gets an outcome.
	m1Leaves m1End = "leaves one out"
)

type m1Account struct {
	id        string
	sandboxes int
	from      int
	call      func(minute, items int) (time.Duration, m1End)
}

// The account service with a clock: it refuses what is older than an hour and notices when it is called too often at once.
type m1Service struct {
	start    time.Time
	accounts map[string]*m1Account
	mu       sync.Mutex
	known    map[string]bool
	charged  map[string]int
	tooOld   map[string]int
	calls    map[string]int
	busy     map[string]bool
	atOnce   int
	mostOnce int
	twice    bool
	waiting  map[string]int
}

func (s *m1Service) LookupKey(context.Context, string) (Key, error) { return Key{}, ErrKeyUnknown }
func (s *m1Service) Verdict(context.Context, string, string, string) (Verdict, error) {
	return Verdict{Serve: true}, nil
}
func (s *m1Service) Feed(context.Context, string) ([]AccountEvent, string, error) {
	return nil, "", nil
}
func (s *m1Service) ReclaimCheck(context.Context, string) (bool, error) { return false, nil }

func (s *m1Service) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	account := items[0].AccountID
	s.mu.Lock()
	takes, end := s.accounts[account].call(int(time.Since(s.start)/time.Minute), len(items))
	s.calls[account]++
	s.atOnce++
	s.mostOnce = max(s.mostOnce, s.atOnce)
	s.twice = s.twice || s.busy[account]
	s.busy[account] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.atOnce--
		s.busy[account] = false
		s.mu.Unlock()
	}()
	if end == m1Hangs {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	select {
	case <-time.After(takes):
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	if end == m1Fails {
		return nil, nil, errors.New("502")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	outcomes := []ItemOutcome{}
	for i, it := range items {
		if it.AccountID != account {
			return nil, nil, errors.New("one call, two accounts")
		}
		outcome := "applied"
		switch {
		case s.known[it.EventID]:
			outcome = "duplicate"
		case it.WindowEnd < time.Now().Unix()-3600:
			outcome = "rejected"
			s.tooOld[account]++
		default:
			s.known[it.EventID] = true
			s.charged[account]++
		}
		if end == m1Leaves && it.WindowStart == s.start.Unix()+600 && i%3 == 0 {
			continue
		}
		outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: outcome})
	}
	return outcomes, nil, nil
}

func m1AddMinute(t *testing.T, store *SQLiteStore, minute int, start int64, accounts []*m1Account) {
	t.Helper()
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ws := start + int64(minute)*60
	for _, a := range accounts {
		if minute < a.from {
			continue
		}
		for i := 0; i < a.sandboxes; i++ {
			sandbox := fmt.Sprintf("%s-%d", a.id, i)
			items := []AccountItem{}
			for _, sku := range []string{"sandbox.cpu", "sandbox.mem", "sandbox.disk"} {
				items = append(items, AccountItem{EventID: eventID("prov-1", sandbox, sku, ws), WindowStart: ws, WindowEnd: ws + 60,
					AccountID: a.id, PrincipalID: "pr", KeyID: "key", SKU: sku, AmountMicros: 5, ProviderMicros: 5, ProviderID: "prov-1", Resource: sandbox})
			}
			raw, err := json.Marshal(items)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(`INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,items_json,created_at)
				VALUES ('prov-1',?,?,?,?,?)`, sandbox, ws, a.id, raw, ws); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// m1Run lives through the minutes as cmd/acctbroker does: a minute of usage, then a pass of at most 50 seconds.
func m1Run(t *testing.T, minutes, atOnce int, accounts []*m1Account) *m1Service {
	t.Helper()
	var svc *m1Service
	synctest.Test(t, func(t *testing.T) {
		_, store := k1OpenStore(t)
		defer store.Close()
		start := time.Now()
		svc = &m1Service{start: start, accounts: map[string]*m1Account{}, known: map[string]bool{}, charged: map[string]int{}, tooOld: map[string]int{},
			calls: map[string]int{}, busy: map[string]bool{}, waiting: map[string]int{}}
		for _, a := range accounts {
			svc.accounts[a.id] = a
		}
		br := &Broker{Store: store, AppID: "broker-1", Accounts: svc, MaxItemAge: 3600, ReportItemsPerCall: 200, ReportCallsAtOnce: atOnce,
			Now: time.Now, Alerter: &l1Alerter{}}
		for minute := 0; minute < minutes; minute++ {
			time.Sleep(time.Until(start.Add(time.Duration(minute+1) * time.Minute)))
			m1AddMinute(t, store, minute, start.Unix(), accounts)
			pass, cancel := context.WithTimeout(context.Background(), 50*time.Second)
			_ = br.DrainOutbox(pass, 1000)
			cancel()
		}
		rows, err := store.db.Query(`SELECT account_id, COUNT(*) FROM account_outbox WHERE sent_at=0 AND never_resend=0 GROUP BY account_id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var n int
			if err := rows.Scan(&id, &n); err != nil {
				t.Fatal(err)
			}
			svc.waiting[id] = n
		}
	})
	if atOnce == 0 {
		atOnce = 8
	}
	if svc.mostOnce > atOnce {
		t.Errorf("%d calls at the same time, want at most %d", svc.mostOnce, atOnce)
	}
	if svc.twice {
		t.Error("two calls for one account at the same time")
	}
	return svc
}

func m1Always(takes time.Duration) func(int, int) (time.Duration, m1End) {
	return func(int, int) (time.Duration, m1End) { return takes, m1Answers }
}

func m1HangsFrom(from int, takes time.Duration) func(int, int) (time.Duration, m1End) {
	return func(minute, _ int) (time.Duration, m1End) {
		if minute >= from {
			return 0, m1Hangs
		}
		return takes, m1Answers
	}
}

func m1FailsIn(bad int, takes time.Duration) func(int, int) (time.Duration, m1End) {
	return func(minute, _ int) (time.Duration, m1End) {
		if minute == bad {
			return takes, m1Fails
		}
		return takes, m1Answers
	}
}

func m1Many(n int, prefix string, call func(int, int) (time.Duration, m1End)) []*m1Account {
	out := []*m1Account{}
	for i := 0; i < n; i++ {
		out = append(out, &m1Account{id: fmt.Sprintf("%s-%03d", prefix, i), sandboxes: 1, call: call})
	}
	return out
}

func TestM1AnAccountThatAnswersLosesNothing(t *testing.T) {
	outage := func(end m1End, from, to int, takes func(items int) time.Duration) func(int, int) (time.Duration, m1End) {
		return func(minute, items int) (time.Duration, m1End) {
			if minute >= from && minute < to {
				return 50 * time.Millisecond, end
			}
			return takes(items), m1Answers
		}
	}
	quick := func(int) time.Duration { return 300 * time.Millisecond }
	for _, c := range []struct {
		name     string
		minutes  int
		atOnce   []int
		accounts func() []*m1Account
		mayLose  map[string]bool
	}{
		{"one hangs for good, one got a single 502, the others need most of a pass", 80, []int{1, 8}, func() []*m1Account {
			return append(m1Many(12, "ok", m1Always(3*time.Second)),
				&m1Account{id: "hangs", sandboxes: 1, call: m1HangsFrom(10, 3*time.Second)},
				&m1Account{id: "one502", sandboxes: 1, call: m1FailsIn(12, 3*time.Second)})
		}, map[string]bool{"hangs": true}},
		{"four slow ones fill the pass, one got a single 502", 120, []int{1, 8}, func() []*m1Account {
			return append(m1Many(4, "slow", m1Always(13*time.Second)),
				&m1Account{id: "one502", sandboxes: 1, call: m1FailsIn(12, 300*time.Millisecond)})
		}, nil},
		{"a slow one that failed once needs more than what the others leave of a pass", 120, []int{1, 8}, func() []*m1Account {
			return append(m1Many(3, "slow", m1Always(12500*time.Millisecond)),
				&m1Account{id: "slowest", sandboxes: 1, call: m1FailsIn(12, 14*time.Second)})
		}, nil},
		{"everything hangs for 50 minutes, then a big one is slow", 100, []int{1, 8}, func() []*m1Account {
			return append(m1Many(10, "small", outage(m1Hangs, 5, 55, quick)),
				&m1Account{id: "big", sandboxes: 40, call: outage(m1Hangs, 5, 55, func(int) time.Duration { return 14 * time.Second })})
		}, map[string]bool{"big": true}},
		{"slow ones with an item that never gets an outcome", 120, []int{1, 8}, func() []*m1Account {
			return append(m1Many(4, "slow", func(int, int) (time.Duration, m1End) { return 13 * time.Second, m1Leaves }),
				m1Many(5, "good", m1Always(300*time.Millisecond))...)
		}, nil},
		{"40 minutes without an answer, then 80 ms an item", 150, []int{1, 8}, func() []*m1Account {
			return []*m1Account{{id: "acc", sandboxes: 2, call: outage(m1Fails, 5, 45, func(items int) time.Duration { return time.Duration(items) * 80 * time.Millisecond })}}
		}, nil},
		{"20 hang for good and new ones come", 80, []int{2}, func() []*m1Account {
			accounts := append(m1Many(20, "hangs", m1HangsFrom(5, 300*time.Millisecond)), m1Many(3, "good", m1Always(300*time.Millisecond))...)
			for i := 0; i < 3; i++ {
				accounts = append(accounts, &m1Account{id: fmt.Sprintf("good-new-%d", i), sandboxes: 1, from: 20, call: m1Always(300 * time.Millisecond)},
					&m1Account{id: fmt.Sprintf("hangs-new-%d", i), sandboxes: 1, from: 40, call: m1HangsFrom(0, 0)})
			}
			return accounts
		}, map[string]bool{"hangs": true}},
	} {
		for _, atOnce := range c.atOnce {
			t.Run(fmt.Sprintf("%s/%d at once", c.name, atOnce), func(t *testing.T) {
				accounts := c.accounts()
				svc := m1Run(t, c.minutes, atOnce, accounts)
				for _, a := range accounts {
					hangs := len(a.id) >= 5 && a.id[:5] == "hangs"
					if c.mayLose[a.id] || (hangs && c.mayLose["hangs"]) {
						continue
					}
					if svc.tooOld[a.id] != 0 {
						t.Errorf("%s: %d items came after their hour, %d charged, %d calls", a.id, svc.tooOld[a.id], svc.charged[a.id], svc.calls[a.id])
					}
					if svc.waiting[a.id] > 30 {
						t.Errorf("%s: %d minutes still wait, %d charged, %d calls", a.id, svc.waiting[a.id], svc.charged[a.id], svc.calls[a.id])
					}
				}
			})
		}
	}
}

func TestM2APassSendsEverythingOfALargeAccount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, store := k1OpenStore(t)
		defer store.Close()
		start := time.Now()
		stopped := &m1Account{id: "stopped", sandboxes: 1, call: m1Always(100 * time.Millisecond)}
		svc := &m1Service{start: start, accounts: map[string]*m1Account{"stopped": stopped}, known: map[string]bool{}, charged: map[string]int{},
			tooOld: map[string]int{}, calls: map[string]int{}, busy: map[string]bool{}}
		br := &Broker{Store: store, AppID: "broker-1", Accounts: svc, MaxItemAge: 3600, ReportItemsPerCall: 200, Now: time.Now, Alerter: &l1Alerter{}}
		// A stopped sandbox has one item a minute, so a call is full to the last item.
		const minutes = 1200
		for m := 0; m < minutes; m++ {
			k1InsertWindow(t, store, "prov-1", fmt.Sprintf("sbx-%d", m), "stopped", start.Unix()-60, k1Pending, [][2]int64{{1, 1}}, false)
		}
		if err := br.DrainOutbox(context.Background(), 1000); err != nil {
			t.Fatal(err)
		}
		if got := l1Pending(t, store, "stopped"); got != 0 || svc.charged["stopped"] != minutes {
			t.Fatalf("%d minutes wait after the pass, %d of %d charged", got, svc.charged["stopped"], minutes)
		}
		if svc.calls["stopped"] != minutes/200 {
			t.Fatalf("%d calls for %d items, want %d", svc.calls["stopped"], minutes, minutes/200)
		}
	})
}

func TestM3ACallThatTimesOutIsTriedWithHalfOfItsItems(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, store := k1OpenStore(t)
		defer store.Close()
		start := time.Now()
		sizes := []int{}
		acc := &m1Account{id: "acc", sandboxes: 1, call: func(_, items int) (time.Duration, m1End) {
			sizes = append(sizes, items)
			return time.Duration(items) * time.Second, m1Answers
		}}
		svc := &m1Service{start: start, accounts: map[string]*m1Account{"acc": acc}, known: map[string]bool{}, charged: map[string]int{},
			tooOld: map[string]int{}, calls: map[string]int{}, busy: map[string]bool{}}
		br := &Broker{Store: store, AppID: "broker-1", Accounts: svc, MaxItemAge: 3600, ReportItemsPerCall: 48, Now: time.Now, Alerter: &l1Alerter{}}
		for m := 0; m < 40; m++ {
			k1InsertWindow(t, store, "prov-1", fmt.Sprintf("sbx-%d", m), "acc", start.Unix()-60, k1Pending, [][2]int64{{1, 1}, {2, 2}, {3, 3}}, false)
		}
		for pass := 0; pass < 60 && l1Pending(t, store, "acc") > 0; pass++ {
			_ = br.DrainOutbox(context.Background(), 1000)
		}
		if got := fmt.Sprint(sizes[:7]); got != "[48 24 12 48 24 12 48]" {
			t.Fatalf("calls carried %v, want half each time until one is answered, then the full size", got)
		}
		if got := l1Pending(t, store, "acc"); got != 0 || svc.charged["acc"] != 120 {
			t.Fatalf("%d minutes wait, %d of 120 items charged", got, svc.charged["acc"])
		}
	})
}

type m4Panics struct{ *l1Accounts }

func (a *m4Panics) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	if items[0].AccountID == "acc-1" {
		panic("the client of acc-1 is broken")
	}
	return a.l1Accounts.ReportUsage(ctx, items)
}

func TestM4APanicForOneAccountLeavesTheOthersTheirTurn(t *testing.T) {
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	svc := l1Service(clock)
	store, br := l1Broker(t, []string{"acc-1", "acc-2", "acc-3"}, svc, alert.Nop{}, clock)
	br.Accounts = &m4Panics{svc}
	br.ReportCallsAtOnce = 1
	l1ReportMinute(t, br, now-60, "acc-1", "acc-2", "acc-3")
	pass := func() (r any) {
		defer func() { r = recover() }()
		_ = br.DrainOutbox(context.Background(), 100)
		return nil
	}
	if r := pass(); r != "the client of acc-1 is broken" {
		t.Fatalf("the pass hid the panic from its runner, which tells the operator: %v", r)
	}
	for _, acc := range []string{"acc-2", "acc-3"} {
		if got := l1Pending(t, store, acc); got != 0 {
			t.Fatalf("%s has %d minutes waiting", acc, got)
		}
	}
	if got := l1Pending(t, store, "acc-1"); got != 1 {
		t.Fatalf("acc-1 has %d minutes waiting, want its one", got)
	}
	if order := br.longestWaitFirst([]string{"acc-1", "acc-2"}); br.reportTurns["acc-1"].lastCall == 0 {
		t.Fatalf("the account that panics is first in every pass: %v", order)
	}
}

func TestM5TheTurnsOfAccountsThatAreGoneAreForgotten(t *testing.T) {
	br := &Broker{}
	for i := 0; i < 500; i++ {
		br.longestWaitFirst([]string{fmt.Sprintf("acc-%d", i), "stays"})
		br.noteCall("stays", 3, callAnswered)
	}
	if got := len(br.reportTurns); got > reportTurnKeptPasses+2 {
		t.Fatalf("the turns of %d accounts are kept after 500 passes with one new account each", got)
	}
	if br.reportTurns["stays"].lastCall != 500 {
		t.Fatalf("an account that still reports lost its place: %+v", br.reportTurns["stays"])
	}
}

type m6NoList struct{ Store }

func (s *m6NoList) PendingOutboxAccounts(context.Context) ([]string, error) {
	return nil, errors.New("database disk image is malformed")
}

func TestM6SomebodyIsToldWhenTheAccountsCannotBeListed(t *testing.T) {
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	alerter := &l1Alerter{}
	_, br := l1Broker(t, []string{"acc-1"}, l1Service(clock), alerter, clock)
	l1ReportMinute(t, br, now-2100, "acc-1")
	br.Store = &m6NoList{br.Store}
	if err := br.DrainOutbox(context.Background(), 100); err == nil {
		t.Fatal("the pass should fail")
	}
	if got := len(alerter.ofKind(KindAccountChargesWaiting)); got != 1 {
		t.Fatalf("nothing is charged and nobody is told: %d alerts, want 1", got)
	}
}

func TestM7AMinuteWithoutAnOutcomeIsSentOnceAPass(t *testing.T) {
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	svc := l1Service(clock)
	store, br := l1Broker(t, []string{"acc-1"}, svc, alert.Nop{}, clock)
	br.ReportItemsPerCall = 3
	for m := int64(4); m >= 1; m-- {
		for _, it := range l1ReportMinute(t, br, now-m*60, "acc-1") {
			if m >= 3 {
				svc.drop[it.EventID] = true
			}
		}
	}
	ctx, cancel := l1PassCtx()
	defer cancel()
	if err := br.DrainOutbox(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if got := len(svc.calls()); got != 4 {
		t.Fatalf("%d calls for four minutes of three items, want 4", got)
	}
	if got := l1Pending(t, store, "acc-1"); got != 2 {
		t.Fatalf("%d minutes wait, want the two without an outcome", got)
	}
}

func TestM8EightAccountsAreReportedAtTheSameTime(t *testing.T) {
	accounts := m1Many(20, "acc", m1Always(10*time.Second))
	svc := m1Run(t, 5, 0, accounts)
	if svc.mostOnce != 8 {
		t.Fatalf("%d calls at the same time, want 8", svc.mostOnce)
	}
	for _, a := range accounts {
		if svc.charged[a.id] != 15 {
			t.Fatalf("%s: %d of 15 items charged: 20 accounts at 10 s fit into a pass", a.id, svc.charged[a.id])
		}
	}
}
