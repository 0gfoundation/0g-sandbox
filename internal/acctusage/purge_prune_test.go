package acctusage

import (
	"context"
	"testing"
)

func TestPurgePrunesAckKeyAndInMemoryState(t *testing.T) {
	f := newFixture(t)
	rec := seeded("sb-old")
	if err := f.ledger.Create(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	w := Window{
		SandboxID: "sb-old", OrderID: "o-sb-old", AccountID: "acc-1",
		CPU: rec.CPU, MemGB: rec.MemGB, DiskGB: rec.DiskGB,
		Start: anchor - 25000, Closed: true,
	}
	if err := f.ledger.AddWindow(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.MarkWindowAcked(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	f.sampler.missingAlertAt["sb-old"] = anchor
	f.sampler.closedOrderStops["sb-old"] = anchor

	if err := f.sampler.purge(context.Background(), anchor-int64(WindowHold.Seconds())); err != nil {
		t.Fatal(err)
	}

	n, err := f.ledger.rdb.Exists(context.Background(), ackedKeyPrefix+"sb-old").Result()
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("purging a retired record must delete its acct:ack key")
	}
	if _, ok := f.sampler.missingAlertAt["sb-old"]; ok {
		t.Fatal("purging a retired record must drop its in-memory missing state")
	}
	if _, ok := f.sampler.closedOrderStops["sb-old"]; ok {
		t.Fatal("purging a retired record must drop its in-memory closed-order stop state")
	}
	if _, err := f.ledger.Get(context.Background(), "sb-old"); err == nil {
		t.Fatal("the retired record must be gone from the ledger")
	}
}
