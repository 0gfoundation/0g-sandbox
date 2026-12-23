package acctusage

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"time"
)

type blockingBroker struct {
	srv     *httptest.Server
	mu      sync.Mutex
	bodies  [][]byte
	got     chan struct{}
	release chan int
}

func newBlockingBroker(t *testing.T) *blockingBroker {
	t.Helper()
	bb := &blockingBroker{got: make(chan struct{}, 8), release: make(chan int, 8)}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/usage", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bb.mu.Lock()
		bb.bodies = append(bb.bodies, body)
		bb.mu.Unlock()
		bb.got <- struct{}{}
		status, open := <-bb.release
		if !open {
			return
		}
		w.WriteHeader(status)
		io.WriteString(w, `{"sandboxes":{}}`)
	})
	bb.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		close(bb.release)
		bb.srv.Close()
	})
	return bb
}

func (bb *blockingBroker) calls() [][]byte {
	bb.mu.Lock()
	defer bb.mu.Unlock()
	return append([][]byte(nil), bb.bodies...)
}

func itemsOf(t *testing.T, body []byte) []ReportItem {
	t.Helper()
	var parsed reportBody
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	return parsed.Items
}

type cycleFixture struct {
	mr       *miniredis.Miniredis
	ledger   *Ledger
	lister   *scriptedLister
	clock    *fakeClock
	reporter *Reporter
	sampler  *Sampler
}

func newCycleFixture(t *testing.T, brokerURL string) *cycleFixture {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	lister := &scriptedLister{}
	clock := &fakeClock{t: anchor}
	ledger := NewLedger(rdb)
	key, _ := crypto.GenerateKey()
	reporter := NewReporter(ReporterDeps{
		Ledger: ledger, Lister: lister, SignKey: key,
		OwnAppID: "provider-app", BrokerAppID: "the-broker", BrokerURL: brokerURL,
		MaxStaleSecs: 600, Mock: true,
		Now: func() time.Time { return time.Unix(clock.t, 0) }, Log: zap.NewNop(),
	})
	sampler := NewSampler(ledger, lister, clock, zap.NewNop(), nil)
	sampler.Lookup = goneGetter
	return &cycleFixture{mr: mr, ledger: ledger, lister: lister, clock: clock, reporter: reporter, sampler: sampler}
}

func TestATickThatClosesWhileTheWindowIsInFlightKeepsTheWindowFinal(t *testing.T) {
	bb := newBlockingBroker(t)
	cf := newCycleFixture(t, bb.srv.URL)
	if err := cf.ledger.Create(context.Background(), seeded("sb-1")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, &fixture{ledger: cf.ledger, lister: cf.lister, clock: cf.clock, sampler: cf.sampler}, []int64{anchor}, [][]daytona.Sandbox{{acct("sb-1", "started")}})
	if w, err := cf.ledger.Window(context.Background(), "sb-1", anchor); err != nil || w.RunSecs != TickIntervalSeconds {
		t.Fatalf("the sandbox must be sampled in the window under way, got %+v %v", w, err)
	}
	cf.clock.t = anchor + 120
	done := make(chan error, 1)
	go func() { done <- cf.reporter.report(context.Background()) }()

	select {
	case <-bb.got:
	case <-time.After(3 * time.Second):
		t.Fatal("the report for the window was never sent")
	}
	if items := itemsOf(t, bb.calls()[0]); len(items) != 1 || items[0].RunSecs != TickIntervalSeconds || items[0].Closed {
		t.Fatalf("the window must arrive as sampled with its 30 seconds, got %+v", items)
	}

	if err := cf.ledger.MarkDeleteIntent(context.Background(), "sb-1"); err != nil {
		t.Fatal(err)
	}
	cf.lister.frames = [][]daytona.Sandbox{{}}
	if err := cf.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Fatalf("the report must still wait for its answer while the tick closes the bill, it ended with %v", err)
	default:
	}
	for i := 0; i < 8; i++ {
		bb.release <- http.StatusOK
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	cf.clock.t = anchor + 240
	if err := cf.reporter.report(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := bb.calls()
	var closedItems []ReportItem
	var closedWindow int64
	for _, body := range calls {
		var parsed reportBody
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatal(err)
		}
		for _, it := range parsed.Items {
			if it.Closed {
				closedItems = append(closedItems, it)
				closedWindow = parsed.WindowStart
			}
		}
	}
	if len(closedItems) != 1 {
		t.Fatalf("the next report must carry one closed item, got %+v in %d calls", closedItems, len(calls))
	}
	if closedItems[0].RunSecs != 0 || closedItems[0].Present || closedWindow <= anchor {
		t.Fatalf("the closed item must be the next minute with nothing to bill, got %+v window %d", closedItems[0], closedWindow)
	}
	if err := cf.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if recs, _ := cf.ledger.Records(context.Background()); len(recs) != 0 {
		t.Fatalf("the record must be gone once its closed window is acknowledged, got %d", len(recs))
	}
}

func TestALostAnswerResendsTheSameNumbers(t *testing.T) {
	bb := newBlockingBroker(t)
	bb.release <- http.StatusInternalServerError
	for i := 0; i < 4; i++ {
		bb.release <- http.StatusOK
	}
	cf := newCycleFixture(t, bb.srv.URL)
	if err := cf.ledger.Create(context.Background(), seeded("sb-1")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, &fixture{ledger: cf.ledger, lister: cf.lister, clock: cf.clock, sampler: cf.sampler}, []int64{anchor}, [][]daytona.Sandbox{{acct("sb-1", "started")}})
	if w, err := cf.ledger.Window(context.Background(), "sb-1", anchor); err != nil || w.RunSecs != TickIntervalSeconds {
		t.Fatalf("the sandbox must be sampled in the window under way, got %+v %v", w, err)
	}
	cf.clock.t = anchor + 120
	if err := cf.reporter.report(context.Background()); err == nil {
		t.Fatal("the lost answer must fail the cycle")
	}
	if err := cf.ledger.MarkDeleteIntent(context.Background(), "sb-1"); err != nil {
		t.Fatal(err)
	}
	cf.lister.frames = [][]daytona.Sandbox{{}}
	if err := cf.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}

	cf.clock.t = anchor + 240
	if err := cf.reporter.report(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := bb.calls()
	if len(calls) < 2 {
		t.Fatalf("the window must be sent again, got %d calls", len(calls))
	}
	if string(calls[0]) != string(calls[1]) {
		t.Fatalf("a window sent again must carry the same numbers:\nfirst  %s\nsecond %s", calls[0], calls[1])
	}
}

func TestAFailingWindowReadLosesNoSeconds(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	f := &fixture{ledger: NewLedger(rdb), lister: &scriptedLister{}, clock: &fakeClock{t: anchor}}
	f.sampler = samplerWithAlerter(t, f, &detailAlerter{}, goneGetter)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	rf := &resumeFixture{fixture: f, mr: mr}
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb", anchor, 30, false)); err != nil {
		t.Fatal(err)
	}
	arm := armFailOnce(rf, "get", windowKeyPrefix)
	arm()
	f.lister.frames = [][]daytona.Sandbox{{acct("sb", "started")}}
	f.clock.t = anchor + 15
	if err := f.sampler.Tick(context.Background()); err == nil {
		t.Fatal("a window read that fails must fail the tick")
	}
	got, err := f.ledger.Window(context.Background(), "sb", anchor)
	if err != nil {
		t.Fatal(err)
	}
	if got.RunSecs != 30 {
		t.Fatalf("the counted seconds must survive the failing read, got %d", got.RunSecs)
	}
}
