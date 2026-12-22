package acctusage

import (
	"context"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

type resumeFixture struct {
	*fixture
	mr *miniredis.Miniredis
}

func newResumeFixture(t *testing.T) (*resumeFixture, *detailAlerter) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	f := &fixture{ledger: NewLedger(rdb), lister: &scriptedLister{}, clock: &fakeClock{t: anchor}}
	alerter := &detailAlerter{}
	f.sampler = samplerWithAlerter(t, f, alerter, goneGetter)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})
	f.clock.t = anchor + 700
	return &resumeFixture{fixture: f, mr: mr}, alerter
}

func armFailOnce(rf *resumeFixture, cmd, key string) func() {
	armed := false
	rf.mr.Server().SetPreHook(func(c *server.Peer, icmd string, args ...string) bool {
		if !armed || !strings.EqualFold(icmd, cmd) {
			return false
		}
		if len(args) == 0 || !strings.HasPrefix(args[0], key) {
			return false
		}
		armed = false
		c.WriteError("ONCE the store is down for one step")
		return true
	})
	return func() { armed = true }
}

type resumeStep struct {
	name       string
	cmd        string
	key        string
	intentSeed bool
}

var resumeSteps = []resumeStep{
	{name: "window write", cmd: "set", key: windowKeyPrefix, intentSeed: false},
	{name: "record save", cmd: "set", key: ledgerKeyPrefix, intentSeed: false},
	{name: "order key", cmd: "set", key: orderKeyPrefix, intentSeed: false},
	{name: "intent clear", cmd: "del", key: deleteIntentKeyPrefix, intentSeed: true},
}

func assertTheFailedStepLeftItsEffectMissing(t *testing.T, rf *resumeFixture, step resumeStep) {
	t.Helper()
	bg := context.Background()
	switch step.name {
	case "window write":
		ws, err := rf.ledger.QueuedWindows(bg, 0, anchor+700)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range ws {
			if w.Closed {
				t.Fatal("the armed window write must be the one that failed, not a later step")
			}
		}
	case "record save":
		if rec, err := rf.ledger.Get(bg, "sb"); err == nil && rec.Closed {
			t.Fatal("the armed record save must be the one that failed, not a later step")
		}
	case "order key":
		if order, ok, err := rf.ledger.OrderState(bg, "o-sb"); err != nil || ok && order.State == "closed" {
			t.Fatalf("the armed order key write must be the one that failed, not a later step: %+v %v", order, err)
		}
	case "intent clear":
		if !rf.ledger.HasDeleteIntent(bg, "sb") {
			t.Fatal("the armed intent clear must be the one that failed, not a later step")
		}
	}
}

func assertOrderComplete(t *testing.T, f *fixture) {
	t.Helper()
	if order, ok, _ := f.ledger.OrderState(context.Background(), "o-sb"); !ok || order.State != "closed" {
		t.Fatalf("the close must end with the order key closed, got %+v %v", order, ok)
	}
	if f.ledger.HasDeleteIntent(context.Background(), "sb") {
		t.Fatal("the close must clear the delete intent")
	}
	ws, err := f.ledger.QueuedWindows(context.Background(), 0, anchor+700)
	if err != nil {
		t.Fatal(err)
	}
	closed := 0
	for _, w := range ws {
		if w.Closed {
			closed++
		}
	}
	if closed != 1 {
		t.Fatalf("the close must leave exactly one closed window, got %d: %+v", closed, ws)
	}
}

func TestRetireRetryFinishesACloseThatFailedHalfWay(t *testing.T) {
	for _, step := range resumeSteps {
		t.Run(step.name, func(t *testing.T) {
			rf, alerter := newResumeFixture(t)
			if step.intentSeed {
				if err := rf.ledger.MarkDeleteIntent(context.Background(), "sb"); err != nil {
					t.Fatal(err)
				}
			}
			arm := armFailOnce(rf, step.cmd, step.key)
			arm()
			_, rerr := rf.sampler.RetireOrder(context.Background(), "o-sb", "halfway", false)
			if rerr == nil {
				t.Fatalf("a close failing at %s must fail the retire", step.name)
			}
			assertTheFailedStepLeftItsEffectMissing(t, rf, step)
			res, err := rf.sampler.RetireOrder(context.Background(), "o-sb", "halfway", false)
			if err != nil {
				t.Fatalf("the retire retry must finish the remaining close steps, got %v", err)
			}
			if res.Record == nil || !res.Record.Closed {
				t.Fatalf("the retry must answer 200 with the closed record, got %+v", res)
			}
			assertOrderComplete(t, rf.fixture)
			if n := alerter.count(alert.Kind("acctusage_order_retired")); n != 1 {
				t.Fatalf("the audit entry must be written once across the retries, got %d", n)
			}
		})
	}
}

