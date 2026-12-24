package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/settler"
)

// orderedRuntime holds every order it gets until it is released.
type orderedRuntime struct {
	srv    *httptest.Server
	onLook func() // before a look at a sandbox is answered

	mu      sync.Mutex
	orders  []string
	holding map[string]chan struct{}
}

func newOrderedRuntime(t *testing.T) *orderedRuntime {
	r, over := &orderedRuntime{holding: map[string]chan struct{}{}}, make(chan struct{})
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		id := strings.Split(strings.Trim(req.URL.Path, "/"), "/")[2]
		if req.Method != http.MethodGet {
			release := make(chan struct{})
			r.mu.Lock()
			r.orders = append(r.orders, req.Method+" "+strings.TrimPrefix(req.URL.Path, "/api/sandbox/"))
			r.holding[id] = release
			r.mu.Unlock()
			select {
			case <-release:
			case <-over:
			}
		} else if r.onLook != nil {
			r.onLook()
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(daytona.Sandbox{ID: id, State: "started", CPU: 2, Memory: 4, Disk: 10, Labels: map[string]string{ //nolint:errcheck
			ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-" + id, rateLabel: "1000:2000:3000"}})
	}))
	t.Cleanup(r.srv.Close)
	t.Cleanup(func() { close(over) })
	return r
}

func (r *orderedRuntime) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.orders...)
}

func (r *orderedRuntime) release(t *testing.T, id string) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		r.mu.Lock()
		held := r.holding[id]
		delete(r.holding, id)
		r.mu.Unlock()
		if held != nil {
			close(held)
			return
		}
		if time.Now().After(end) {
			t.Fatalf("no order for %s; the runtime has got %v", id, r.got())
		}
	}
}

func (r *orderedRuntime) await(t *testing.T, orders int) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); len(r.got()) < orders; time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the runtime has got %v, not %d orders", r.got(), orders)
		}
	}
}

func (f *accountRouteFixture) send(t *testing.T, ctx context.Context, method, path string) <-chan int {
	t.Helper()
	p := basePayload()
	p["rate"] = accountTestRate
	payload, _ := json.Marshal(p)
	hdr, err := appauth.Sign(f.key, "broker", "provider-app", method, path, nil, payload, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, nil).WithContext(ctx)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	status := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		f.r.ServeHTTP(w, req)
		status <- w.Code
	}()
	return status
}

func answered(t *testing.T, status <-chan int) int {
	t.Helper()
	select {
	case code := <-status:
		return code
	case <-time.After(10 * time.Second):
		t.Fatal("no answer after 10 s")
		return 0
	}
}

func TestTheOrdersForOneSandboxTakeTurns(t *testing.T) {
	runtime := newOrderedRuntime(t)
	f := newAccountRouteFixtureRaw(t, runtime.srv, &[][]byte{})
	ctx := context.Background()
	first := f.send(t, ctx, http.MethodPost, "/api/sandbox/sb-a/start")
	runtime.await(t, 1)
	orders := map[string]string{"/api/sandbox/sb-a/stop": http.MethodPost, "/api/sandbox/sb-a/archive": http.MethodPost, "/api/sandbox/sb-a": http.MethodDelete, "/api/sandbox/sb-a/start": http.MethodPost}
	var rest []<-chan int
	for path, method := range orders {
		rest = append(rest, f.send(t, ctx, method, path))
	}
	other := f.send(t, ctx, http.MethodPost, "/api/sandbox/sb-b/stop")
	runtime.release(t, "sb-b")
	if code := answered(t, other); code != http.StatusOK {
		t.Fatalf("the stop of another sandbox: %d", code)
	}
	time.Sleep(50 * time.Millisecond)
	if got := runtime.got(); len(got) != 2 {
		t.Fatalf("the runtime has got %v while the start was under way", got)
	}
	for n := 2; n <= 5; n++ {
		runtime.release(t, "sb-a")
		runtime.await(t, n+1)
		if got := runtime.got(); len(got) != n+1 {
			t.Fatalf("after %d answers the runtime has got %v", n-1, got)
		}
	}
	runtime.release(t, "sb-a")
	for _, status := range append(rest, first) {
		if code := answered(t, status); code != http.StatusOK {
			t.Errorf("one of the orders was answered %d", code)
		}
	}
}

