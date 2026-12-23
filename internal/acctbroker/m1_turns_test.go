package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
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
	// When set, one of these minutes makes the whole call that carries it end like this.
	spoilt   []int
	spoiltBy m1End
}

// The account service with a clock: it refuses what is older than an hour and notices when it is called too often at once.
type m1Service struct {
	start    time.Time
	accounts map[string]*m1Account
	mu       sync.Mutex
	known    map[string]bool
	charged  map[string]int
	hourly   map[string]map[int]int
	lost     map[string]int
	refused  map[string]int
	calls    map[string]int
	busy     map[string]bool
	atOnce   int
	mostOnce int
	twice    bool
	waiting  map[string]int
}

func m1NewService(accounts ...*m1Account) *m1Service {
	s := &m1Service{start: time.Now(), accounts: map[string]*m1Account{}, known: map[string]bool{}, charged: map[string]int{}, hourly: map[string]map[int]int{},
		lost: map[string]int{}, refused: map[string]int{}, calls: map[string]int{}, busy: map[string]bool{}, waiting: map[string]int{}}
	for _, a := range accounts {
		s.accounts[a.id] = a
	}
	return s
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
	for _, bad := range s.accounts[account].spoilt {
		for _, it := range items {
			if it.WindowStart == s.start.Unix()+int64(bad)*60 {
				end = s.accounts[account].spoiltBy
			}
		}
	}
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
			s.refused[account]++
		default:
			s.known[it.EventID] = true
			s.charged[account]++
			if s.hourly[account] == nil {
				s.hourly[account] = map[int]int{}
			}
			s.hourly[account][int(it.WindowStart-s.start.Unix())/3600]++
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
	return m1RunWith(t, minutes, atOnce, 200, accounts)
}

