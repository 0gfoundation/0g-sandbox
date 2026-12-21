package acctusage

import (
	"context"
	"fmt"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

type switchableGetter struct {
	inner SandboxGetter
}

func (g *switchableGetter) GetSandbox(ctx context.Context, id string) (*daytona.Sandbox, error) {
	return g.inner.GetSandbox(ctx, id)
}

func (g *switchableGetter) set(inner SandboxGetter) {
	g.inner = inner
}

type blockingGetter struct{}

func (g *blockingGetter) GetSandbox(ctx context.Context, _ string) (*daytona.Sandbox, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

type countingGetter struct {
	inner SandboxGetter
	calls []string
}

func (g *countingGetter) GetSandbox(ctx context.Context, id string) (*daytona.Sandbox, error) {
	g.calls = append(g.calls, id)
	return g.inner.GetSandbox(ctx, id)
}

func createN(t *testing.T, f *fixture, ids []string) {
	t.Helper()
	for _, id := range ids {
		if err := f.ledger.Create(context.Background(), seeded(id)); err != nil {
			t.Fatal(err)
		}
	}
}

func recordsOpen(t *testing.T, f *fixture, ids []string) {
	t.Helper()
	for _, id := range ids {
		rec, err := f.ledger.Get(context.Background(), id)
		if err != nil || rec.Closed {
			t.Fatalf("%s must stay open while it is missing and unconfirmed: %+v %v", id, rec, err)
		}
	}
}

func sampledRanSecs(t *testing.T, f *fixture, id string, start int64) int {
	t.Helper()
	w, err := f.ledger.Window(context.Background(), id, start)
	if err != nil {
		t.Fatalf("window %d of %s must be sampled: %v", start, id, err)
	}
	return w.RunSecs
}

func TestMissingSandboxStaysSampledAndAlertsUntilConfirmed(t *testing.T) {
	f := newFixture(t)
	getter := &switchableGetter{inner: brokenGetter}
	alerter := &recordingAlerter{}
	f.sampler = samplerWithLookup(t, f, alerter, getter)
	ids := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("sb-%02d", i)
		ids = append(ids, id)
	}
	createN(t, f, ids)
	sixIDs := ids[4:]

	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{activeList(10)})
	runTicks(t, f, []int64{anchor + 15, anchor + 30, anchor + 45}, [][]daytona.Sandbox{activeList(4)})
	recordsOpen(t, f, ids)
	if n := alerter.countKind("acctusage_missing_unconfirmed"); n != 0 {
		t.Fatalf("no alert may fire before ten minutes missing, got %d", n)
	}

	runTicks(t, f, []int64{anchor + 615}, [][]daytona.Sandbox{activeList(4)})
	runTicks(t, f, []int64{anchor + 630}, [][]daytona.Sandbox{activeList(4)})
	if n := alerter.countKind("acctusage_missing_unconfirmed"); n != len(sixIDs) {
		t.Fatalf("each missing sandbox must alert exactly once at ten minutes, want %d got %d (%v)",
			len(sixIDs), n, alerter.snapshot())
	}
	for _, id := range ids[:4] {
		if secs := sampledRanSecs(t, f, id, anchor); secs != WindowSeconds {
			t.Fatalf("%s must be sampled every tick, got %d run secs", id, secs)
		}
	}
	recordsOpen(t, f, ids)

	getter.set(goneGetter)
	runTicks(t, f, []int64{anchor + 645}, [][]daytona.Sandbox{activeList(4)})
	for _, id := range sixIDs {
		rec, err := f.ledger.Get(context.Background(), id)
		if err != nil || !rec.Closed {
			t.Fatalf("%s must close once its lookup answers 404: %+v %v", id, rec, err)
		}
	}
	if n := alerter.countKind("acctusage_missing_unconfirmed"); n != len(sixIDs) {
		t.Fatalf("closing a sandbox must not raise another alert, got %d", n)
	}
}

func TestTimingOutLookupsKeepSamplingGoingAndNeverClose(t *testing.T) {
	f := newFixture(t)
	alerter := &recordingAlerter{}
	f.sampler = samplerWithLookup(t, f, alerter, &blockingGetter{})
	ids := make([]string, 0, 7)
	for i := 0; i < 7; i++ {
		ids = append(ids, fmt.Sprintf("sb-%02d", i))
	}
	createN(t, f, ids)

	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{activeList(7)})
	for i := 1; i <= 5; i++ {
		runTicks(t, f, []int64{anchor + int64(i)*15}, [][]daytona.Sandbox{activeList(4)})
	}
	for _, id := range ids[:4] {
		if secs := sampledRanSecs(t, f, id, anchor); secs != WindowSeconds {
			t.Fatalf("%s must keep being sampled across every timeout, got %d run secs", id, secs)
		}
	}
	recordsOpen(t, f, ids)
}

func TestDeleteIntentMissingFromListClosesWithoutLookup(t *testing.T) {
	f := newFixture(t)
	getter := &countingGetter{inner: goneGetter}
	alerter := &recordingAlerter{}
	f.sampler = samplerWithLookup(t, f, alerter, getter)
	createN(t, f, []string{"sb-00", "sb-01"})
	if err := f.ledger.MarkDeleteIntent(context.Background(), "sb-01"); err != nil {
		t.Fatal(err)
	}

	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb-00", "started")}})
	rec, err := f.ledger.Get(context.Background(), "sb-01")
	if err != nil || !rec.Closed {
		t.Fatalf("a missing record with a delete intent must close without a lookup: %+v %v", rec, err)
	}
	for _, id := range getter.calls {
		if id == "sb-01" {
			t.Fatalf("no lookup may run for a record that carries a delete intent, got %v", getter.calls)
		}
	}
	if n := alerter.countKind("acctusage_missing_unconfirmed"); n != 0 {
		t.Fatalf("a delete the provider forwarded is a confirmed close, not an alert, got %d", n)
	}
}

func activeList(n int) []daytona.Sandbox {
	out := make([]daytona.Sandbox, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, acct(fmt.Sprintf("sb-%02d", i), "started"))
	}
	return out
}
