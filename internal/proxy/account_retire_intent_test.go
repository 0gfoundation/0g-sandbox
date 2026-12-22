package proxy

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/events"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"
)

type onceFailingQueue struct {
	inner *retireStopRecorder
	fail  bool
}

func (q *onceFailingQueue) queueStop(ctx context.Context, id, reason string) error {
	if q.fail {
		q.fail = false
		return errors.New("the stop marker could not be written")
	}
	return q.inner.queueStop(ctx, id, reason)
}

func armPipelineFailOnce(f *adminFixture, cmd, key string) func() {
	armed := false
	f.mr.Server().SetPreHook(func(c *server.Peer, icmd string, args ...string) bool {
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

func armEvalFailOnce(f *adminFixture, argPrefix string) func() {
	hook := &failingWindowEval{argPrefix: argPrefix}
	f.rdb.AddHook(hook)
	return func() { hook.armed = true }
}

type failingWindowEval struct {
	argPrefix string
	armed     bool
}

func (h *failingWindowEval) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *failingWindowEval) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "eval" && h.armed {
			for _, arg := range cmd.Args() {
				if s, ok := arg.(string); ok && strings.HasPrefix(s, h.argPrefix) {
					h.armed = false
					return errors.New("the window write failed")
				}
			}
		}
		return next(ctx, cmd)
	}
}
func (h *failingWindowEval) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func auditEntries(f *adminFixture) []events.Event {
	entries, err := events.List(context.Background(), f.rdb)
	if err != nil {
		return nil
	}
	return entries
}

func TestARetireCutOffMidwayIsFinishedByTheTickWithOneAuditEntry(t *testing.T) {
	writes := []struct {
		name       string
		onlyForced bool
		answer     int
		arm        func(f *adminFixture, q *onceFailingQueue) func()
	}{
		{name: "stop marker", onlyForced: true, answer: 500, arm: func(_ *adminFixture, q *onceFailingQueue) func() {
			return func() { q.fail = true }
		}},
		{name: "window write", answer: 500, arm: func(f *adminFixture, _ *onceFailingQueue) func() { return armEvalFailOnce(f, "acct:win:") }},
		{name: "record save", answer: 500, arm: func(f *adminFixture, _ *onceFailingQueue) func() {
			return armPipelineFailOnce(f, "set", "acct:ledger:")
		}},
		{name: "order key", answer: 500, arm: func(f *adminFixture, _ *onceFailingQueue) func() { return armPipelineFailOnce(f, "set", "acctorder:") }},
		{name: "audit push", answer: 200, arm: func(f *adminFixture, _ *onceFailingQueue) func() {
			return armPipelineFailOnce(f, "lpush", "billing:events")
		}},
	}
	for _, situation := range retireSituations {
		if !situation.allowed {
			continue
		}
		for _, write := range writes {
			if write.onlyForced && !situation.stops {
				continue
			}
			t.Run(situation.name+"_"+write.name, func(t *testing.T) {
				r := newRetireRun(t, situation)
				q := &onceFailingQueue{inner: r.stops}
				r.sampler.QueueStop = q.queueStop
				write.arm(r.adminFixture, q)()
				w := r.retireWith(t, context.Background(), "o-1", situation.force, "stuck since monday")
				if w.Code != write.answer {
					t.Fatalf("the fault must hit the request: want %d, got %d %s", write.answer, w.Code, w.Body.String())
				}
				if o := r.outcome(t); !o.Intent {
					t.Fatalf("the intent must wait for the tick, got %+v", o)
				}
				r.ticksAfterRestart(t)
				o := r.outcome(t)
				if err := r.finished(o, "stuck since monday"); err != nil {
					t.Fatalf("%v, got %+v", err, o)
				}
			})
		}
	}
}

func TestARepeatedRetireWhileItsIntentIsThereContinuesIt(t *testing.T) {
	f := newAdminFixture(t, [][]daytona.Sandbox{{}})
	seedAccountRecord(t, f, "o-rep", "sb-rep")
	f.sampler.Lookup = stubSandboxGetter{state: "started"}
	body := `{"reason":"stuck since monday","force":true}`
	arm := armPipelineFailOnce(f, "set", "acctorder:")
	arm()
	first := f.walletDo(t, f.adminKey, "POST", "/api/account/orders/o-rep/retire", []byte(body), true, "o-rep")
	if first.Code == 200 {
		t.Fatal("the first request must fail at the order key write")
	}
	second := f.walletDo(t, f.adminKey, "POST", "/api/account/orders/o-rep/retire", []byte(`{"reason":"another reason","force":true}`), true, "o-rep")
	if second.Code != 200 {
		t.Fatalf("a repeated request while the intent is there continues it, got %d %s", second.Code, second.Body.String())
	}
	var retired []events.Event
	for _, e := range auditEntries(f) {
		if e.Type == events.TypeOrderRetired {
			retired = append(retired, e)
		}
	}
	if len(retired) != 1 || !strings.Contains(retired[0].Message, "stuck since monday") {
		t.Fatalf("the audit entry must carry the first request's reason, got %+v", retired)
	}
	third := f.walletDo(t, f.adminKey, "POST", "/api/account/orders/o-rep/retire", []byte(body), true, "o-rep")
	if third.Code != 409 {
		t.Fatalf("after the close a repeat answers 409 order_closed, got %d %s", third.Code, third.Body.String())
	}
}