func m1RunWith(t *testing.T, minutes, atOnce, itemsPerCall int, accounts []*m1Account) *m1Service {
	t.Helper()
	charges := 0
	for _, a := range accounts {
		charges += a.sandboxes * max(minutes-a.from, 0)
	}
	if raceDetector && charges > 2500 {
		t.Skipf("%d charges take minutes with the race detector; the smaller runs and the other tests of the outbox go through the same code", charges)
	}
	var svc *m1Service
	synctest.Test(t, func(t *testing.T) {
		_, store := k1OpenStore(t)
		defer store.Close()
		if _, err := store.db.Exec(`PRAGMA synchronous=OFF; PRAGMA locking_mode=EXCLUSIVE; PRAGMA journal_mode=MEMORY`); err != nil {
			t.Fatal(err)
		}
		svc = m1NewService(accounts...)
		start := svc.start
		br := &Broker{Store: store, AppID: "broker-1", Accounts: svc, MaxItemAge: 3600, ReportItemsPerCall: itemsPerCall, ReportCallsAtOnce: atOnce,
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
		for _, a := range accounts {
			for minute := a.from; minute < minutes; minute++ {
				ws := start.Unix() + int64(minute)*60
				if ws+60 >= time.Now().Unix()-3600 {
					break
				}
				for i := 0; i < a.sandboxes; i++ {
					for _, sku := range []string{"sandbox.cpu", "sandbox.mem", "sandbox.disk"} {
						if !svc.known[eventID("prov-1", fmt.Sprintf("%s-%d", a.id, i), sku, ws)] {
							svc.lost[a.id]++
						}
					}
				}
			}
		}
	})
	if atOnce == 0 {
		atOnce = 4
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
		{"one hangs for good, one got a single 502, the others need most of a pass", 80, []int{2, 0}, func() []*m1Account {
			return append(m1Many(12, "ok", m1Always(3*time.Second)),
				&m1Account{id: "hangs", sandboxes: 1, call: m1HangsFrom(10, 3*time.Second)},
				&m1Account{id: "one502", sandboxes: 1, call: m1FailsIn(12, 3*time.Second)})
		}, map[string]bool{"hangs": true}},
		{"four slow ones fill the pass, one got a single 502", 120, []int{2, 0}, func() []*m1Account {
			return append(m1Many(4, "slow", m1Always(13*time.Second)),
				&m1Account{id: "one502", sandboxes: 1, call: m1FailsIn(12, 300*time.Millisecond)})
		}, nil},
		{"a slow one that failed once needs more than what the others leave of a pass", 120, []int{2, 0}, func() []*m1Account {
			return append(m1Many(3, "slow", m1Always(12500*time.Millisecond)),
				&m1Account{id: "slowest", sandboxes: 1, call: m1FailsIn(12, 14*time.Second)})
		}, nil},
		{"everything hangs for 50 minutes, then a big one is slow", 100, []int{2, 0}, func() []*m1Account {
			return append(m1Many(10, "small", outage(m1Hangs, 5, 55, quick)),
				&m1Account{id: "big", sandboxes: 40, call: outage(m1Hangs, 5, 55, func(int) time.Duration { return 14 * time.Second })})
		}, map[string]bool{"big": true}},
		{"slow ones with an item that never gets an outcome", 120, []int{2, 0}, func() []*m1Account {
			return append(m1Many(4, "slow", func(int, int) (time.Duration, m1End) { return 13 * time.Second, m1Leaves }),
				m1Many(5, "good", m1Always(300*time.Millisecond))...)
		}, nil},
		{"40 minutes without an answer, then 80 ms an item", 150, []int{2, 0}, func() []*m1Account {
			return []*m1Account{{id: "acc", sandboxes: 2, call: outage(m1Fails, 5, 45, func(items int) time.Duration { return time.Duration(items) * 80 * time.Millisecond })}}
		}, nil},
		{"32 hang for good beside one with 60 sandboxes", 140, []int{2, 0}, func() []*m1Account {
			return append(m1Many(32, "hangs", m1HangsFrom(10, 300*time.Millisecond)), &m1Account{id: "large", sandboxes: 60, call: m1Always(300 * time.Millisecond)})
		}, map[string]bool{"hangs": true}},
		{"32 hang for good beside one with 60 sandboxes and an item that never gets an outcome", 140, []int{0}, func() []*m1Account {
			return append(m1Many(32, "hangs", m1HangsFrom(10, 300*time.Millisecond)),
				&m1Account{id: "large", sandboxes: 60, call: func(int, int) (time.Duration, m1End) { return 300 * time.Millisecond, m1Leaves }})
		}, map[string]bool{"hangs": true}},
		{"40 answer in 14 s beside one with 60 sandboxes", 140, []int{2, 0}, func() []*m1Account {
			return append(m1Many(40, "slow", m1Always(14*time.Second)), &m1Account{id: "large", sandboxes: 60, call: m1Always(300 * time.Millisecond)})
		}, nil},
		{"40 minutes without an answer, then a gateway that gives up after 10 s", 150, []int{2, 0}, func() []*m1Account {
			return []*m1Account{{id: "acc", sandboxes: 2, call: func(minute, items int) (time.Duration, m1End) {
				takes := time.Duration(items) * 80 * time.Millisecond
				if (minute >= 5 && minute < 45) || takes > 10*time.Second {
					return min(takes, 10*time.Second), m1Fails
				}
				return takes, m1Answers
			}}}
		}, nil},
		{"60 sandboxes at 100 ms an item", 140, []int{2, 0}, func() []*m1Account {
			return []*m1Account{{id: "acc", sandboxes: 60, call: func(_, items int) (time.Duration, m1End) {
				return time.Duration(items) * 100 * time.Millisecond, m1Answers
			}}}
		}, nil},
		{"nothing for 50 minutes, then 11 s a call", 130, []int{2, 0}, func() []*m1Account {
			slow := outage(m1Fails, 5, 55, func(int) time.Duration { return 11 * time.Second })
			accounts := m1Many(12, "slow", slow)
			for _, a := range accounts {
				a.sandboxes = 2
			}
			return accounts
		}, nil},
		{"26 ms an item for 80 sandboxes and a gateway that gives up after 5 s, beside 20 that hang", 120, []int{2, 0}, func() []*m1Account {
			return append(m1Many(20, "hangs", m1HangsFrom(5, 300*time.Millisecond)), &m1Account{id: "acc", sandboxes: 80, call: func(_, items int) (time.Duration, m1End) {
				if takes := time.Duration(items) * 26 * time.Millisecond; takes < 5*time.Second {
					return takes, m1Answers
				}
				return 5 * time.Second, m1Fails
			}})
		}, map[string]bool{"hangs": true}},
		{"80 ms an item for 60 sandboxes beside 50 that hang", 180, []int{0}, func() []*m1Account {
			return append(m1Many(50, "hangs", m1HangsFrom(10, 300*time.Millisecond)), &m1Account{id: "acc", sandboxes: 60, call: func(_, items int) (time.Duration, m1End) {
				return time.Duration(items) * 80 * time.Millisecond, m1Answers
			}})
		}, map[string]bool{"hangs": true}},
		{"a gateway that gives up after 4 s on a slow one with 100 sandboxes, beside 50 that hang", 180, []int{0}, func() []*m1Account {
			return append(m1Many(50, "hangs", m1HangsFrom(10, 300*time.Millisecond)), &m1Account{id: "acc", sandboxes: 100, call: func(_, items int) (time.Duration, m1End) {
				if takes := 840*time.Millisecond + time.Duration(items)*26*time.Millisecond; takes < 4*time.Second {
					return takes, m1Answers
				}
				return 4 * time.Second, m1Fails
			}})
		}, map[string]bool{"hangs": true}},
		{"12 s a call whatever its size, after 3 minutes of errors", 180, []int{0}, func() []*m1Account {
			slow := func(minute, _ int) (time.Duration, m1End) {
				if minute >= 10 && minute < 13 {
					return 100 * time.Millisecond, m1Fails
				}
				return 12 * time.Second, m1Answers
			}
			return []*m1Account{{id: "large", sandboxes: 100, call: slow}, {id: "small", sandboxes: 10, call: slow}}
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
				t.Parallel()
				accounts := c.accounts()
				svc := m1Run(t, c.minutes, atOnce, accounts)
				for _, a := range accounts {
					hangs := len(a.id) >= 5 && a.id[:5] == "hangs"
					if c.mayLose[a.id] || (hangs && c.mayLose["hangs"]) {
						continue
					}
					if svc.lost[a.id] != 0 {
						t.Errorf("%s: %d items were not charged within their hour, %d were, %d calls", a.id, svc.lost[a.id], svc.charged[a.id], svc.calls[a.id])
					}
					if svc.waiting[a.id] > 30*a.sandboxes {
						t.Errorf("%s: %d minutes still wait, %d charged, %d calls", a.id, svc.waiting[a.id], svc.charged[a.id], svc.calls[a.id])
					}
				}
			})
		}
	}
}

