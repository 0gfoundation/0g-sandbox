package acctbroker

// What stops and starts do to a bill, whatever their order and however late the
// minutes come. Like rules_test.go these were written from the rules; the last
// one plays random lives of a sandbox against a second reading of them.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func refusesStops(context.Context, string, string, string) (int, string, error) {
	return 400, `{"error":"Sandbox is not started"}`, nil
}

func unreachable(context.Context, string, string, string) (int, string, error) {
	return 0, "", ErrRequestUnsent
}

func (f *userFixture) press(t *testing.T, verb, id string, want int) {
	t.Helper()
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/"+verb, nil, nil); code != want {
		t.Fatalf("%s: %d %s, want %d", verb, code, body, want)
	}
}

// ranFullMinutes reports minutes in which the sandbox ran all the time, each 5 s
// after it ended, and says how many seconds were charged.
func (f *userFixture) ranFullMinutes(t *testing.T, clock *accClock, id string, from, to int64) (charged int64) {
	t.Helper()
	for start := from; start < to; start += 60 {
		clock.to(max(clock.at.Load(), accT0+start+65))
		_, secs, _ := f.accReport(t, accT0+start, map[string]int64{id: 60})
		charged += secs[id]
	}
	return charged
}

func TestRuleABurstOfStartsBuysNothing(t *testing.T) {
	for name, further := range map[string]int{"every start is taken on": 200, "all but the first are refused": 400} {
		t.Run(name, func(t *testing.T) {
			f, g, clock := accFixture(t)
			id := f.accCreate(t)
			clock.to(accT0 + 60)
			f.press(t, "stop", id, http.StatusOK)
			var asked, atOnce atomic.Int64
			g.worksBut("/start", func(context.Context, string, string, string) (int, string, error) {
				if atOnce.Add(1) != 1 {
					t.Error("two starts of one sandbox were at its provider at once")
				}
				defer atOnce.Add(-1)
				if asked.Add(1) == 1 {
					return 200, `{}`, nil
				}
				return further, `{"error":"State change in progress"}`, nil
			})
			var wg sync.WaitGroup
			for i := 0; i < 120; i++ {
				hdr := f.signUserReq(t, http.MethodPost, "/api/sandbox/"+id+"/start", []byte{}, f.key)
				wg.Add(1)
				go func() {
					defer wg.Done()
					f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", []byte{}, hdr)
				}()
			}
			wg.Wait()
			if asked.Load() != 120 {
				t.Errorf("%d of 120 starts reached the provider", asked.Load())
			}
			if got := f.ranFullMinutes(t, clock, id, 60, 360); got != 300 {
				t.Errorf("it ran for 300 s after the first start, %d s were charged", got)
			}
		})
	}
}

func TestRuleAStopOfWhatIsStillComingUpDoesNotRunForFree(t *testing.T) {
	f, g, clock := accFixture(t)
	alerts := &recordingAlerter{}
	f.br.Alerter = alerts
	id := f.accCreate(t)
	g.worksBut("/stop", refusesStops)
	var charged int64
	for round := int64(0); round < 6; round++ {
		begin := 120 + round*120
		clock.to(accT0 + begin)
		f.press(t, "start", id, http.StatusOK)
		clock.to(accT0 + begin + 1)
		f.press(t, "stop", id, http.StatusAccepted)
		if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+begin+1) || e["run_charged_until"] != float64(accT0+begin+120) {
			t.Fatalf("round %d: the entry says %v %v", round, e["stop_asked_at"], e["run_charged_until"])
		}
		clock.to(accT0 + begin + 115)
		answers, secs, _ := f.accReport(t, accT0+begin, map[string]int64{id: 55})
		if answers[id] != (ItemAnswer{Verdict: "stop", Reason: "stop_asked"}) {
			t.Fatalf("round %d: the provider is told %+v", round, answers[id])
		}
		charged += secs[id]
		clock.to(accT0 + begin + 120)
		_, secs, _ = f.accReport(t, accT0+begin+60, map[string]int64{id: 55})
		charged += secs[id]
	}
	if charged != 6*110 {
		t.Errorf("%d s ran in six rounds of start and stop, %d s were charged", 6*110, charged)
	}
	if n := len(alerts.ofKind(alert.KindProviderIgnoresStop)); n != 0 {
		t.Errorf("%d alerts about a provider that stopped each time when it was told", n)
	}
	if got := f.ranFullMinutes(t, clock, id, 840, 1080); got != 0 {
		t.Errorf("the last stop was never ended; %d s were charged two minutes and more after its start", got)
	}
}

func TestRuleAStopThatIsTakenOnLaterCountsFromThen(t *testing.T) {
	f, g, clock := accFixture(t)
	id := f.accCreate(t)
	g.worksBut("/stop", refusesStops)
	clock.to(accT0 + 5)
	f.press(t, "stop", id, http.StatusAccepted)
	g.set(g.works)
	clock.to(accT0 + 40)
	f.press(t, "stop", id, http.StatusOK)
	clock.to(accT0 + 50)
	f.press(t, "stop", id, http.StatusOK)
	if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+5) || e["run_charged_until"] != float64(accT0+40) {
		t.Errorf("refused at T0+5, taken on at T0+40: the entry says %v %v", e["stop_asked_at"], e["run_charged_until"])
	}
	if got := f.ranFullMinutes(t, clock, id, 0, 180); got != 40 {
		t.Errorf("%d s were charged, want 40", got)
	}
}

// How long a stop waits at the provider is up to its customer, who has other
// requests in front of it: whatever ran until the provider's answer is charged.
func TestRuleAStopThatWaitsAtTheProviderIsNotFreeMeanwhile(t *testing.T) {
	for _, c := range []struct{ asked, answered, until int64 }{
		{5, 57, 57},     // still coming up when it was asked for
		{130, 175, 130}, // long after the start it counts from the moment it was asked for
	} {
		f, g, clock := accFixture(t)
		id := f.accCreate(t)
		g.worksBut("/stop", func(context.Context, string, string, string) (int, string, error) {
			clock.to(accT0 + c.answered)
			return 200, `{}`, nil
		})
		clock.to(accT0 + c.asked)
		f.press(t, "stop", id, http.StatusOK)
		if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+c.asked) || e["run_charged_until"] != float64(accT0+c.until) {
			t.Errorf("%+v: the entry says %v %v", c, e["stop_asked_at"], e["run_charged_until"])
		}
		if got := f.ranFullMinutes(t, clock, id, 0, 240); got != c.until {
			t.Errorf("%+v: %d s were charged", c, got)
		}
	}
}

