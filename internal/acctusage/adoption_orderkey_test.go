package acctusage

import (
	"context"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestSamplerAdoptionSetsTheOrderKeyToCreated(t *testing.T) {
	f := newFixture(t)
	sb := labelledAdoptable("sb-ad", map[string]string{
		"daytona-owner": "acct:acc-9", "0g-billing": "account",
		"0g-order": "o-ad", "0g-principal": "p1", "0g-key": "0xk", "0g-rate": "1000:2000:3000",
	}, false)
	f.lister.frames = [][]daytona.Sandbox{{sb}}
	f.clock.t = anchor

	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec, ok := f.ledger.GetOrderState(context.Background(), "o-ad")
	if !ok || rec.State != "created" || rec.SandboxID != "sb-ad" {
		t.Fatalf("adoption must set the order key to created for the adopted sandbox, got %+v %v", rec, ok)
	}
}