// More than the service can take is lost, and no more than that: a call never carries minutes that are refused while others wait.
func TestM1AnAccountThatUsesTooMuchLosesOnlyTheExcess(t *testing.T) {
	acc := &m1Account{id: "acc", sandboxes: 40, call: m1Always(14 * time.Second)}
	svc := m1RunWith(t, 240, 0, 20, []*m1Account{acc})
	// 40 sandboxes use 120 items a minute, the service takes three calls of 20 items: half of them.
	for hour := 0; hour < 3; hour++ {
		if got := 100 * svc.hourly["acc"][hour] / (40 * 3 * 60); got < 45 {
			t.Errorf("hour %d: %d %% of the use was charged, the service had time for 50 %%", hour+1, got)
		}
	}
}

func TestM1AMinuteThatSpoilsItsCallCostsOnlyItself(t *testing.T) {
	for _, end := range []m1End{m1Fails, m1Hangs} {
		acc := &m1Account{id: "acc", sandboxes: 3, call: m1Always(300 * time.Millisecond), spoilt: []int{10, 40, 95}, spoiltBy: end}
		svc := m1Run(t, 240, 0, []*m1Account{acc})
		if got, want := svc.charged["acc"]+3*svc.waiting["acc"], 240*9; got < want {
			t.Errorf("a call that %s with one minute: %d items charged or waiting, want %d", end, got, want)
		}
		if got := svc.waiting["acc"]; got > 3*3+3 {
			t.Errorf("a call that %s with one minute: %d minutes wait, want the nine of the three bad minutes", end, got)
		}
	}
}