// At the provider the requests for one sandbox take turns, and a stop waits
// behind every archive that came before it.
func TestRuleOneArchiveOfASandboxIsUnderWayAtATime(t *testing.T) {
	f, g, _ := accFixture(t)
	id, other := f.accCreate(t), f.accCreate(t)
	arrived, letGo := make(chan struct{}, 100), make(chan struct{})
	release := sync.OnceFunc(func() { close(letGo) })
	t.Cleanup(release)
	g.worksBut("/archive", func(context.Context, string, string, string) (int, string, error) {
		arrived <- struct{}{}
		<-letGo
		return 400, `{"error":"Sandbox is not stopped"}`, nil
	})
	const presses = 30
	answers := make(chan string, presses+1)
	archive := func(id string) {
		code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/archive", nil, nil)
		answers <- fmt.Sprintf("%d %s", code, body)
	}
	for range presses {
		go archive(id)
	}
	go archive(other)
	<-arrived
	<-arrived
	time.Sleep(200 * time.Millisecond)
	if a, b := g.count("", http.MethodPost, id+"/archive"), g.count("", http.MethodPost, other+"/archive"); a != 1 || b != 1 {
		t.Errorf("%d archives of one sandbox and %d of the other are under way, want one of each", a, b)
	}
	f.press(t, "stop", id, http.StatusOK)
	release()
	for range presses + 1 {
		if a := <-answers; !strings.HasPrefix(a, "400 ") || !strings.Contains(a, "not stopped") {
			t.Errorf("an archive is answered %s", a)
		}
	}
	before := g.count("", http.MethodPost, id+"/archive")
	archive(id)
	if n := g.count("", http.MethodPost, id+"/archive"); n != before+1 {
		t.Errorf("the next archive was sent %d times", n-before)
	}
}

func TestRuleStartsThatFailLeaveTheStop(t *testing.T) {
	f, g, clock := accFixture(t)
	id := f.accCreate(t)
	g.worksBut("/stop", unreachable)
	clock.to(accT0 + 150)
	f.press(t, "stop", id, http.StatusAccepted)
	underWay, letGo := make(chan struct{}, 2), make(chan struct{})
	g.worksBut("/start", func(context.Context, string, string, string) (int, string, error) {
		underWay <- struct{}{}
		<-letGo
		return 0, "", ErrRequestUnsent
	})
	codes := make(chan int, 2)
	start := func() {
		code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil)
		codes <- code
	}
	clock.to(accT0 + 200)
	go start()
	<-underWay
	clock.to(accT0 + 203)
	go start()
	time.Sleep(100 * time.Millisecond)
	if n := g.count("", http.MethodPost, "/start"); n != 1 {
		t.Errorf("%d starts of one sandbox were under way at once", n)
	}
	close(letGo)
	if a, b := <-codes, <-codes; a != http.StatusBadGateway || b != http.StatusBadGateway {
		t.Fatalf("two starts that never left were answered %d and %d, want 502 and 502", a, b)
	}
	if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+150) {
		t.Errorf("both starts failed and the entry says stop_asked_at %v", e["stop_asked_at"])
	}
	if got := f.ranFullMinutes(t, clock, id, 120, 720); got != 30+123 {
		t.Errorf("stopped at T0+150, starts refused at T0+200 and T0+203: %d s of the ten minutes from T0+120 were charged, want 30 and the two minutes from each start", got)
	}
}

// While a start is under way no report is answered "stop". What runs meanwhile is
// charged, also when the provider refuses the start in the end.
func TestRuleARefusedStartHidesNoRunTime(t *testing.T) {
	f, g, clock := accFixture(t)
	id := f.accCreate(t)
	g.worksBut("/stop", refusesStops)
	clock.to(accT0 + 1)
	f.press(t, "stop", id, http.StatusAccepted)
	var charged int64
	for m := int64(0); m < 20; m++ {
		g.worksBut("/start", func(context.Context, string, string, string) (int, string, error) {
			_, secs, _ := f.accReport(t, accT0+m*60, map[string]int64{id: 60})
			charged += secs[id]
			return 400, `{"error":"Sandbox is not in valid state"}`, nil
		})
		clock.to(accT0 + m*60 + 65)
		f.press(t, "start", id, http.StatusBadRequest)
		if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+1) || e["run_charged_until"] != float64(accT0+m*60+185) {
			t.Fatalf("refused at T0+%d: the entry says %v %v", m*60+65, e["stop_asked_at"], e["run_charged_until"])
		}
	}
	if charged != 20*60 {
		t.Errorf("it ran for 20 minutes with a refused start in each, %d s were charged", charged)
	}
	if got := f.ranFullMinutes(t, clock, id, 1200, 1560); got != 125 {
		t.Errorf("the last of these starts was at T0+1205: %d s after T0+1200 were charged, want 125", got)
	}
}

func TestRuleARefusedStartAfterAConfirmedStopCostsNothing(t *testing.T) {
	f, g, clock := accFixture(t)
	id := f.accCreate(t)
	clock.to(accT0 + 150)
	f.press(t, "stop", id, http.StatusOK)
	g.worksBut("/start", func(context.Context, string, string, string) (int, string, error) {
		return 503, `{"error":"full"}`, nil
	})
	clock.to(accT0 + 200)
	f.press(t, "start", id, http.StatusServiceUnavailable)
	if got := f.ranFullMinutes(t, clock, id, 120, 420); got != 30 {
		t.Errorf("the provider had stopped it at T0+150 and refused to start it at T0+200: %d s from T0+120 on were charged, want 30", got)
	}
}

