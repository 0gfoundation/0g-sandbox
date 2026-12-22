package acctusage

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestAckedWindowAndClosedSurviveWritesFromBothSides(t *testing.T) {
	t.Run("ack first, then a sampler save of a stale copy", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		ledger := NewLedger(rdb)
		if err := ledger.Create(context.Background(), seeded("sb")); err != nil {
			t.Fatal(err)
		}
		recs, err := ledger.Records(context.Background())
		if err != nil || len(recs) != 1 {
			t.Fatalf("records: %v %v", recs, err)
		}
		w := seededWindow("sb", anchor, 45, false)
		if err := ledger.SettleAck(context.Background(), w); err != nil {
			t.Fatal(err)
		}
		recs[0].LastWindow = anchor
		recs[0].LastSampleAt = anchor + 15
		recs[0].LastWindowOpen = true
		if err := ledger.Save(context.Background(), recs[0]); err != nil {
			t.Fatal(err)
		}
		rec, err := ledger.Get(context.Background(), "sb")
		if err != nil {
			t.Fatal(err)
		}
		if rec.AckedWindow < anchor {
			t.Fatalf("the acknowledgement must survive the sampler's save of a stale copy, got %+v", rec)
		}
	})
	t.Run("sampler save first, then an ack of the next window", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		ledger := NewLedger(rdb)
		if err := ledger.Create(context.Background(), seeded("sb")); err != nil {
			t.Fatal(err)
		}
		recs, err := ledger.Records(context.Background())
		if err != nil || len(recs) != 1 {
			t.Fatalf("records: %v %v", recs, err)
		}
		recs[0].Closed = true
		if err := ledger.Save(context.Background(), recs[0]); err != nil {
			t.Fatal(err)
		}
		w := seededWindow("sb", anchor, 60, false)
		if err := ledger.SettleAck(context.Background(), w); err != nil {
			t.Fatal(err)
		}
		rec, err := ledger.Get(context.Background(), "sb")
		if err != nil {
			t.Fatal(err)
		}
		if !rec.Closed || rec.AckedWindow < w.Start {
			t.Fatalf("Closed and the acknowledgement must both survive, got %+v", rec)
		}
	})
}

type failingEvals struct {
	remain int
}

func (h *failingEvals) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *failingEvals) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "eval" && h.remain > 0 {
			hasAckKey := false
			for _, arg := range cmd.Args() {
				if s, ok := arg.(string); ok && strings.HasPrefix(s, "acct:ack:") {
					hasAckKey = true
				}
			}
			if hasAckKey {
				h.remain--
				return errors.New("the ack write failed")
			}
		}
		return next(ctx, cmd)
	}
}
func (h *failingEvals) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func TestAFailingAckWriteKeepsTheWindowQueued(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	hook := &failingEvals{remain: 1}
	f.ledger.rdb.AddHook(hook)
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 45, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 120
	if err := f.reporter.ReportOnce(context.Background()); err == nil {
		t.Fatal("a cycle that could not record an acknowledgement must say so")
	}
	ws, err := f.ledger.QueuedWindows(context.Background(), 0, anchor+60)
	if err != nil || len(ws) != 1 {
		t.Fatalf("a window whose acknowledgement failed to record must stay queued: %v %+v", err, ws)
	}
	f.clock.t = anchor + 180
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	ws, err = f.ledger.QueuedWindows(context.Background(), 0, anchor+180)
	if err != nil || len(ws) != 0 {
		t.Fatalf("the retried report must acknowledge and clear the window: %v %+v", err, ws)
	}
}
