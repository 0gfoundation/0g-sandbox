package acctusage

import (
	"context"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestARetiredRecordLeavesNoMarksAndNoState(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.ledger.Create(ctx, seeded("sb-old")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb-old", "started")}})
	if err := f.ledger.MarkDeleteIntent(ctx, "sb-old"); err != nil {
		t.Fatal(err)
	}
	f.lister.frames = [][]daytona.Sandbox{{}}
	runTicks(t, f, []int64{anchor + 15}, [][]daytona.Sandbox{{}})
	f.sampler.missingAlertAt["sb-old"] = anchor
	f.sampler.closedOrderStops["sb-old"] = anchor
	ws, err := f.ledger.QueuedWindows(ctx, 0, anchor)
	if err != nil || len(ws) != 1 || !ws[0].Closed {
		t.Fatalf("the close must be queued: %+v %v", ws, err)
	}
	if _, _, err := f.ledger.HandOverWindow(ctx, "sb-old", anchor); err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.SettleAck(ctx, ws[0]); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor + closedOrderStopRetickSecs + 15}, [][]daytona.Sandbox{{}})
	if _, err := f.ledger.Get(ctx, "sb-old"); err == nil {
		t.Fatal("the retired record must be gone from the ledger")
	}
	for _, prefix := range []string{ackedKeyPrefix, handoverKeyPrefix, asideKeyPrefix, windowKeyPrefix} {
		keys, err := f.ledger.rdb.Keys(ctx, prefix+"*").Result()
		if err != nil || len(keys) != 0 {
			t.Fatalf("a retired record must leave no %s key, got %v %v", prefix, keys, err)
		}
	}
	if _, ok := f.sampler.missingAlertAt["sb-old"]; ok {
		t.Fatal("retiring a record must drop its in-memory missing state")
	}
	if _, ok := f.sampler.closedOrderStops["sb-old"]; ok {
		t.Fatal("an old stop of a closed order must leave the in-memory state")
	}
}

func TestMarksOfASandboxExpireByThemselves(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	w := seededWindow("sb-1", anchor, 45, false)
	if err := f.ledger.AddWindow(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.ledger.HandOverWindow(ctx, "sb-1", anchor); err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.SettleAside(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.SettleAck(ctx, w); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{ackedKeyPrefix, handoverKeyPrefix, asideKeyPrefix} {
		ttl, err := f.ledger.rdb.TTL(ctx, prefix+"sb-1").Result()
		if err != nil || ttl <= WindowHold {
			t.Fatalf("%s must expire, and not before the windows it covers are dropped: %v %v", prefix, ttl, err)
		}
	}
}