// The last word counts, however long a start had to wait for its turn.
func TestRuleAStartGivesWayToAStopThatCameAfterIt(t *testing.T) {
	start := func(f *userFixture, t *testing.T, id string) chan string {
		answer := make(chan string, 1)
		go func() {
			code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil)
			answer <- fmt.Sprintf("%d %s", code, body)
		}()
		return answer
	}
	check := func(f *userFixture, t *testing.T, clock *accClock, id, answer string, asked float64) {
		t.Helper()
		if !strings.HasPrefix(answer, `409 {"error":"stopped_since"`) {
			t.Errorf("the start that came before the stop is answered %s", answer)
		}
		if e := f.accEntry(t, id); e["stop_asked_at"] != asked {
			t.Errorf("the entry says stop_asked_at %v, want %v", e["stop_asked_at"], asked)
		}
		if got := f.ranFullMinutes(t, clock, id, 480, 780); got != 0 {
			t.Errorf("the last word was a stop: %d s after it were charged", got)
		}
	}
	t.Run("the account service was slow", func(t *testing.T) {
		f, g, clock := accFixture(t)
		id := f.accCreate(t)
		clock.to(accT0 + 200)
		f.press(t, "stop", id, http.StatusOK)
		waits, goOn := make(chan struct{}), make(chan struct{})
		quick := f.br.Accounts
		f.br.Accounts = slowVerdict{quick, func() { close(waits); <-goOn }}
		clock.to(accT0 + 300)
		answer := start(f, t, id)
		<-waits
		clock.to(accT0 + 305)
		f.press(t, "stop", id, http.StatusOK)
		close(goOn)
		said := <-answer
		f.br.Accounts = quick
		if n := g.count("", http.MethodPost, "/start"); n != 0 {
			t.Errorf("%d starts reached the provider", n)
		}
		check(f, t, clock, id, said, float64(accT0+200))
		f.press(t, "start", id, http.StatusOK)
	})
	t.Run("the key took long to name", func(t *testing.T) {
		f, g, clock := accFixture(t)
		id := f.accCreate(t)
		clock.to(accT0 + 200)
		f.press(t, "stop", id, http.StatusOK)
		waits, goOn := make(chan struct{}), make(chan struct{})
		first := true
		f.accounts.lookupHook = func(address string) (Key, error) {
			if first {
				first = false
				close(waits)
				<-goOn
			}
			return f.accounts.keys[strings.ToLower(address)], nil
		}
		answer := start(f, t, id)
		<-waits
		f.press(t, "stop", id, http.StatusOK)
		close(goOn)
		check(f, t, clock, id, <-answer, float64(accT0+200))
		if n := g.count("", http.MethodPost, "/start"); n != 0 {
			t.Errorf("%d starts reached the provider", n)
		}
	})
	t.Run("a start that came after the stop has ended it", func(t *testing.T) {
		f, g, clock := accFixture(t)
		id := f.accCreate(t)
		clock.to(accT0 + 200)
		waits, goOn := make(chan struct{}), make(chan struct{})
		first := true
		f.accounts.lookupHook = func(address string) (Key, error) {
			if first {
				first = false
				close(waits)
				<-goOn
			}
			return f.accounts.keys[strings.ToLower(address)], nil
		}
		answer := start(f, t, id)
		<-waits
		f.press(t, "stop", id, http.StatusOK)
		clock.to(accT0 + 210)
		f.press(t, "start", id, http.StatusOK)
		close(goOn)
		if said := <-answer; !strings.HasPrefix(said, "200 ") {
			t.Errorf("nothing is stopped any more, and the late start is answered %s", said)
		}
		if e := f.accEntry(t, id); e["stop_asked_at"] != nil {
			t.Errorf("the entry says stop_asked_at %v", e["stop_asked_at"])
		}
		if n := g.count("", http.MethodPost, "/start"); n != 2 {
			t.Errorf("%d starts reached the provider, want 2", n)
		}
	})
	t.Run("another start was under way", func(t *testing.T) {
		f, g, clock := accFixture(t)
		id := f.accCreate(t)
		clock.to(accT0 + 200)
		f.press(t, "stop", id, http.StatusOK)
		underWay, goOn := make(chan struct{}, 2), make(chan struct{})
		g.worksBut("/start", func(context.Context, string, string, string) (int, string, error) {
			underWay <- struct{}{}
			<-goOn
			return 200, `{}`, nil
		})
		clock.to(accT0 + 300)
		first := start(f, t, id)
		<-underWay
		second := start(f, t, id)
		time.Sleep(100 * time.Millisecond)
		clock.to(accT0 + 310)
		f.press(t, "stop", id, http.StatusOK)
		close(goOn)
		if said := <-first; !strings.HasPrefix(said, "200 ") {
			t.Errorf("the start that was at the provider before the stop is answered %s", said)
		}
		check(f, t, clock, id, <-second, float64(accT0+310))
		if n := g.count("", http.MethodPost, "/start"); n != 1 {
			t.Errorf("%d starts reached the provider, want the first alone", n)
		}
	})
}

func TestRuleASecondStartWaitsTenSecondsAtMost(t *testing.T) {
	if startTurnLimit != 10*time.Second {
		t.Errorf("a start waits %s for the one before it, want 10 s", startTurnLimit)
	}
	defer func(old time.Duration) { startTurnLimit = old }(startTurnLimit)
	startTurnLimit = 150 * time.Millisecond
	f, g, clock := accFixture(t)
	id := f.accCreate(t)
	clock.to(accT0 + 200)
	f.press(t, "stop", id, http.StatusOK)
	underWay, goOn := make(chan struct{}, 1), make(chan struct{})
	g.worksBut("/start", func(context.Context, string, string, string) (int, string, error) {
		underWay <- struct{}{}
		<-goOn
		return 200, `{}`, nil
	})
	first := make(chan int, 1)
	go func() {
		code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil)
		first <- code
	}()
	<-underWay
	begun := time.Now()
	code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil)
	if took := time.Since(begun); code != http.StatusConflict || !strings.Contains(string(body), `"start_under_way"`) || took > time.Second {
		t.Errorf("a second start while one hangs at the provider: %d %s after %s", code, body, took)
	}
	close(goOn)
	if code := <-first; code != http.StatusOK {
		t.Errorf("the first start: %d", code)
	}
	f.press(t, "start", id, http.StatusOK)
}