func TestM2APassSendsEverythingOfALargeAccount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, store := k1OpenStore(t)
		defer store.Close()
		start := time.Now()
		svc := m1NewService(&m1Account{id: "stopped", sandboxes: 1, call: m1Always(100 * time.Millisecond)})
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

func TestM3ACallThatFailsIsTriedWithHalfOfItsItems(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, store := k1OpenStore(t)
		defer store.Close()
		sizes := []int{}
		svc := m1NewService(&m1Account{id: "acc", sandboxes: 1, call: func(_, items int) (time.Duration, m1End) {
			sizes = append(sizes, items)
			return time.Duration(items) * 1100 * time.Millisecond, m1Answers
		}})
		br := &Broker{Store: store, AppID: "broker-1", Accounts: svc, MaxItemAge: 3600, ReportItemsPerCall: 48, Now: time.Now, Alerter: &l1Alerter{}}
		for m := 0; m < 100; m++ {
			k1InsertWindow(t, store, "prov-1", fmt.Sprintf("sbx-%d", m), "acc", svc.start.Unix()-60, k1Pending, [][2]int64{{1, 1}, {2, 2}, {3, 3}}, false)
		}
		for pass := 0; pass < 60 && l1Pending(t, store, "acc") > 0; pass++ {
			_ = br.DrainOutbox(context.Background(), 1000)
		}
		if got := l1Pending(t, store, "acc"); got != 0 || svc.charged["acc"] != 300 {
			t.Fatalf("%d minutes wait, %d of 300 items charged", got, svc.charged["acc"])
		}
		if got := fmt.Sprint(sizes[:3]); got != "[48 24 12]" {
			t.Fatalf("the first calls carried %v, want half each time until one is answered", got)
		}
		// Thirteen items fit into the time limit.
		failed := 0
		for _, n := range sizes {
			if n > 13 {
				failed++
			}
		}
		if len(sizes) > 50 || failed > 15 {
			t.Fatalf("%d calls, %d of them too large: %v", len(sizes), failed, sizes)
		}
	})
}

func TestM3TheSizeOfTheNextCall(t *testing.T) {
	for _, c := range []struct {
		name   string
		before int
		items  int
		took   time.Duration
		end    callEnd
		want   int
	}{
		{"a full call that fails", 0, 200, time.Second, callFailed, 100},
		{"one item that fails", 1, 1, time.Second, callFailed, 1},
		{"a full call that is answered", 0, 200, 14 * time.Second, callAnswered, 0},
		{"as many as fit into 7.5 s", 3, 3, 240 * time.Millisecond, callAnswered, 93},
		{"all fit into 7.5 s", 3, 3, 100 * time.Millisecond, callAnswered, 0},
		{"a quarter more", 40, 40, 11 * time.Second, callAnswered, 50},
		{"small ones grow too", 4, 4, 11 * time.Second, callAnswered, 7},
		{"a quarter more would take too long", 120, 120, 12 * time.Second, callAnswered, 123},
		{"an account with little to send keeps its size", 100, 3, 3 * time.Second, callAnswered, 100},
		{"an answer in part is an answer", 40, 40, 11 * time.Second, callAnsweredInPart, 50},
	} {
		br := &Broker{reportTurns: map[string]reportTurn{"acc": {maxItems: c.before}}}
		br.noteCall(&waitingAccount{id: "acc"}, c.items, c.took, c.end)
		if got := br.reportTurns["acc"].maxItems; got != c.want {
			t.Errorf("%s: the next call has at most %d items, want %d", c.name, got, c.want)
		}
	}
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
	if turn := br.reportTurns["acc-1"]; !turn.failing || turn.lastCall == 0 {
		t.Fatalf("the account that panics is first in every pass: %+v", turn)
	}
}

