package acctusage

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
)

func samplerWithAlerter(t *testing.T, f *fixture, alerter alert.Alerter, lookup SandboxGetter) *Sampler {
	t.Helper()
	s := NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	s.Lookup = lookup
	return s
}

func TestRetireClosesAMissingUnconfirmedRecord(t *testing.T) {
	f := newFixture(t)
	alerter := &detailAlerter{}
	f.sampler = samplerWithAlerter(t, f, alerter, clockedGetter{clock: f.clock, until: anchor + 650})
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})
	runTicks(t, f, []int64{anchor + 15, anchor + 615}, [][]daytona.Sandbox{{}, {}})
	f.clock.t = anchor + 700

	res, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "stuck since tuesday"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Record == nil || !res.Record.Closed {
		t.Fatalf("retire must close the record, got %+v", res)
	}
	at := anchor + 700
	win := at - at%WindowSeconds
	w := mustWindow(t, f, win)
	if !w.Closed || w.RunSecs != 0 {
		t.Fatalf("retire must write one closed item with no run seconds in the current window, got %+v", w)
	}
	if order, ok, _ := f.ledger.OrderState(context.Background(), "o-sb"); !ok || order.State != "closed" {
		t.Fatalf("retire must close the order key, got %+v %v", order, ok)
	}
	if f.ledger.HasDeleteIntent(context.Background(), "sb") {
		t.Fatal("retire must clear the delete intent")
	}
	ev := alerter.first(alert.Kind("acctusage_order_retired"))
	if ev == nil || ev.fields["order"] != "o-sb" || ev.fields["reason"] != "stuck since tuesday" {
		t.Fatalf("retire must alert with the order and the reason, got %+v", ev)
	}

	fb := newFakeBroker(t)
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	reporter := NewReporter(ReporterDeps{
		Ledger: f.ledger, Lister: f.lister, SignKey: key,
		OwnAppID: "provider-app", BrokerAppID: "the-broker", BrokerURL: fb.srv.URL,
		MaxStaleSecs: 600, Mock: true, Log: zap.NewNop(),
		Now: func() time.Time { return time.Unix(f.clock.t, 0) },
	})
	f.clock.t = anchor + 720
	if err := reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatalf("the terminating tick: %v", err)
	}
	if _, err := f.ledger.Get(context.Background(), "sb"); err == nil {
		t.Fatal("the record must be retired once the broker acknowledges the closed window")
	}
}

func TestRetireRefusesAnUnknownOrder(t *testing.T) {
	f := newFixture(t)
	f.sampler = samplerWithAlerter(t, f, &detailAlerter{}, brokenGetter)
	if _, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-nobody", Reason: "gone"}); !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("retire of an unknown order must be refused, got %v", err)
	}
}

func TestRetireRefusesAnAlreadyClosedOrder(t *testing.T) {
	f := newFixture(t)
	f.sampler = samplerWithAlerter(t, f, &detailAlerter{}, goneGetter)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor, anchor + 15}, [][]daytona.Sandbox{{}, {}})
	f.clock.t = anchor + 30
	if _, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "again"}); !errors.Is(err, ErrOrderClosed) {
		t.Fatalf("retire of an already closed order must be refused, got %v", err)
	}
}

func TestOrdersListsLedgerRecordsForTheOperator(t *testing.T) {
	f := newFixture(t)
	alerter := &detailAlerter{}
	f.sampler = samplerWithAlerter(t, f, alerter, brokenGetter)
	for _, id := range []string{"sb-a", "sb-m"} {
		if err := f.ledger.Create(context.Background(), seeded(id)); err != nil {
			t.Fatal(err)
		}
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb-a", "started"), acct("sb-m", "started")}})
	f.lister.calls = 0
	runTicks(t, f, []int64{anchor + 15, anchor + 30}, [][]daytona.Sandbox{{acct("sb-a", "started")}, {acct("sb-a", "started")}})

	views, truncated, err := f.sampler.Orders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if truncated {
		t.Fatal("two orders must not report truncated")
	}
	bySandbox := map[string]OrderView{}
	for _, v := range views {
		bySandbox[v.SandboxID] = v
	}
	open := bySandbox["sb-a"]
	if open.OrderID != "o-sb-a" || open.AccountID != "acc-1" || open.State != "created" || open.Closed || open.MissingSince != 0 {
		t.Fatalf("a listed sandbox must show as an open created order, got %+v", open)
	}
	if open.LastSampleAt != anchor+30 {
		t.Fatalf("the last sample time must be the sampling tick, got %d", open.LastSampleAt)
	}
	stuck := bySandbox["sb-m"]
	if stuck.State != "created" || stuck.Closed || stuck.MissingSince != anchor+15 {
		t.Fatalf("a missing sandbox must show its missing-since, got %+v", stuck)
	}
}

func TestOrdersCapsAtFiveHundredRecords(t *testing.T) {
	f := newFixture(t)
	alerter := &detailAlerter{}
	f.sampler = samplerWithAlerter(t, f, alerter, brokenGetter)
	for i := 0; i < 501; i++ {
		if err := f.ledger.Create(context.Background(), seeded(fmt.Sprintf("sb-%03d", i))); err != nil {
			t.Fatal(err)
		}
	}
	views, truncated, err := f.sampler.Orders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !truncated {
		t.Fatal("five hundred and one orders must report truncated")
	}
	if len(views) != 500 {
		t.Fatalf("the order list must cap at five hundred records, got %d", len(views))
	}
}

type clockedGetter struct {
	clock *fakeClock
	until int64
}

func (g clockedGetter) GetSandbox(context.Context, string) (*daytona.Sandbox, error) {
	if g.clock.t < g.until {
		return nil, fmt.Errorf("daytona GetSandbox sb: dial tcp: connection refused")
	}
	return nil, fmt.Errorf("daytona GetSandbox sb: %w", daytona.ErrNotFound)
}