func TestRuleAStopDuringARefusedStartStays(t *testing.T) {
	for _, c := range []struct {
		first      bool // one was in force before
		confirmed  bool // the provider took on the one that came meanwhile
		want, cost int64
	}{{true, true, 120, 10}, {false, true, 360, 240}, {false, false, 360, 350}} {
		f, g, clock := accFixture(t)
		id := f.accCreate(t)
		if c.first {
			g.worksBut("/stop", unreachable)
			clock.to(accT0 + 120)
			f.press(t, "stop", id, http.StatusAccepted)
		}
		g.worksBut("/start", func(context.Context, string, string, string) (int, string, error) {
			clock.to(accT0 + 360)
			if c.confirmed {
				f.press(t, "stop", id, http.StatusOK)
			} else {
				g.worksBut("/stop", refusesStops)
				f.press(t, "stop", id, http.StatusAccepted)
			}
			return 0, "", ErrRequestUnsent
		})
		clock.to(accT0 + 350)
		f.press(t, "start", id, http.StatusBadGateway)
		if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+c.want) {
			t.Errorf("%+v: the entry says %v, want the stop of T0+%d", c, e["stop_asked_at"], c.want)
		}
		if got := f.ranFullMinutes(t, clock, id, 120, 540); got != c.cost {
			t.Errorf("%+v: %d s from T0+120 on were charged, want %d", c, got, c.cost)
		}
	}
}

// A delete ends the bill as a stop does: when the provider takes it on, and
// before that no sooner than two minutes after the last start.
func TestRuleADeleteEndsTheBillLikeAStop(t *testing.T) {
	says := func(status int, err error) accAnswer {
		return func(context.Context, string, string, string) (int, string, error) { return status, `{}`, err }
	}
	type press struct {
		at   int64
		verb string
	}
	for _, c := range []struct {
		name    string
		before  []press
		at      int64
		takes   int64 // seconds until the provider answers
		answer  accAnswer
		again   int64 // when its next try is sent, which is taken on, 0 for never
		charged []int64
	}{
		{name: "taken on", at: 30, answer: says(200, nil), charged: []int64{30, 0, 0}},
		{name: "taken on after a while", at: 30, takes: 25, answer: says(200, nil), charged: []int64{55, 0, 0}},
		{name: "gone already", at: 30, answer: says(404, nil), charged: []int64{30, 0, 0}},
		{name: "refused while it comes up, taken on a minute later", at: 10, answer: says(409, nil), again: 75, charged: []int64{60, 15, 0}},
		{name: "refused at first, then taken on after a while", at: 10, takes: 25, answer: says(409, nil), again: 75, charged: []int64{60, 40, 0}},
		{name: "never taken on", at: 10, answer: says(0, ErrRequestUnsent), charged: []int64{60, 60, 0}},
		{name: "refused long after the start", at: 150, answer: says(500, nil), charged: []int64{60, 60, 30, 0}},
		{name: "in the minute of a stop", before: []press{{130, "stop"}}, at: 140, answer: says(200, nil), charged: []int64{60, 60, 10, 0}},
		{name: "after a stop that a start ended", before: []press{{130, "stop"}, {200, "start"}}, at: 290, answer: says(409, nil),
			charged: []int64{60, 60, 10, 40, 60, 20, 0}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, g, clock := accFixture(t)
			id := f.accCreate(t)
			for _, p := range c.before {
				clock.to(accT0 + p.at)
				f.press(t, p.verb, id, http.StatusOK)
			}
			g.worksBut("DELETE /api/sandbox/"+id, func(ctx context.Context, app, method, path string) (int, string, error) {
				clock.at.Add(c.takes)
				return c.answer(ctx, app, method, path)
			})
			clock.to(accT0 + c.at)
			if code, body := f.call(t, http.MethodDelete, "/api/sandbox/"+id, nil, nil); code/100 != 2 && code != http.StatusNotFound {
				t.Fatalf("the delete: %d %s", code, body)
			}
			if c.again != 0 {
				g.worksBut("DELETE /api/sandbox/"+id, func(context.Context, string, string, string) (int, string, error) {
					clock.at.Add(c.takes)
					return 200, `{}`, nil
				})
				clock.to(accT0 + c.again)
				if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			for i, want := range c.charged {
				start := accT0 + 60*int64(i)
				clock.to(max(clock.at.Load(), start+65))
				if _, secs, disk := f.accReport(t, start, map[string]int64{id: 60}); secs[id] != want || !disk[id] {
					t.Errorf("minute T0+%d: %d s charged, want %d", 60*i, secs[id], want)
				}
			}
		})
	}
}

// storeWithAStop has a stop come in at the last moment before a start is written.
type storeWithAStop struct {
	Store
	at int64
}

func (s *storeWithAStop) StartOrder(ctx context.Context, orderID string, payer TripleVerdict, keyState KeyState, address string, byItsApp bool, stopPresses, now int64) (*Order, error) {
	if _, err := s.Store.AskStop(ctx, orderID, s.at); err != nil {
		return nil, err
	}
	return s.Store.StartOrder(ctx, orderID, payer, keyState, address, byItsApp, stopPresses, now)
}

func TestRuleAStopJustBeforeAStartIsWrittenStays(t *testing.T) {
	f, g, clock := accFixture(t)
	id := f.accCreate(t)
	clock.to(accT0 + 200)
	f.br.Store = &storeWithAStop{f.store, accT0 + 199}
	f.press(t, "start", id, http.StatusConflict)
	if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+199) || g.count("", http.MethodPost, "/start") != 0 {
		t.Errorf("a stop came in while the start was written: the entry says %v, %d starts were sent", e["stop_asked_at"], g.count("", http.MethodPost, "/start"))
	}
}

func TestRuleAMinuteIsMeasuredAgainstTheStopsOfItsOwnTime(t *testing.T) {
	f, _, clock := accFixture(t)
	id, beside := f.accCreate(t), f.accCreate(t)
	at := func(when int64, verb string) {
		clock.to(accT0 + when)
		f.press(t, verb, id, http.StatusOK)
	}
	at(150, "stop") // before lunch
	at(150+5*3600, "start")
	at(300+5*3600, "stop") // two short breaks after it, both in one minute
	at(310+5*3600, "start")
	at(320+5*3600, "stop")
	at(335+5*3600, "start")
	clock.to(accT0 + 420 + 5*3600)
	for _, w := range []struct{ start, want int64 }{
		{60, 60}, {120, 30}, {180, 0}, {9000, 0}, {120 + 5*3600, 30}, {180 + 5*3600, 60}, {300 + 5*3600, 60 - 10 - 15}, {360 + 5*3600, 60},
	} {
		answers, secs, disk := f.accReport(t, accT0+w.start, map[string]int64{id: 60, beside: 60})
		if answers[id].Verdict != "continue" || secs[id] != w.want || !disk[id] {
			t.Errorf("minute T0+%d: %+v, %d s charged, want continue and %d", w.start, answers[id], secs[id], w.want)
		}
		if secs[beside] != 60 {
			t.Errorf("minute T0+%d of the sandbox beside it, which was never stopped: %d s charged", w.start, secs[beside])
		}
	}
}

