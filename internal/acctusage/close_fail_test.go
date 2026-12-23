package acctusage

import (
	"context"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"
)

func failWritesHook(fail *bool) server.Hook {
	return func(c *server.Peer, cmd string, _ ...string) bool {
		if *fail && (strings.EqualFold(cmd, "set") || strings.EqualFold(cmd, "zadd") ||
			strings.EqualFold(cmd, "del")) {
			c.WriteError("WRITEDOWN the store is down")
			return true
		}
		return false
	}
}

func TestRetireReportsAFailedCloseAndRetries(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	f := &fixture{ledger: NewLedger(rdb), lister: &scriptedLister{}, clock: &fakeClock{}}
	alerter := &detailAlerter{}
	f.sampler = samplerWithAlerter(t, f, alerter, stateGetter{})
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})
	f.clock.t = anchor + 15

	fail := true
	mr.Server().SetPreHook(failWritesHook(&fail))

	res, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "boom"})
	if err == nil {
		t.Fatalf("a close failure must fail the retire, got %+v", res)
	}
	rec, gerr := f.ledger.Get(context.Background(), "sb")
	if gerr != nil || rec.Closed {
		t.Fatalf("a failed close must leave the record open, got %+v %v", rec, gerr)
	}
	if n := alerter.count(alert.Kind("acctusage_order_retired")); n != 0 {
		t.Fatalf("a failed close must raise no retire alert, got %d", n)
	}

	fail = false
	res, err = f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "boom"})
	if err != nil {
		t.Fatalf("the retry must succeed once the store is back, got %v", err)
	}
	if res.Record == nil || !res.Record.Closed {
		t.Fatalf("the retry must close the record, got %+v", res)
	}
}
