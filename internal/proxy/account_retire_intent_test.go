package proxy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/events"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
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
	situations := []struct {
		name  string
		state string
		force bool
	}{
		{name: "gone", state: "", force: false},
		{name: "destroyed", state: "destroyed", force: false},
		{name: "existing_forced", state: "started", force: true},
		{name: "existing_unforced", state: "started", force: false},
	}
	writes := []struct {
		name string
		arm  func(f *adminFixture) func()
	}{
		{name: "stop marker", arm: func(f *adminFixture) func() {
			q := &onceFailingQueue{inner: &retireStopRecorder{}, fail: true}
			f.sampler.QueueStop = q.queueStop
			return func() { q.fail = true }
		}},
		{name: "window write", arm: func(f *adminFixture) func() { return armEvalFailOnce(f, "acct:win:") }},
		{name: "record save", arm: func(f *adminFixture) func() { return armPipelineFailOnce(f, "set", "acct:ledger:") }},
		{name: "order key", arm: func(f *adminFixture) func() { return armPipelineFailOnce(f, "set", "acctorder:") }},
		{name: "audit push", arm: func(f *adminFixture) func() { return armPipelineFailOnce(f, "lpush", "billing:events") }},
	}
	for _, situation := range situations {
		for _, write := range writes {
			t.Run(situation.name+"_"+write.name, func(t *testing.T) {
				f := newAdminFixture(t, [][]daytona.Sandbox{{}})
				seedAccountRecord(t, f, "o-cut", "sb-cut")
				f.sampler.Lookup = stubSandboxGetter{state: situation.state}
				f.sampler.QueueStop = (&retireStopRecorder{}).queueStop
				body := fmt.Sprintf(`{"reason":"stuck since monday","force":%v}`, situation.force)
				arm := write.arm(f)
				arm()
				w := f.walletDo(t, f.adminKey, "POST", "/api/account/orders/o-cut/retire", []byte(body), true, "o-cut")
				if w.Code >= 400 && situation.name == "gone" && write.name == "audit push" {
					t.Fatalf("a failed audit push must not fail the retire, got %d %s", w.Code, w.Body.String())
				}
				frames := [][]daytona.Sandbox{{}}
				fl := &frameLister{frames: frames}
				f.sampler = acctusage.NewSampler(f.ledger, fl, wallClockNow{}, zap.NewNop(), nil)
				f.sampler.Lookup = stubSandboxGetter{state: situation.state}
				f.sampler.QueueStop = (&retireStopRecorder{}).queueStop
				if err := f.sampler.Tick(context.Background()); err != nil {
					t.Fatalf("the finishing tick: %v", err)
				}
				if err := f.sampler.Tick(context.Background()); err != nil {
					t.Fatalf("the settling tick: %v", err)
				}

				orderVal, err := f.rdb.Get(context.Background(), "acctorder:o-cut").Result()
				if err != nil || !strings.Contains(orderVal, `"state":"closed"`) {
					t.Fatalf("the order must be closed after the tick, got %q %v", orderVal, err)
				}
				var retired []events.Event
				for _, e := range auditEntries(f) {
					if e.Type == events.TypeOrderRetired {
						retired = append(retired, e)
					}
				}
				if len(retired) != 1 {
					t.Fatalf("exactly one audit entry must carry the retire, got %d", len(retired))
				}
				if retired[0].OrderID != "o-cut" || retired[0].SandboxID != "sb-cut" {
					t.Fatalf("the audit entry names the order and sandbox, got %+v", retired[0])
				}
				if !strings.Contains(retired[0].Message, "stuck since monday") {
					t.Fatalf("the audit entry must carry the first request's reason, got %q", retired[0].Message)
				}
				if retired[0].User == "" {
					t.Fatal("the audit entry must carry the first request's wallet")
				}
				if n, _ := f.rdb.Exists(context.Background(), "acct:retint:o-cut").Result(); n != 0 {
					t.Fatal("the retire intent must be removed once the close is finished")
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