func TestRuleOnlyWhatBeganAfterTheProviderWasToldIsAnOverrun(t *testing.T) {
	f, g, clock := accFixture(t)
	alerts := &recordingAlerter{}
	f.br.Alerter = alerts
	id := f.accCreate(t)
	g.worksBut("/stop", unreachable)
	clock.to(accT0 + 20*60)
	f.press(t, "stop", id, http.StatusAccepted)
	clock.to(accT0 + 21*60)
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.ranFullMinutes(t, clock, id, 0, 20*60); got != 20*60 {
		t.Errorf("twenty honest minutes came at once after the stop: %d s charged", got)
	}
	if n := len(alerts.ofKind(alert.KindProviderIgnoresStop)); n != 0 {
		t.Errorf("a provider that had not been told anything: %d alerts that it ignores stops", n)
	}
}

func TestRuleAnHonestMinuteThatComesAfterTheOverrunsIsBilled(t *testing.T) {
	f, _, clock := accFixture(t)
	id := f.accCreate(t)
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr,
		Serve: false, Reason: "no_funds", RefreshedAt: accT0 + 120}); err != nil {
		t.Fatal(err)
	}
	report := func(minute, at, want int64) {
		t.Helper()
		clock.to(accT0 + at)
		if _, secs, _ := f.accReport(t, accT0+60*minute, map[string]int64{id: 60}); secs[id] != want {
			t.Errorf("minute %d, reported at T0+%d: %d s charged, want %d", minute, at, secs[id], want)
		}
	}
	report(2, 185, 60) // answered stop: from here on the provider knows
	for minute := int64(3); minute <= 8; minute++ {
		report(minute, 60*minute+65, 60)
	}
	report(9, 605, 0)
	report(1, 610, 60)
	report(10, 665, 0)
}

func TestRuleAShortStopInEveryMinuteEndsNoBill(t *testing.T) {
	f, _, clock := accFixture(t)
	alerts := &recordingAlerter{}
	f.br.Alerter = alerts
	id := f.accCreate(t)
	at := func(when int64, verb string) {
		clock.to(accT0 + when)
		f.press(t, verb, id, http.StatusOK)
	}
	var charged int64
	at(50, "stop")
	for m := int64(1); m <= 20; m++ {
		at(m*60, "start")
		at(m*60+50, "stop")
		clock.to(accT0 + m*60 + 55)
		_, secs, _ := f.accReport(t, accT0+(m-1)*60, map[string]int64{id: 50})
		charged += secs[id]
	}
	if charged != 20*50 {
		t.Errorf("%d s ran, all outside every stop; %d s were charged", 20*50, charged)
	}
	if n := len(alerts.ofKind(alert.KindProviderIgnoresStop)); n != 0 {
		t.Errorf("%d alerts about a provider that obeyed every stop at once", n)
	}
}

func TestRuleAStopAfterAStartIsNotTheOneBefore(t *testing.T) {
	f, g, clock := accFixture(t)
	id := f.accCreate(t)
	old := stopAnswerLimit
	stopAnswerLimit = 200 * time.Millisecond
	defer func() { stopAnswerLimit = old }()
	release := make(chan struct{})
	var stops atomic.Int64
	g.worksBut("/stop", func(context.Context, string, string, string) (int, string, error) {
		if stops.Add(1) == 1 {
			<-release
		}
		return 200, `{}`, nil
	})
	clock.to(accT0 + 200)
	f.press(t, "stop", id, http.StatusAccepted)
	clock.to(accT0 + 210)
	f.press(t, "start", id, http.StatusOK)
	clock.to(accT0 + 220)
	f.press(t, "stop", id, http.StatusOK)
	if stops.Load() != 2 {
		t.Errorf("two stops with a start between them made %d calls to the provider", stops.Load())
	}
	clock.to(accT0 + 230)
	close(release) // the answer to the first one says nothing about the second
	time.Sleep(50 * time.Millisecond)
	if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+220) || e["run_charged_until"] != float64(accT0+220) {
		t.Errorf("the entry says %v %v, want the second stop", e["stop_asked_at"], e["run_charged_until"])
	}
}

func TestRuleTheAnswerToAStopThatAStartEndedChangesNothing(t *testing.T) {
	f, g, clock := accFixture(t)
	id := f.accCreate(t)
	old := stopAnswerLimit
	stopAnswerLimit = 100 * time.Millisecond
	defer func() { stopAnswerLimit = old }()
	release := make(chan struct{})
	g.worksBut("/stop", func(context.Context, string, string, string) (int, string, error) {
		<-release
		return 200, `{}`, nil
	})
	clock.to(accT0 + 200)
	f.press(t, "stop", id, http.StatusAccepted)
	clock.to(accT0 + 210)
	f.press(t, "start", id, http.StatusOK)
	g.worksBut("/stop", refusesStops)
	clock.to(accT0 + 220)
	f.press(t, "stop", id, http.StatusAccepted) // still coming up
	close(release)
	time.Sleep(50 * time.Millisecond)
	if e := f.accEntry(t, id); e["run_charged_until"] != float64(accT0+330) {
		t.Errorf("started at T0+210 and stopped at T0+220 while it came up: charged until %v, want T0+330", e["run_charged_until"])
	}
}

