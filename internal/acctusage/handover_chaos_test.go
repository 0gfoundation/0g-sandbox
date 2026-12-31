package acctusage

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

type sectionFiveBroker struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen map[string]map[string]ReportItem
	bad  int
}

func keyForCycle() *ecdsa.PrivateKey {
	key, _ := crypto.GenerateKey()
	return key
}

func newSectionFiveBroker(t *testing.T) *sectionFiveBroker {
	t.Helper()
	b := &sectionFiveBroker{seen: map[string]map[string]ReportItem{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/usage", func(w http.ResponseWriter, r *http.Request) {
		var body reportBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, it := range body.Items {
			key := fmt.Sprintf("%s|%d", it.SandboxID, body.WindowStart)
			prior, ok := b.seen[key]
			if !ok {
				prior = map[string]ReportItem{}
				b.seen[key] = prior
			}
			if pit, ok := prior[it.SandboxID]; ok &&
				(pit.RunSecs != it.RunSecs || pit.Present != it.Present || pit.Closed != it.Closed) {
				b.bad++
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			prior[it.SandboxID] = it
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"sandboxes":{}}`))
	})
	b.srv = httptest.NewServer(mux)
	t.Cleanup(b.srv.Close)
	return b
}

func (b *sectionFiveBroker) acceptedClosed() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, bySandbox := range b.seen {
		for _, it := range bySandbox {
			if it.Closed {
				n++
			}
		}
	}
	return n
}

func TestCrashesAfterEachWriteOfACloseLeaveOneClosedItemForASectionFiveBroker(t *testing.T) {
	for _, step := range resumeSteps {
		t.Run(step.name, func(t *testing.T) {
			broker := newSectionFiveBroker(t)
			mr := miniredis.RunT(t)
			rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
			f := &fixture{ledger: NewLedger(rdb), lister: &scriptedLister{}, clock: &fakeClock{t: anchor}}
			f.sampler = samplerWithAlerter(t, f, &detailAlerter{}, goneGetter)
			if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
				t.Fatal(err)
			}
			runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})
			reporter := NewReporter(ReporterDeps{
				Ledger: f.ledger, Lister: f.lister, SignKey: keyForCycle(),
				OwnAppID: "provider-app", BrokerAppID: "the-broker", BrokerURL: broker.srv.URL,
				MaxStaleSecs: 600, Mock: true,
				Now: func() time.Time { return time.Unix(f.clock.t, 0) }, Log: zap.NewNop(),
			})
			rf := &resumeFixture{fixture: f, mr: mr}
			if step.intentSeed {
				if err := f.ledger.MarkDeleteIntent(context.Background(), "sb"); err != nil {
					t.Fatal(err)
				}
			}
			arm := armFailOnce(rf, step.cmd, step.key)
			arm()
			f.clock.t = anchor + 700
			if _, err := f.sampler.RetireOrder(context.Background(), RetireRequest{OrderID: "o-sb", Reason: "crash"}); err == nil {
				t.Fatalf("a close failing at %s must fail", step.name)
			}
			f.lister.frames = [][]daytona.Sandbox{{}}
			for i := 0; i < 3; i++ {
				f.clock.t += WindowSeconds
				if err := f.sampler.Tick(context.Background()); err != nil {
					t.Fatalf("the completing tick: %v", err)
				}
				if err := reporter.ReportOnce(context.Background()); err != nil {
					t.Fatalf("the report cycle after the crash: %v", err)
				}
			}
			if broker.bad != 0 {
				t.Fatalf("the broker that applies section 5 must never see one window with two numbers, got %d conflicts", broker.bad)
			}
			if got := broker.acceptedClosed(); got != 1 {
				t.Fatalf("exactly one closed item must be accepted across the crash, got %d", got)
			}
			for i := 0; i < 3; i++ {
				f.clock.t += WindowSeconds
				if err := f.sampler.Tick(context.Background()); err != nil {
					t.Fatalf("the retiring tick: %v", err)
				}
			}
			if recs, _ := f.ledger.Records(context.Background()); len(recs) != 0 {
				t.Fatalf("the record must be gone once the close is acknowledged, got %d", len(recs))
			}
		})
	}
}

func TestAThousandRandomLivesLeaveNoRecordInTheLedger(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	for life := 0; life < 1000; life++ {
		broker := newSectionFiveBroker(t)
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		lister := &scriptedLister{}
		clock := &fakeClock{t: anchor}
		ledger := NewLedger(rdb)
		sampler := NewSampler(ledger, lister, clock, zap.NewNop(), nil)
		sampler.Lookup = goneGetter
		reporter := NewReporter(ReporterDeps{
			Ledger: ledger, Lister: lister, SignKey: keyForCycle(),
			OwnAppID: "provider-app", BrokerAppID: "the-broker", BrokerURL: broker.srv.URL,
			MaxStaleSecs: 600, Mock: true,
			Now: func() time.Time { return time.Unix(clock.t, 0) }, Log: zap.NewNop(),
		})
		if err := ledger.Create(context.Background(), seeded("sb")); err != nil {
			t.Fatal(err)
		}
		clock.t = anchor
		started := true
		for step := 0; step < 12; step++ {
			frames := [][]daytona.Sandbox{}
			switch rng.Intn(10) {
			case 0:
				started = false
			case 1:
				started = true
			}
			if started {
				frames = append(frames, []daytona.Sandbox{acct("sb", "started")})
			}
			lister.frames = frames
			if err := sampler.Tick(context.Background()); err != nil {
				t.Fatalf("life %d tick: %v", life, err)
			}
			clock.t += WindowSeconds
			if rng.Intn(4) == 0 {
				if err := reporter.ReportOnce(context.Background()); err != nil {
					t.Fatalf("life %d report: %v", life, err)
				}
			}
			if rng.Intn(6) == 0 {
				if err := ledger.MarkDeleteIntent(context.Background(), "sb"); err != nil {
					t.Fatal(err)
				}
				started = false
			}
		}
		if err := ledger.MarkDeleteIntent(context.Background(), "sb"); err != nil {
			t.Fatal(err)
		}
		lister.frames = [][]daytona.Sandbox{{}}
		for step := 0; step < 12; step++ {
			clock.t += WindowSeconds
			if err := sampler.Tick(context.Background()); err != nil {
				t.Fatalf("life %d closing tick: %v", life, err)
			}
			if err := reporter.ReportOnce(context.Background()); err != nil {
				t.Fatalf("life %d closing report: %v", life, err)
			}
		}
		if broker.bad != 0 {
			t.Fatalf("life %d: the broker saw one window with two numbers %d times", life, broker.bad)
		}
		if recs, _ := ledger.Records(context.Background()); len(recs) != 0 {
			t.Fatalf("life %d: the record must be gone once its close is acknowledged", life)
		}
		broker.srv.Close()
	}
}
