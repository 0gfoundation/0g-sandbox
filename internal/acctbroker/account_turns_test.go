package acctbroker

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"net/http"
	"testing/synctest"
)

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

type l1Alerter struct {
	mu      sync.Mutex
	entries []alert.Entry
}

func l1Pending(t *testing.T, store *SQLiteStore, account string) int {
	t.Helper()
	pending, err := store.PendingOutbox(context.Background(), 1_000_000)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range pending {
		if e.Items[0].AccountID == account {
			n++
		}
	}
	return n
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

func l1Service(now func() time.Time) *l1Accounts {
	return &l1Accounts{
		maxItemAge: 3600,
		now:        now,
		hang:       map[string]bool{},
		fail:       map[string]bool{},
		drop:       map[string]bool{},
		unknown:    map[string]bool{},
		reject:     map[string]bool{},
		applied:    map[string]bool{},
	}
}

func l1Broker(t *testing.T, accounts []string, svc *l1Accounts, alerter alert.Alerter, now func() time.Time) (*SQLiteStore, *Broker) {
	t.Helper()
	dir := t.TempDir()
	store, err := OpenSQLite(dir + "/l1.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	br := &Broker{Store: store,
		AppID:      "broker-1",
		Accounts:   svc,
		MaxItemAge: 3600,
		Now:        now,
		Alerter:    alerter}
	ts := now().Unix()
	if err := store.UpsertListing(context.Background(), &Listing{AppID: "prov-1",
		URL:           "https://p.example",
		Owner:         "0xowner",
		State:         ListingListed,
		BrokerAppID:   "broker-1",
		FirstListedAt: ts - 7200,
		CreatedAt:     ts,
		UpdatedAt:     ts,
		Rate:          appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000}}); err != nil {
		t.Fatal(err)
	}
	for _, acc := range accounts {
		sbx := "sbx-" + acc
		if err := store.CreateOrder(context.Background(), openOrder("ord-"+acc, "prov-1", sbx, acc, "pr-"+acc, "key-"+acc)); err != nil {
			t.Fatal(err)
		}
		if err := store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: acc, PrincipalID: "pr-" + acc,
			KeyID: "key-" + acc, Serve: true, RefreshedAt: ts}); err != nil {
			t.Fatal(err)
		}
	}
	return store, br
}

func l1ReportMinute(t *testing.T, br *Broker, windowStart int64, accounts ...string) []AccountItem {
	t.Helper()
	items := []map[string]any{}
	for _, acc := range accounts {
		items = append(items, map[string]any{
			"sandbox_id": "sbx-" + acc, "order_id": "ord-" + acc, "account_id": acc,
			"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false})
	}
	raw, _ := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": items})
	code, _, _, billed, err := br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	return billed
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

func TestM6SomebodyIsToldWhenTheAccountsCannotBeListed(t *testing.T) {
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	alerter := &l1Alerter{}
	_, br := l1Broker(t, []string{"acc-1"}, l1Service(clock), alerter, clock)
	l1ReportMinute(t, br, now-60, "acc-1")
	now += 16 * 60
	br.Store = &m6NoList{br.Store}
	if err := br.DrainOutbox(context.Background(), 100); err == nil {
		t.Fatal("the pass should fail")
	}
	if got := len(alerter.ofKind(KindAccountChargesWaiting)); got != 1 {
		t.Fatalf("nothing is charged and nobody is told: %d alerts, want 1", got)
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

func TestB11TheAccountServiceDownIsUnavailableOnEveryRoute(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.accounts.failFor.Store(1)
	for _, route := range b11BareRoutes(t) {
		code, hdr, body := b11Authed(t, f, route.method, route.path, nil)
		b11AssertError(t, code, hdr, body, http.StatusServiceUnavailable, "account_unavailable")
	}
}

func TestD1ATransientReadErrorChangesNothing(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	d11Create(t, f)
	f.accounts.lookupHook = func(addr string) (Key, error) {
		return Key{}, context.DeadlineExceeded
	}
	if err := f.br.handleAccountEvents(context.Background(), []AccountEvent{{Type: "key", KeyID: f.addr}}); err != nil {
		t.Fatal(err)
	}
	var marked int64
	if err := f.store.db.QueryRow(`SELECT marked_at FROM key_states WHERE key_id=?`, f.addr).Scan(&marked); err != nil {
		t.Fatalf("the payer that could not be read is not marked: %v", err)
	}
	if marked == 0 {
		t.Fatal("nobody reads the payer of the failed lookup again")
	}
	unusable, err := f.store.KeyUnusable(context.Background(), f.addr, 1800000000)
	if err != nil {
		t.Fatal(err)
	}
	if unusable {
		t.Fatal("a transient account error must not change the mark")
	}
}

func TestR4HeldOutcomesAlertOncePerAccountPerHour(t *testing.T) {
	f := newUsageFixture(t)
	cl := &clockBox{t: f.br.Now()}
	f.br.Now = cl.Now
	acct := &r4P7Account{held: true}
	f.br.Accounts = acct
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.report(t, nil)
	f.report(t, func(body map[string]any) {
		body["window_start"] = int64(1800000000 - 120)
		body["window_end"] = int64(1800000000 - 60)
	})
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if n := heldAlertsFor(rec, "acc-1"); n != 1 {
		t.Fatalf("held outcomes raised %d alerts for acc-1, want 1", n)
	}
	f.report(t, func(body map[string]any) {
		body["window_start"] = int64(1800000000 - 180)
		body["window_end"] = int64(1800000000 - 120)
	})
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if n := heldAlertsFor(rec, "acc-1"); n != 1 {
		t.Fatalf("a second held within the hour raised %d alerts for acc-1, want still 1", n)
	}
	cl.advance(61 * time.Minute)
	f.report(t, func(body map[string]any) {
		body["window_start"] = int64(1800000000 + 3600)
		body["window_end"] = int64(1800000000 + 3660)
	})
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if n := heldAlertsFor(rec, "acc-1"); n != 2 {
		t.Fatalf("a held after an hour raised %d alerts for acc-1, want 2 total", n)
	}
}

func (g *r5HangingGateway) shutdown() { g.once.Do(func() { close(g.release) }) }

func TestR5SlotWaitHonoursThePassDeadline(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.PassDeadline = 300 * time.Millisecond
	gate := &r5HangingGateway{release: make(chan struct{})}
	f.br.ProviderGateway = gate
	defer gate.shutdown()
	r5DueDeletes(t, f, perProviderInflight+1)
	done := make(chan error, 1)
	go func() { done <- f.br.ProcessProviderDeletes(context.Background()) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("waiting for a provider slot held the delete pass past its deadline")
	}
}
