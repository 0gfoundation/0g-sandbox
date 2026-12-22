package acctusage

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

func stopForAll(sbs ...string) string {
	answer := `{"sandboxes":{`
	for i, sb := range sbs {
		if i > 0 {
			answer += ","
		}
		answer += `"` + sb + `":{"verdict":"stop","reason":"no_money"}`
	}
	return answer + `}}`
}

func TestStopVerdictQueuesOnlySandboxesNotAtRest(t *testing.T) {
	fb := newFakeBroker(t)
	fb.mu.Lock()
	fb.response = stopForAll("sb-started", "sb-starting", "sb-stopped", "sb-archived")
	fb.mu.Unlock()
	f := newReporterFixture(t, fb.srv.URL)
	f.lister.frames = [][]daytona.Sandbox{{
		acct("sb-started", "started"),
		acct("sb-starting", "starting"),
		acct("sb-stopped", "Stopped"),
		acct("sb-archived", "archived"),
	}}
	for _, sb := range []string{"sb-started", "sb-starting", "sb-stopped", "sb-archived"} {
		if err := f.ledger.AddWindow(context.Background(), seededWindow(sb, anchor, 60, false)); err != nil {
			t.Fatal(err)
		}
	}
	f.clock.t = anchor + 120

	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	stops := f.stops.snapshot()
	if len(stops) != 2 {
		t.Fatalf("only the started and starting sandboxes may be queued for a stop, got %v", stops)
	}
	sort.Strings(stops)
	if stops[0] != "sb-started|no_money" || stops[1] != "sb-starting|no_money" {
		t.Fatalf("wrong stops queued, got %v", stops)
	}
}

func TestStopVerdictUnknownStateCountsAsRunning(t *testing.T) {
	fb := newFakeBroker(t)
	fb.mu.Lock()
	fb.response = stopForAll("sb-mystery")
	fb.mu.Unlock()
	f := newReporterFixture(t, fb.srv.URL)
	f.lister.frames = [][]daytona.Sandbox{{acct("sb-mystery", "pending-provision")}}
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-mystery", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 120

	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	stops := f.stops.snapshot()
	if len(stops) != 1 || stops[0] != "sb-mystery|no_money" {
		t.Fatalf("a state nobody knows counts as running, got %v", stops)
	}
}

func newSettlerReporterFixture(t *testing.T, brokerURL string, frames [][]daytona.Sandbox) (*Reporter, *Ledger, *fakeClock, *scriptedLister, *redis.Client, chan settler.StopSignal) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	key, _ := crypto.GenerateKey()
	lister := &scriptedLister{frames: frames}
	clock := &fakeClock{t: anchor}
	stopCh := make(chan settler.StopSignal, 32)
	ledger := NewLedger(rdb)
	reporter := NewReporter(ReporterDeps{
		Ledger: ledger, Lister: lister, SignKey: key,
		OwnAppID: "provider-app", BrokerAppID: "the-broker", BrokerURL: brokerURL,
		MaxStaleSecs: 600, Mock: true,
		QueueStop: func(stopCtx context.Context, sandboxID, reason string) error {
			return settler.QueueAccountStop(stopCtx, rdb, stopCh, sandboxID, reason, zap.NewNop())
		},
		Now: func() time.Time { return time.Unix(clock.t, 0) }, Log: zap.NewNop(),
	})
	return reporter, ledger, clock, lister, rdb, stopCh
}

func TestStopVerdictForStoppedSandboxQueuesNothingForTenMinutes(t *testing.T) {
	fb := newFakeBroker(t)
	fb.mu.Lock()
	fb.response = stopForAll("sb-still")
	fb.mu.Unlock()
	reporter, ledger, clock, _, rdb, stopCh := newSettlerReporterFixture(t, fb.srv.URL,
		[][]daytona.Sandbox{{acct("sb-still", "stopped")}})

	for i := 0; i < 10; i++ {
		if err := ledger.AddWindow(context.Background(), seededWindow("sb-still", anchor+int64(i)*60, 60, false)); err != nil {
			t.Fatal(err)
		}
		clock.t = anchor + int64(i)*60 + 120
		if err := reporter.ReportOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if calls := fb.calls(); len(calls) != i+1 {
			t.Fatalf("minute %d must still report, got %d calls", i, len(calls))
		}
	}
	if n := rdb.Exists(context.Background(), "stop:sandbox:sb-still").Val(); n != 0 {
		t.Errorf("ten stop verdicts for a stopped sandbox must queue no stop marker, marker present")
	}
	if len(stopCh) != 0 {
		t.Errorf("ten stop verdicts for a stopped sandbox must raise no stop signal, got %d", len(stopCh))
	}
}

func TestStopVerdictStopsAgainAfterARestart(t *testing.T) {
	fb := newFakeBroker(t)
	fb.mu.Lock()
	fb.response = stopForAll("sb-back")
	fb.mu.Unlock()
	f := newReporterFixture(t, fb.srv.URL)
	f.lister.frames = [][]daytona.Sandbox{
		{acct("sb-back", "stopped")},
		{acct("sb-back", "started")},
	}

	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-back", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 120
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if stops := f.stops.snapshot(); len(stops) != 0 {
		t.Fatalf("a stopped sandbox must not be queued again, got %v", stops)
	}

	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-back", anchor+60, 60, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 180
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	stops := f.stops.snapshot()
	if len(stops) != 1 || stops[0] != "sb-back|no_money" {
		t.Fatalf("a started-again sandbox answered stop must be stopped again, got %v", stops)
	}
}