func TestM5TheTurnsOfAccountsThatAreGoneAreForgotten(t *testing.T) {
	br := &Broker{}
	for i := 0; i < 500; i++ {
		br.lineUp([]AccountBacklog{{AccountID: fmt.Sprintf("acc-%d", i), Oldest: 60}, {AccountID: "stays", Oldest: 60}})
		br.noteCall(&waitingAccount{id: "stays"}, 3, time.Second, callAnswered)
	}
	if got := len(br.reportTurns); got > reportTurnKeptPasses+2 {
		t.Fatalf("the turns of %d accounts are kept after 500 passes with one new account each", got)
	}
	if br.reportTurns["stays"].lastCall != 500 {
		t.Fatalf("an account that still reports lost its place: %+v", br.reportTurns["stays"])
	}
}

type m6NoList struct{ Store }

func (s *m6NoList) PendingOutboxAccounts(context.Context, int64) ([]AccountBacklog, error) {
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

func TestM8FourAccountsAreReportedAtTheSameTime(t *testing.T) {
	accounts := m1Many(16, "acc", m1Always(10*time.Second))
	svc := m1Run(t, 5, 0, accounts)
	if svc.mostOnce != 4 {
		t.Fatalf("%d calls at the same time, want 4", svc.mostOnce)
	}
	for _, a := range accounts {
		if svc.charged[a.id] != 15 {
			t.Fatalf("%s: %d of 15 items charged: 16 accounts at 10 s fit into a pass", a.id, svc.charged[a.id])
		}
	}
}

func TestM9WhoseTurnItIs(t *testing.T) {
	line := func() []waitingAccount {
		return []waitingAccount{
			{id: "too-old", standing: onlyTooOld, lastCall: 1},
			{id: "failed-late", standing: failing, oldest: 60, lastCall: 9},
			{id: "failed-early", standing: failing, oldest: 600, lastCall: 2},
			{id: "newer", standing: answering, oldest: 180, lastCall: 3},
			{id: "older-called-late", standing: answering, oldest: 120, lastCall: 8},
			{id: "older-called-early", standing: answering, oldest: 120, lastCall: 4},
		}
	}
	for _, c := range []struct {
		name  string
		keeps bool // the calls do not come to an end
		want  string
	}{
		{"one call is kept for those that failed", true, "failed-early older-called-early older-called-late newer failed-late too-old"},
		{"when it comes to an end it is kept again", false, "failed-early failed-late older-called-early older-called-late newer too-old"},
	} {
		q := &outboxQueue{waiting: line()}
		got := []string{}
		for {
			account, ok := q.next()
			if !ok {
				break
			}
			got = append(got, account.id)
			if !c.keeps {
				q.finish(account.standing, account, turnEnd{})
			}
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s:\ngot  %s\nwant %s", c.name, strings.Join(got, " "), c.want)
		}
	}
}

// Everybody has fifty minutes to catch up on and the service needs a third of its time for what comes in. Whoever is found to
// answer first must not send all of its fifty minutes while those of the others run out.
func TestM10AfterAnOutageEveryAccountIsFoundAgain(t *testing.T) {
	accounts := []*m1Account{}
	for i := 0; i < 20; i++ {
		accounts = append(accounts, &m1Account{id: fmt.Sprintf("acc-%02d", i), sandboxes: 4, call: func(minute, items int) (time.Duration, m1End) {
			if minute >= 5 && minute < 55 {
				return 50 * time.Millisecond, m1Fails
			}
			return time.Duration(items) * 300 * time.Millisecond, m1Answers
		}})
	}
	svc := m1RunWith(t, 120, 0, 24, accounts)
	for _, a := range accounts {
		if svc.lost[a.id] != 0 {
			t.Errorf("%s: %d items were not charged within their hour", a.id, svc.lost[a.id])
		}
	}
}

// The others need twice of what the service can take in its time, and two calls in a row of one account fail.
func TestM11AnAccountThatFailedIsTriedAgainInAnOverload(t *testing.T) {
	accounts := m1Many(6, "busy", m1Always(14*time.Second))
	for _, a := range accounts {
		a.sandboxes = 20
	}
	failures := 0
	accounts = append(accounts, &m1Account{id: "fails-twice", sandboxes: 1, call: func(minute, _ int) (time.Duration, m1End) {
		if minute >= 150 && failures < 2 {
			failures++
			return 300 * time.Millisecond, m1Fails
		}
		return 300 * time.Millisecond, m1Answers
	}})
	svc := m1RunWith(t, 220, 0, 15, accounts)
	if svc.lost["busy-000"] == 0 || failures < 2 {
		t.Fatalf("no overload, or no failure in it: %d items lost, %d calls failed", svc.lost["busy-000"], failures)
	}
	// All minutes wait nearly an hour then, so each pass without an answer costs one.
	if got := svc.lost["fails-twice"]; got > 6 {
		t.Fatalf("%d of its items were not charged within their hour, %d were", got, svc.charged["fails-twice"])
	}
}

func TestM12WhereACallPutsItsAccount(t *testing.T) {
	for _, c := range []struct {
		name     string
		standing standing
		ends     []callEnd
		now      standing
		next     bool // the next pass takes it for one that failed
		calls    int64
	}{
		{"an answer", failing, []callEnd{callAnswered}, answering, false, 1},
		{"an answer in part", answering, []callEnd{callAnsweredInPart}, answering, true, 1},
		{"a full answer after one in part", answering, []callEnd{callAnsweredInPart, callAnswered}, answering, true, 2},
		{"an error", answering, []callEnd{callFailed}, answering, false, 1},
		{"a second error in a row", answering, []callEnd{callFailed, callFailed}, failing, true, 2},
		{"errors with an answer between them", answering, []callEnd{callFailed, callAnswered, callFailed}, answering, false, 3},
		{"an error of one that failed before", failing, []callEnd{callFailed}, failing, true, 1},
		{"no answer", answering, []callEnd{callHung}, failing, true, 1},
		{"an answer after a failure", answering, []callEnd{callFailed, callAnswered}, answering, false, 2},
		{"a call the end of the pass cut off", answering, []callEnd{callCut}, answering, false, 0},
		{"a failure with minutes that are too old", onlyTooOld, []callEnd{callFailed}, onlyTooOld, false, 1},
	} {
		br := &Broker{reportTurns: map[string]reportTurn{}}
		account := &waitingAccount{id: "acc", standing: c.standing}
		for _, end := range c.ends {
			br.noteCall(account, 3, time.Second, end)
		}
		turn := br.reportTurns["acc"]
		if account.standing != c.now || turn.failing != c.next || turn.lastCall != c.calls || account.lastCall != c.calls {
			t.Errorf("%s: %+v, %+v", c.name, account, turn)
		}
	}
}

func m13Broker(t *testing.T, store *SQLiteStore, svc *m1Service) *Broker {
	t.Helper()
	return &Broker{Store: store, AppID: "broker-1", Accounts: svc, MaxItemAge: 3600, ReportItemsPerCall: 200, Now: time.Now, Alerter: &l1Alerter{}}
}

func TestM13OnePassTriesAnAccountThatHangsOnceAndOneThatFailsWithLessAndLess(t *testing.T) {
	for _, c := range []struct {
		end  m1End
		want string
	}{{m1Hangs, "[96]"}, {m1Fails, "[96 48 24 12 6 3]"}} {
		synctest.Test(t, func(t *testing.T) {
			_, store := k1OpenStore(t)
			defer store.Close()
			sizes := []int{}
			svc := m1NewService(&m1Account{id: "acc", sandboxes: 32, call: func(_, items int) (time.Duration, m1End) {
				sizes = append(sizes, items)
				return time.Second, c.end
			}})
			m1AddMinute(t, store, -1, svc.start.Unix(), []*m1Account{{id: "acc", sandboxes: 32, from: -1}})
			pass, cancel := context.WithTimeout(context.Background(), 50*time.Second)
			defer cancel()
			if err := m13Broker(t, store, svc).DrainOutbox(pass, 1000); err == nil {
				t.Fatal("the pass should fail")
			}
			if got := fmt.Sprint(sizes); got != c.want {
				t.Fatalf("an account whose calls end with %q: calls with %s items, want %s", c.end, got, c.want)
			}
		})
	}
}

func TestM14MinutesThatAreTooOldGoLastAndStillGetTheirAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, store := k1OpenStore(t)
		defer store.Close()
		var order []string
		accounts := []*m1Account{}
		for _, id := range []string{"both", "fresh", "old"} {
			accounts = append(accounts, &m1Account{id: id, sandboxes: 1, from: -1000, call: func(_, items int) (time.Duration, m1End) {
				order = append(order, fmt.Sprint(id, " ", items/3))
				return time.Second, m1Answers
			}})
		}
		svc := m1NewService(accounts...)
		start := svc.start.Unix()
		m1AddMinute(t, store, -70, start, accounts[:1])
		m1AddMinute(t, store, -90, start, []*m1Account{accounts[0], accounts[2]})
		m1AddMinute(t, store, -2, start, accounts[:1])
		m1AddMinute(t, store, -5, start, accounts[:2])
		m1AddMinute(t, store, -60, start, accounts[1:2])
		time.Sleep(40 * time.Second) // that minute has twenty seconds left of its hour: it goes last, and is taken
		br := m13Broker(t, store, svc)
		br.ReportCallsAtOnce = 2
		if err := br.DrainOutbox(context.Background(), 1000); err != nil {
			t.Fatal(err)
		}
		slices.Sort(order[:2])
		slices.Sort(order[2:])
		if got := strings.Join(order, ", "); got != "both 2, fresh 1, both 2, fresh 1, old 1" {
			t.Fatalf("the calls were %s", got)
		}
		for _, a := range accounts {
			if got := l1Pending(t, store, a.id); got != 0 {
				t.Errorf("%s: %d minutes got no answer", a.id, got)
			}
		}
		if svc.charged["both"] != 6 || svc.refused["both"] != 6 || svc.refused["old"] != 3 || svc.charged["fresh"] != 6 {
			t.Fatalf("charged %v, refused %v", svc.charged, svc.refused)
		}
	})
}

