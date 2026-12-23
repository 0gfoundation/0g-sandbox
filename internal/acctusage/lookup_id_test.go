package acctusage

import (
	"context"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"testing"
)

type otherIDGetter struct{ id string }

func (g otherIDGetter) GetSandbox(context.Context, string) (*daytona.Sandbox, error) {
	return &daytona.Sandbox{ID: g.id, State: "started"}, nil
}

func TestAMissingSandboxWhoseLookupAnswersAnotherIdIsGone(t *testing.T) {
	f := newFixture(t)
	f.sampler = samplerWithAlerter(t, f, &detailAlerter{}, otherIDGetter{id: "sb-someone-else"})
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})

	f.lister.frames = [][]daytona.Sandbox{{}}
	f.clock.t = anchor + 60
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec, err := f.ledger.Get(context.Background(), "sb")
	if err != nil || !rec.Closed {
		t.Fatalf("a lookup that answers another id means not found, so the record must close, got %+v %v", rec, err)
	}
}

func TestARetireWhoseLookupAnswersAnotherIdTreatsTheSandboxAsGone(t *testing.T) {
	f := newFixture(t)
	f.sampler = samplerWithAlerter(t, f, &detailAlerter{}, otherIDGetter{id: "sb-someone-else"})
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})

	if _, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "stuck"}); err != nil {
		t.Fatalf("a retire whose lookup answers another id must treat the sandbox as gone, got %v", err)
	}
	rec, err := f.ledger.Get(context.Background(), "sb")
	if err != nil || !rec.Closed {
		t.Fatalf("the record must close, got %+v %v", rec, err)
	}
}
