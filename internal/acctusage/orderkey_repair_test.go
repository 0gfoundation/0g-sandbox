package acctusage

import (
	"context"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestSamplerRepairsAMissingOrInFlightOrderKey(t *testing.T) {
	t.Run("missing key", func(t *testing.T) {
		f := newFixture(t)
		if err := f.ledger.Create(context.Background(), seeded("sb-rep")); err != nil {
			t.Fatal(err)
		}
		f.lister.frames = [][]daytona.Sandbox{{acct("sb-rep", "started")}}
		f.clock.t = anchor
		if err := f.sampler.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		order, ok := f.ledger.GetOrderState(context.Background(), "o-sb-rep")
		if !ok || order.State != "created" || order.SandboxID != "sb-rep" {
			t.Fatalf("a listed account sandbox whose order key is missing must get it repaired to created, got %+v %v", order, ok)
		}
	})
	t.Run("in-flight key", func(t *testing.T) {
		f := newFixture(t)
		if err := f.ledger.Create(context.Background(), seeded("ift")); err != nil {
			t.Fatal(err)
		}
		if err := f.ledger.rdb.Set(context.Background(), orderKeyPrefix+"o-ift",
			`{"order_id":"o-ift","sandbox_id":"ift","state":"inflight"}`, 0).Err(); err != nil {
			t.Fatal(err)
		}
		f.lister.frames = [][]daytona.Sandbox{{acct("ift", "started")}}
		f.clock.t = anchor
		if err := f.sampler.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		order, ok := f.ledger.GetOrderState(context.Background(), "o-ift")
		if !ok || order.State != "created" || order.SandboxID != "ift" {
			t.Fatalf("a listed account sandbox whose order key is stuck in flight must get it repaired to created, got %+v %v", order, ok)
		}
	})
}