func TestM15AnAccountsMinutesComeInTheirOrder(t *testing.T) {
	_, store := k1OpenStore(t)
	defer store.Close()
	// The provider's report of minute 2 came first.
	for i, minute := range []int64{2, 1, 4, 1, 3} {
		k1InsertWindow(t, store, "prov-1", fmt.Sprintf("sbx-%d", i), "acc", minute*60, k1Pending, [][2]int64{{1, 1}}, false)
	}
	k1InsertWindow(t, store, "prov-1", "sbx-9", "other", 9*60, k1Pending, [][2]int64{{1, 1}}, false)
	read := func(after OutboxPlace, before int64, limit int) (got string, last OutboxPlace) {
		rows, err := store.PendingOutboxForAccount(context.Background(), "acc", after, before, limit)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			got += fmt.Sprintf(" %d/%s", row.WindowStart/60, row.SandboxID)
			last = OutboxPlace{WindowStart: row.WindowStart, Seq: row.Seq}
		}
		return got, last
	}
	first, place := read(OutboxPlace{}, math.MaxInt64, 1)
	rest, _ := read(place, math.MaxInt64, 10)
	early, _ := read(OutboxPlace{}, 180, 10)
	late, _ := read(OutboxPlace{WindowStart: 180 - 1, Seq: math.MaxInt64}, math.MaxInt64, 10)
	for _, c := range [][2]string{{first, " 1/sbx-1"}, {rest, " 1/sbx-3 2/sbx-0 3/sbx-4 4/sbx-2"}, {early, " 1/sbx-1 1/sbx-3 2/sbx-0"}, {late, " 3/sbx-4 4/sbx-2"}} {
		if c[0] != c[1] {
			t.Errorf("read%s, want%s", c[0], c[1])
		}
	}
}