var turnOrders = []struct{ name, method, path string }{
	{"start", http.MethodPost, "/api/sandbox/sb-a/start"},
	{"stop", http.MethodPost, "/api/sandbox/sb-a/stop"},
	{"archive", http.MethodPost, "/api/sandbox/sb-a/archive"},
	{"delete", http.MethodDelete, "/api/sandbox/sb-a"},
}

// Whoever pressed last has the last word, also when the look at the sandbox takes
// longer for the first request than for the second.
func TestAnOrderIsNotOvertakenWhileItsSandboxIsLookedUp(t *testing.T) {
	for i, first := range turnOrders {
		second := turnOrders[(i+1)%2] // a start after a stop or an archive, a stop after a start or a delete
		t.Run(first.name+" then "+second.name, func(t *testing.T) {
			runtime := newOrderedRuntime(t)
			looking, answer := make(chan struct{}), make(chan struct{})
			answerIt := sync.OnceFunc(func() { close(answer) })
			t.Cleanup(answerIt)
			var looks atomic.Int32
			runtime.onLook = func() {
				if looks.Add(1) == 1 {
					close(looking)
					<-answer
				}
			}
			f := newAccountRouteFixtureRaw(t, runtime.srv, &[][]byte{})
			one := f.send(t, context.Background(), first.method, first.path)
			<-looking
			two := f.send(t, context.Background(), second.method, second.path)
			time.Sleep(50 * time.Millisecond)
			if got := runtime.got(); len(got) != 0 {
				t.Errorf("the runtime has got %v before the first request", got)
			}
			answerIt()
			runtime.release(t, "sb-a")
			runtime.release(t, "sb-a")
			for _, status := range []<-chan int{one, two} {
				if code := answered(t, status); code != http.StatusOK {
					t.Errorf("answered %d", code)
				}
			}
			want := []string{first.method + " " + strings.TrimPrefix(first.path, "/api/sandbox/"), second.method + " " + strings.TrimPrefix(second.path, "/api/sandbox/")}
			if got := runtime.got(); !slices.Equal(got, want) {
				t.Errorf("the runtime has got %v, want %v", got, want)
			}
		})
	}
}

func TestAnOrderWhoseCallerIsGoneIsNotCarriedOut(t *testing.T) {
	for _, c := range turnOrders {
		t.Run(c.name, func(t *testing.T) {
			runtime := newOrderedRuntime(t)
			f := newAccountRouteFixtureRaw(t, runtime.srv, &[][]byte{})
			f.mr.Set("stop:sandbox:sb-a", "stop_asked|tok|account") //nolint:errcheck
			done, err := f.h.Account.Turns.Lock(context.Background(), "sb-a")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			status := f.send(t, ctx, c.method, c.path)
			time.Sleep(20 * time.Millisecond)
			cancel()
			if code := answered(t, status); code != http.StatusServiceUnavailable {
				t.Errorf("answered %d", code)
			}
			done()
			if got := runtime.got(); len(got) != 0 {
				t.Errorf("the runtime has got %v", got)
			}
			if value, _ := f.mr.Get("stop:sandbox:sb-a"); value != "stop_asked|tok|account" {
				t.Errorf("the stop that waits is now %q", value)
			}
		})
	}
}

func TestATurnIsNotForACallerWhoIsGone(t *testing.T) {
	f := newAccountRouteFixture(t, nil)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for range 50 { // the turn is free and the caller gone: either could win
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil).WithContext(gone)
		if _, ok := f.h.accountTurn(c, "sb-a"); ok || w.Code != http.StatusServiceUnavailable {
			t.Fatalf("served: %v, answered %d", ok, w.Code)
		}
	}
	soon, end := context.WithTimeout(context.Background(), time.Second)
	defer end()
	if _, err := f.h.Account.Turns.Lock(soon, "sb-a"); err != nil {
		t.Fatalf("the turn is not free again: %v", err)
	}
}