// Whoever signed a request and leaves has asked for it all the same.
func TestRuleASignedRequestStandsWithoutItsClient(t *testing.T) {
	f, g, clock := accFixture(t)
	ids := map[string]string{}
	for _, verb := range []string{"start", "stop", "archive", "delete"} {
		ids[verb] = f.accCreate(t)
	}
	clock.to(accT0 + 150)
	f.press(t, "stop", ids["start"], http.StatusOK)
	f.press(t, "stop", ids["archive"], http.StatusOK)
	g.forget()
	const slow = 150 * time.Millisecond
	asked := make(chan struct{}, 100) // the signature is good, the account service is asked
	f.accounts.lookupHook = func(address string) (Key, error) {
		asked <- struct{}{}
		time.Sleep(slow)
		return f.accounts.keys[strings.ToLower(address)], nil
	}
	g.set(func(ctx context.Context, app, method, path string) (int, string, error) {
		select {
		case <-time.After(slow):
			return g.works(ctx, app, method, path)
		case <-ctx.Done():
			return 0, "", ErrRequestUnanswered
		}
	})
	var served sync.WaitGroup
	handler := f.br.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer served.Done()
		handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	clock.to(accT0 + 200)
	leave := func(method, path string, body []byte) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range f.signUserReq(t, method, path, body, f.key) {
			req.Header.Set(k, v)
		}
		served.Add(1)
		go func() { <-asked; cancel() }()
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			t.Fatalf("%s %s: the client was to leave before the answer", method, path)
		}
		served.Wait()
		for len(asked) > 0 {
			<-asked
		}
	}
	leave(http.MethodPost, "/api/sandbox", createBody(f, nil))
	for verb, id := range ids {
		if verb == "delete" {
			leave(http.MethodDelete, "/api/sandbox/"+id, []byte{})
		} else {
			leave(http.MethodPost, "/api/sandbox/"+id+"/"+verb, []byte{})
		}
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderPlacing, OrderOpen, OrderClosed, OrderAbandoned)
	if err != nil || len(orders) != 5 {
		t.Fatalf("%d orders, want the four and the one whose client left: %v", len(orders), err)
	}
	for _, o := range orders {
		switch o.SandboxID {
		case ids["start"]:
			if o.StopAskedAt != 0 || o.StartedAt != accT0+200 || g.count("", http.MethodPost, o.SandboxID+"/start") != 1 {
				t.Errorf("the start: %+v", o)
			}
		case ids["stop"]:
			if o.StopAskedAt != accT0+200 || o.StopConfirmedAt != accT0+200 {
				t.Errorf("the stop: %+v", o)
			}
		case ids["archive"]:
			if g.count("", http.MethodPost, o.SandboxID+"/archive") != 1 {
				t.Error("the archive never reached the provider")
			}
		case ids["delete"]:
			if o.State != OrderClosed || g.count("", http.MethodDelete, o.SandboxID) != 1 {
				t.Errorf("the delete: %+v", o)
			}
		default:
			if o.State != OrderOpen || o.SandboxID == "" {
				t.Errorf("the create: %+v", o)
			}
		}
	}
}

func TestRuleAnAccountServiceThatHangsHoldsUpNoStopForLong(t *testing.T) {
	f, g, _ := accFixture(t)
	id := f.accCreate(t)
	oldAnswer, oldLookup, oldLastKey := stopAnswerLimit, keyLookupLimit, lastKeyWaitLimit
	stopAnswerLimit, keyLookupLimit, lastKeyWaitLimit = 600*time.Millisecond, 300*time.Millisecond, 300*time.Millisecond
	defer func() { stopAnswerLimit, keyLookupLimit, lastKeyWaitLimit = oldAnswer, oldLookup, oldLastKey }()
	hang := make(chan struct{})
	defer close(hang)
	f.br.forgetLastKey(f.addr)
	f.br.Accounts = &hangingLookups{AccountClient: f.accounts, hang: hang}
	begun := time.Now()
	code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil)
	if took := time.Since(begun); code != http.StatusServiceUnavailable || !strings.Contains(string(body), "account_unavailable") || took > 500*time.Millisecond {
		t.Errorf("a stop whose key nobody names: %d %s after %s", code, body, took)
	}

	// The time that it took to name the key is part of the ten seconds.
	f.br.Accounts = &hangingLookups{AccountClient: f.accounts, slow: 200 * time.Millisecond}
	g.worksBut("/stop", func(context.Context, string, string, string) (int, string, error) { <-hang; return 200, `{}`, nil })
	begun = time.Now()
	f.press(t, "stop", id, http.StatusAccepted)
	if took := time.Since(begun); took < 500*time.Millisecond || took > 750*time.Millisecond {
		t.Errorf("a stop at a silent provider after 200 ms for the key was answered after %s, want 600 ms in all", took)
	}
}

func TestRuleAnAccountServiceThatHangsHoldsUpNoStartForLong(t *testing.T) {
	if verdictLimit != 10*time.Second {
		t.Errorf("the account service has %s for a verdict, want 10 s", verdictLimit)
	}
	defer func(old time.Duration) { verdictLimit = old }(verdictLimit)
	verdictLimit = 150 * time.Millisecond
	f, g, clock := accFixture(t)
	id := f.accCreate(t)
	clock.to(accT0 + 200)
	f.press(t, "stop", id, http.StatusOK)
	f.br.Accounts = hangingVerdicts{f.accounts}
	g.forget()
	for path, body := range map[string][]byte{"/api/sandbox": createBody(f, nil), "/api/sandbox/" + id + "/start": nil} {
		begun := time.Now()
		code, answer := f.call(t, http.MethodPost, path, body, nil)
		if took := time.Since(begun); code != http.StatusServiceUnavailable || !strings.Contains(string(answer), `"account_unavailable"`) || took > time.Second {
			t.Errorf("POST %s without a verdict: %d %s after %s", path, code, answer, took)
		}
	}
	if n := len(g.calls); n != 0 {
		t.Errorf("%d calls reached a provider: %v", n, g.calls)
	}
	if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+200) {
		t.Errorf("the start did not go through, and the entry says stop_asked_at %v", e["stop_asked_at"])
	}
}

type hangingVerdicts struct{ AccountClient }

func (hangingVerdicts) Verdict(ctx context.Context, _, _, _ string) (Verdict, error) {
	<-ctx.Done()
	return Verdict{}, ctx.Err()
}

func (a hangingVerdicts) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, entries)
}

type hangingLookups struct {
	AccountClient
	hang chan struct{}
	slow time.Duration
}

func (a *hangingLookups) LookupKey(ctx context.Context, address string) (Key, error) {
	if a.hang != nil {
		select {
		case <-a.hang:
		case <-ctx.Done():
			return Key{}, ctx.Err()
		}
	}
	time.Sleep(a.slow)
	return a.AccountClient.LookupKey(ctx, address)
}