func TestATickFinishesACloseThatFailedHalfWay(t *testing.T) {
	for _, step := range resumeSteps {
		t.Run(step.name, func(t *testing.T) {
			rf, _ := newResumeFixture(t)
			alerter := &detailAlerter{}
			rf.sampler = samplerWithAlerter(t, rf.fixture, alerter, goneGetter)
			if step.intentSeed {
				if err := rf.ledger.MarkDeleteIntent(context.Background(), "sb"); err != nil {
					t.Fatal(err)
				}
			}
			arm := armFailOnce(rf, step.cmd, step.key)
			arm()
			if _, err := rf.sampler.RetireOrder(context.Background(), "o-sb", "halfway", false); err == nil {
				t.Fatalf("a close failing at %s must fail the retire", step.name)
			}
			rf.lister.frames = [][]daytona.Sandbox{{}}
			if err := rf.sampler.Tick(context.Background()); err != nil {
				t.Fatalf("the completing tick: %v", err)
			}
			assertOrderComplete(t, rf.fixture)
			if step.intentSeed {
				if n := alerter.count(alert.Kind("acctusage_order_retired")); n != 0 {
					t.Fatalf("an interrupted retire with no intent must not be double-audited, got %d alerts", n)
				}
			}
		})
	}
}

func TestATickFinishesARetireWhoseRequestDiedHalfWay(t *testing.T) {
	for _, step := range resumeSteps {
		t.Run(step.name, func(t *testing.T) {
			rf, _ := newResumeFixture(t)
			alerter := &detailAlerter{}
			rf.sampler = samplerWithAlerter(t, rf.fixture, alerter, goneGetter)
			if err := rf.ledger.StoreRetireIntent(context.Background(), RetireIntent{
				OrderID: "o-sb", Reason: "halfway", Wallet: "0xop", Time: anchor,
			}); err != nil {
				t.Fatal(err)
			}
			if step.intentSeed {
				if err := rf.ledger.MarkDeleteIntent(context.Background(), "sb"); err != nil {
					t.Fatal(err)
				}
			}
			arm := armFailOnce(rf, step.cmd, step.key)
			arm()
			if _, err := rf.sampler.RetireOrder(context.Background(), "o-sb", "halfway", false); err == nil {
				t.Fatalf("a close failing at %s must fail the retire", step.name)
			}
			rf.lister.frames = [][]daytona.Sandbox{{}}
			if err := rf.sampler.Tick(context.Background()); err != nil {
				t.Fatalf("the completing tick: %v", err)
			}
			assertOrderComplete(t, rf.fixture)
			ev := alerter.first(alert.Kind("acctusage_order_retired"))
			if ev == nil || ev.fields["reason"] != "halfway" || ev.fields["wallet"] != "0xop" {
				t.Fatalf("the tick must audit the retire from its intent, got %+v", ev)
			}
			if _, err := rf.ledger.GetRetireIntent(context.Background(), "o-sb"); err != nil {
				t.Fatal(err)
			}
			if in, _ := rf.ledger.GetRetireIntent(context.Background(), "o-sb"); in != nil {
				t.Fatal("the intent must be removed once the tick finished the retire")
			}
		})
	}
}

func TestADeleteIntentCloseResumesOnTheNextTick(t *testing.T) {
	for _, step := range resumeSteps {
		t.Run(step.name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
			alerter := &detailAlerter{}
			f := &fixture{ledger: NewLedger(rdb), lister: &scriptedLister{}, clock: &fakeClock{t: anchor}}
			f.sampler = samplerWithAlerter(t, f, alerter, goneGetter)
			if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
				t.Fatal(err)
			}
			runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})
			if err := f.ledger.MarkDeleteIntent(context.Background(), "sb"); err != nil {
				t.Fatal(err)
			}
			rf := &resumeFixture{fixture: f, mr: mr}
			arm := armFailOnce(rf, step.cmd, step.key)
			arm()
			f.clock.t = anchor + 15
			if err := f.sampler.Tick(context.Background()); err == nil {
				t.Fatalf("a close failing at %s must fail the tick", step.name)
			}
			f.clock.t = anchor + 75
			if err := f.sampler.Tick(context.Background()); err != nil {
				t.Fatalf("the completing tick: %v", err)
			}
			ws, err := f.ledger.QueuedWindows(context.Background(), 0, anchor+700)
			if err != nil {
				t.Fatal(err)
			}
			closed := 0
			for _, w := range ws {
				if w.Closed {
					closed++
				}
			}
			if closed != 1 {
				t.Fatalf("the resumed delete-intent close must leave exactly one closed window, got %d", closed)
			}
			if order, ok, _ := f.ledger.OrderState(context.Background(), "o-sb"); !ok || order.State != "closed" {
				t.Fatalf("the resumed delete-intent close must close the order key, got %+v %v", order, ok)
			}
			if f.ledger.HasDeleteIntent(context.Background(), "sb") {
				t.Fatal("the resumed delete-intent close must clear the intent")
			}
		})
	}
}

func TestAnAckedCloseOfAnUnsavedRecordKeepsTheRecord(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	if err := f.ledger.Create(context.Background(), seeded("sb-half")); err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-half", anchor, 30, true)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 60
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ledger.Get(context.Background(), "sb-half"); err != nil {
		t.Fatal("a record whose close was never finished must not be removed with its acked window")
	}
}
