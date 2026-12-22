package acctusage

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
)

type advancingGetter struct {
	clock   *fakeClock
	advance int64
	release chan struct{}
}

func (g advancingGetter) GetSandbox(context.Context, string) (*daytona.Sandbox, error) {
	g.clock.t += g.advance
	<-g.release
	return nil, daytona.ErrNotFound
}

func TestRetireNamesTheMinuteItsLookupAnsweredIn(t *testing.T) {
	f := newFixture(t)
	release := make(chan struct{})
	f.sampler = samplerWithAlerter(t, f, &detailAlerter{}, advancingGetter{clock: f.clock, advance: 66, release: release})
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor, anchor + 15, anchor + 30, anchor + 45}, oneState("started", 4))

	f.clock.t = anchor + 58
	done := make(chan retirement, 1)
	go func() {
		res, err := f.sampler.RetireOrder(context.Background(), "o-sb", "stuck", false)
		done <- retirement{res, err}
	}()
	time.Sleep(20 * time.Millisecond)

	if _, err := f.ledger.Get(context.Background(), "sb"); err != nil {
		t.Fatal(err)
	}
	postLookup := anchor + 58 + 66
	f.clock.t = postLookup
	fb := newFakeBroker(t)
	key, _ := crypto.GenerateKey()
	reporter := NewReporter(ReporterDeps{
		Ledger: f.ledger, Lister: f.lister, SignKey: key,
		OwnAppID: "provider-app", BrokerAppID: "the-broker", BrokerURL: fb.srv.URL,
		MaxStaleSecs: 600, Mock: true, Log: zap.NewNop(),
		Now: func() time.Time { return time.Unix(f.clock.t, 0) },
	})
	f.clock.t = postLookup
	close(release)
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("the retire must finish: %v", res.err)
		}
		_ = res.res
	case <-time.After(3 * time.Second):
		t.Fatal("the retire never finished")
	}

	f.clock.t = postLookup + WindowSeconds
	if err := reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	closedAt := int64(-1)
	for _, call := range fb.calls() {
		var parsed reportBody
		if err := json.Unmarshal(call.body, &parsed); err != nil {
			t.Fatal(err)
		}
		for _, it := range parsed.Items {
			if it.Closed {
				closedAt = parsed.WindowStart
			}
		}
	}
	want := postLookup - postLookup%WindowSeconds
	if closedAt != want {
		t.Fatalf("the close must name the minute the lookup answered in (%d), got window %d", want, closedAt)
	}
}

type retirement struct {
	res *RetireResult
	err error
}