func TestRuleASlowRefusalIsAskedLastTheNextTime(t *testing.T) {
	for _, c := range []struct {
		takes  int64
		status int
		first  string
	}{{61, 503, "prov-2"}, {21, 400, "prov-2"}, {19, 503, "prov-1"}, {61, 200, "prov-1"}} {
		t.Run(fmt.Sprintf("%d after %d s", c.status, c.takes), func(t *testing.T) {
			f, g, clock := accFixture(t)
			g.worksBut("POST /api/sandbox", func(ctx context.Context, app, method, path string) (int, string, error) {
				if app == "prov-1" {
					clock.at.Add(c.takes)
					if c.status != 200 {
						return c.status, `{"error":"no"}`, nil
					}
				}
				return g.works(ctx, app, method, path)
			})
			f.create(t, nil)
			g.forget()
			if rec := f.create(t, nil); rec.Code != http.StatusOK {
				t.Errorf("the next create was answered %d %s", rec.Code, rec.Body)
			}
			if asked := strings.Fields(g.creates()); len(asked) == 0 || asked[0] != c.first {
				t.Errorf("the next create went to %v, want %s first", asked, c.first)
			}
		})
	}
}

type slowVerdict struct {
	AccountClient
	take func()
}

func (s slowVerdict) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	s.take()
	return s.AccountClient.Verdict(ctx, accountID, principalID, keyID)
}

func (s slowVerdict) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, s.Verdict, entries)
}

func TestRuleTheMinuteOfACreateBeginsWithTheRequest(t *testing.T) {
	for _, c := range []struct {
		lookup, verdict, provider int64
		asked                     string
	}{{0, 14, 47, "prov-1"}, {14, 0, 47, "prov-1"}, {5, 5, 49, "prov-1 prov-2"}, {0, 61, 0, "prov-1"}} {
		f, g, clock := accFixture(t)
		f.accounts.lookupHook = func(address string) (Key, error) {
			clock.at.Add(c.lookup)
			return f.accounts.keys[strings.ToLower(address)], nil
		}
		f.br.Accounts = slowVerdict{f.br.Accounts, func() { clock.at.Add(c.verdict) }}
		g.worksBut("POST /api/sandbox", func(_ context.Context, app, _, _ string) (int, string, error) {
			clock.at.Add(c.provider)
			return 503, `{"error":"no room"}`, nil
		})
		f.create(t, nil)
		if g.creates() != c.asked {
			t.Errorf("%d s for the key, %d s for the verdict, %d s for the first provider's no: asked %q, want %q", c.lookup, c.verdict, c.provider, g.creates(), c.asked)
		}
	}
}