// The broker answers a report while a start that it sent afterwards is on its
// way here: the stop in that answer is older than the start.
func TestAStartThatCrossesTheAnswerToAReport(t *testing.T) {
	for _, c := range []struct {
		name   string
		answer int
		early  bool // the start came in before the report went out
		stops  int
		away   bool // Redis takes no stop back
		during bool // the answer comes in while the start takes the older stop back
	}{
		{name: "taken by the runtime", answer: http.StatusOK},
		{name: "perhaps taken by the runtime", answer: http.StatusBadGateway},
		{name: "refused by the runtime", answer: http.StatusBadRequest, stops: 1},
		{name: "came in before the report went out", answer: http.StatusOK, early: true, stops: 1},
		{name: "not sent", answer: http.StatusServiceUnavailable, away: true, stops: 1},
		{name: "still taking the older stop back", answer: http.StatusOK, during: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			sb := daytona.Sandbox{ID: "sb-a", State: "started", CPU: 2, Memory: 4, Disk: 10, Labels: map[string]string{
				ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-9", rateLabel: "1000:2000:3000"}}
			starting, release := make(chan struct{}, 1), make(chan struct{})
			runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/start") {
					starting <- struct{}{}
					if c.early {
						<-release
					}
					w.WriteHeader(c.answer)
				}
				if strings.HasSuffix(r.URL.Path, "/sandbox") {
					json.NewEncoder(w).Encode([]daytona.Sandbox{sb}) //nolint:errcheck
					return
				}
				json.NewEncoder(w).Encode(sb) //nolint:errcheck
			}))
			t.Cleanup(runtime.Close)
			f := newAccountRouteFixtureRaw(t, runtime, &[][]byte{})
			takenBack, reported := make(chan struct{}), make(chan struct{})
			hook := &scriptHook{away: c.away}
			if c.during {
				f.mr.Set("stop:sandbox:sb-a", "stop_asked|older|account") //nolint:errcheck
				hook.after = func() { close(takenBack); <-reported }
			}
			var status <-chan int
			start := func() { status = f.send(t, context.Background(), http.MethodPost, "/api/sandbox/sb-a/start") }
			broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				f.rdb.AddHook(hook)
				if c.early {
					close(release)
				} else {
					start()
				}
				if c.during {
					select {
					case <-takenBack:
					case <-time.After(5 * time.Second):
						t.Error("the start took no stop back")
					}
				} else if code := answered(t, status); code != c.answer {
					t.Errorf("the start: %d", code)
				}
				hook.over.Store(true)
				w.Write([]byte(`{"sandboxes":{"sb-a":{"verdict":"stop","reason":"stop_asked"}}}`)) //nolint:errcheck
			}))
			t.Cleanup(broker.Close)
			queued := make(chan settler.StopSignal, 2)
			reporter := acctusage.NewReporter(acctusage.ReporterDeps{
				Ledger: f.h.Account.Ledger, Lister: f.h.dtona, SignKey: f.key, OwnAppID: "provider-app", BrokerAppID: "broker",
				BrokerURL: broker.URL, MaxStaleSecs: 600, Mock: true, Now: time.Now, Starts: &f.h.Account.Starts,
				QueueStop: func(ctx context.Context, id, reason string) error {
					return settler.QueueAccountStop(ctx, f.rdb, queued, id, reason, zap.NewNop())
				},
			})
			clock := &samplerClock{t: time.Now().Unix()/60*60 - 120}
			sampler := acctusage.NewSampler(f.h.Account.Ledger, f.h.dtona, clock, zap.NewNop(), nil)
			for range 4 { // one minute
				if err := sampler.Tick(context.Background()); err != nil {
					t.Fatal(err)
				}
				clock.t += 15
			}
			if c.early {
				start()
				<-starting
			}
			err := reporter.ReportOnce(context.Background())
			close(reported)
			if err != nil {
				t.Fatal(err)
			}
			if c.during {
				if code := answered(t, status); code != c.answer {
					t.Errorf("the start: %d", code)
				}
			}
			marker, _ := f.mr.Get("stop:sandbox:sb-a")
			if len(queued) != c.stops || (marker != "") != (c.stops == 1) {
				t.Errorf("%d stops were queued, the marker is %q; want %d", len(queued), marker, c.stops)
			}
		})
	}
}