func TestRuleEveryRaiseOfAPriceReachesTheAdmin(t *testing.T) {
	var got atomic.Int64
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if raw, _ := io.ReadAll(r.Body); strings.Contains(string(raw), "provider_price_raised") {
			got.Add(1)
		}
	}))
	defer hook.Close()
	f, _, clock := accFixture(t)
	f.prov1.rate = appauth.Rate{CPUKSecMicros: 1000}
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.br.Alerter = alert.NewWebhook(hook.URL, "broker-1", nil, 300*time.Second, zap.NewNop())
	for i, cpu := range []int64{1500, 150000} {
		clock.to(accT0 + int64(i+1)*60)
		f.prov1.rate = appauth.Rate{CPUKSecMicros: cpu}
		if err := f.br.RefreshListings(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for until := time.Now().Add(2 * time.Second); got.Load() < 2 && time.Now().Before(until); {
		time.Sleep(10 * time.Millisecond)
	}
	if got.Load() != 2 {
		t.Errorf("raised by half, a minute later a hundredfold: %d alerts", got.Load())
	}
}

func TestRuleTheSpansOfStopsAreKeptAsLongAsAMinuteMayCome(t *testing.T) {
	f, _, clock := accFixture(t)
	id := f.accCreate(t)
	clock.to(accT0 + 120)
	f.press(t, "stop", id, http.StatusOK)
	clock.to(accT0 + 600)
	f.press(t, "start", id, http.StatusOK)
	spans := func() (n int) {
		if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM order_stops`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, c := range []struct {
		after int64
		want  int
	}{{6*3600 + 600, 1}, {8 * 3600, 0}} {
		if _, err := f.store.CleanOldRows(context.Background(), 30, accT0+600+c.after); err != nil {
			t.Fatal(err)
		}
		if n := spans(); n != c.want {
			t.Errorf("%d s after the start %d spans are kept, want %d", c.after, n, c.want)
		}
	}
}

// lifeOf is a sandbox as contract §5 and §6 have it, second by second.
type lifeOf struct {
	start     int64 // the last start that was taken on, or refused while a stop was in force
	asked     int64 // the stop in force, 0 for none
	closed    int64 // when its delete was asked for, 0 before
	confirmed int64 // when the provider answered that it took on the stop or the delete
	ended     [][2]int64
	serve     bool
	told      int64   // when the provider was told to stop, 0 when it was not
	began     []int64 // the minutes with run seconds that were answered stop since then
}

func (l *lifeOf) countsFrom(asked int64) int64 {
	from := asked
	if from < l.start+120 {
		from = l.start + 120
	}
	if l.confirmed != 0 && l.confirmed < from {
		from = l.confirmed
	}
	return from
}

func (l *lifeOf) stop(now int64, confirmed bool) {
	if l.asked == 0 {
		l.asked, l.confirmed = now, 0
	}
	l.confirm(now, confirmed)
}

func (l *lifeOf) confirm(now int64, confirmed bool) {
	if confirmed && l.confirmed == 0 {
		l.confirmed = now
	}
}

func (l *lifeOf) startAgain(now int64, taken bool) {
	if l.asked == 0 && !taken {
		return
	}
	if l.asked != 0 {
		l.ended = append(l.ended, [2]int64{l.countsFrom(l.asked), now})
	}
	l.start, l.told, l.began = now, 0, nil
	if taken {
		l.asked, l.confirmed = 0, 0
	}
}

func (l *lifeOf) answer(run int64) ItemAnswer {
	switch {
	case !l.serve:
		return ItemAnswer{Verdict: "stop", Reason: "no_funds"}
	case l.asked != 0 && run > 0:
		return ItemAnswer{Verdict: "stop", Reason: "stop_asked"}
	}
	return ItemAnswer{Verdict: "continue"}
}

func (l *lifeOf) minute(begin, run, now int64) (answer ItemAnswer, charged int64) {
	for s := begin; s < begin+60; s++ {
		free := l.asked != 0 && s >= l.countsFrom(l.asked) || l.closed != 0 && s >= l.countsFrom(l.closed)
		for _, e := range l.ended {
			free = free || s >= e[0] && s < e[1]
		}
		if !free {
			charged++
		}
	}
	charged = min(charged, run)
	if answer = l.answer(run); answer.Verdict == "continue" {
		l.told, l.began = 0, nil
		return answer, charged
	}
	if run > 0 {
		if l.told != 0 && begin >= l.told {
			if len(l.began) >= 5 {
				charged = 0
			}
			l.began = append(l.began, begin)
		}
		if l.told == 0 {
			l.told = now
		}
	}
	return answer, charged
}

func TestRuleRandomLives(t *testing.T) {
	type said struct {
		status int
		err    error
	}
	starts := []said{{200, nil}, {200, nil}, {200, nil}, {500, nil}, {0, ErrRequestUnanswered}, {400, nil}, {409, nil}, {503, nil}, {0, ErrRequestUnsent}}
	stops := []said{{200, nil}, {200, nil}, {200, nil}, {400, nil}, {500, nil}, {0, ErrRequestUnsent}, {0, ErrRequestUnanswered}}
	minutes, free, capped := 0, 0, 0
	for seed := int64(1); seed <= 40; seed++ {
		rnd := rand.New(rand.NewSource(seed))
		f, g, clock := accFixtureBig(t)
		id := f.accCreate(t)
		life := &lifeOf{serve: true, start: accT0}
		now, next, log := accT0, accT0, ""
		report := func() {
			t.Helper()
			run := []int64{0, 60, 60, rnd.Int63n(61)}[rnd.Intn(4)]
			before := *life
			want, charged := life.minute(next, run, now)
			answers, secs, disk := f.accReport(t, next, map[string]int64{id: run})
			if answers[id] != want || secs[id] != charged || !disk[id] {
				t.Fatalf("seed %d: minute T0+%d with %d s, reported at T0+%d: %+v, %d s charged, disk %v; by the rules %+v and %d\n%+v\n%s",
					seed, next-accT0, run, now-accT0, answers[id], secs[id], disk[id], want, charged, before, log)
			}
			minutes++
			if charged < run {
				free++
			}
			if len(life.began) > 5 {
				capped++
			}
			if rnd.Intn(5) == 0 {
				run := rnd.Int63n(61)
				again, secs, disk := f.accReport(t, next, map[string]int64{id: run})
				if again[id] != life.answer(run) || secs[id] != 0 || disk[id] {
					t.Fatalf("seed %d: the minute T0+%d again: %+v, %d s and disk %v charged", seed, next-accT0, again[id], secs[id], disk[id])
				}
			}
		}
		for step := 0; step < 50; step++ {
			now += rnd.Int63n(70)
			clock.to(now)
			switch what := rnd.Intn(10); {
			case what < 3:
				a := stops[rnd.Intn(len(stops))]
				g.worksBut("/stop", func(context.Context, string, string, string) (int, string, error) { return a.status, `{}`, a.err })
				f.press(t, "stop", id, map[bool]int{true: http.StatusOK, false: http.StatusAccepted}[a.status == 200])
				life.stop(now, a.status == 200)
				log += fmt.Sprintf(" stop@%d/%d", now-accT0, a.status)
			case what < 6:
				a := starts[rnd.Intn(len(starts))]
				g.worksBut("/start", func(context.Context, string, string, string) (int, string, error) { return a.status, `{}`, a.err })
				code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil)
				if !life.serve && code != http.StatusForbidden {
					t.Fatalf("seed %d: a start without money answered %d", seed, code)
				}
				if life.serve {
					life.startAgain(now, !startRefused(a.status, a.err))
				}
				log += fmt.Sprintf(" start@%d/%d", now-accT0, code)
			case what == 6 && rnd.Intn(3) == 0:
				life.serve = !life.serve
				v := f.accounts.verdicts["acc-1/pr-1/"+f.addr]
				v.Serve, v.Reason = life.serve, map[bool]string{false: "no_funds"}[life.serve]
				f.accounts.verdicts["acc-1/pr-1/"+f.addr] = v
			}
			if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr,
				Serve: life.serve, Reason: map[bool]string{false: "no_funds"}[life.serve], RefreshedAt: now}); err != nil {
				t.Fatal(err)
			}
			if rnd.Intn(4) == 0 {
				continue // the reports are late
			}
			for ; next+60 <= now; next += 60 {
				report()
			}
			e := f.accEntry(t, id)
			if life.asked == 0 && (e["stop_asked_at"] != nil || e["run_charged_until"] != nil) ||
				life.asked != 0 && (e["stop_asked_at"] != float64(life.asked) || e["run_charged_until"] != float64(life.countsFrom(life.asked))) {
				t.Fatalf("seed %d at T0+%d: the entry says %v %v, by the rules %+v\n%s", seed, now-accT0, e["stop_asked_at"], e["run_charged_until"], life, log)
			}
		}
		now += rnd.Int63n(70)
		clock.to(now)
		a := stops[rnd.Intn(len(stops))]
		g.worksBut("DELETE /api/sandbox/"+id, func(context.Context, string, string, string) (int, string, error) { return a.status, `{}`, a.err })
		if code, body := f.call(t, http.MethodDelete, "/api/sandbox/"+id, nil, nil); code/100 != 2 {
			t.Fatalf("seed %d: the delete: %d %s", seed, code, body)
		}
		life.closed = now
		life.confirm(now, a.status == 200)
		log += fmt.Sprintf(" delete@%d/%d", now-accT0, a.status)
		if a.status != 200 && rnd.Intn(2) == 0 {
			now += 60 + rnd.Int63n(60)
			clock.to(now)
			g.set(g.works)
			if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
				t.Fatal(err)
			}
			life.confirm(now, true)
			log += fmt.Sprintf(" again@%d", now-accT0)
		}
		for ; next <= life.closed+120; next += 60 {
			now = max(now, next+60)
			clock.to(now)
			report()
		}
	}
	if free < 100 || capped < 10 {
		t.Errorf("%d minutes, %d of them with free run seconds and %d past the cap: too few to say much", minutes, free, capped)
	}
	t.Logf("%d minutes, %d of them with free run seconds, %d past the cap", minutes, free, capped)
}
