package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"github.com/0gfoundation/0g-sandbox/internal/turns"
	"github.com/0gfoundation/0g-sandbox/internal/usage"
)

// liveDaytona keeps the state of its sandboxes. A stop takes stopTakes, or for
// ever when that is 0; it refuses a stop of what does not run and a start of
// what is not stopped.
type liveDaytona struct {
	srv *httptest.Server

	mu        sync.Mutex
	state     map[string]string
	stops     []string
	stopTakes time.Duration
	failGet   bool
	onStop    func(id string)
	atRest    func(id string) // before a look is answered "stopped"
}

func newLiveDaytona(t *testing.T, ids ...string) *liveDaytona {
	t.Helper()
	d := &liveDaytona{state: map[string]string{}, stopTakes: 50 * time.Millisecond}
	for _, id := range ids {
		d.state[id] = "started"
	}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.Split(strings.Trim(r.URL.Path, "/"), "/")[2]
		stop := strings.HasSuffix(r.URL.Path, "/stop")
		d.mu.Lock()
		onStop, atRest, state := d.onStop, d.atRest, d.state[id]
		d.mu.Unlock()
		if stop && onStop != nil {
			onStop(id)
		}
		if r.Method == http.MethodGet && state == "stopped" && atRest != nil {
			atRest(id)
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		switch state := d.state[id]; {
		case r.Method == http.MethodGet && d.failGet:
			w.WriteHeader(http.StatusInternalServerError)
		case state == "":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet:
			w.Write([]byte(`{"id":"` + id + `","state":"` + state + `","labels":{"daytona-owner":"acct:a","0g-billing":"account","0g-order":"o-1"}}`)) //nolint:errcheck
		case stop:
			d.stops = append(d.stops, id)
			if state != "started" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			d.state[id] = "stopping"
			if d.stopTakes > 0 {
				time.AfterFunc(d.stopTakes, func() { d.set(id, "stopped") })
			}
		case strings.HasSuffix(r.URL.Path, "/start") && state == "stopped":
			d.state[id] = "started"
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func (d *liveDaytona) set(id, state string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.state[id] = state
}

func (d *liveDaytona) is(id, state string) func() bool {
	return func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.state[id] == state
	}
}

func (d *liveDaytona) stopsOf(id string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(slices.DeleteFunc(slices.Clone(d.stops), func(s string) bool { return s != id }))
}

type accountStopsRig struct {
	t       *testing.T
	ctx     context.Context
	rdb     *redis.Client
	runtime *liveDaytona
	stops   *accountStops
	turns   *turns.Turns
	stopCh  chan settler.StopSignal

	mu       sync.Mutex
	finished []string
	ended    []string
}

func newAccountStopsRig(t *testing.T, ids ...string) *accountStopsRig {
	t.Helper()
	look, wait := accountStopLook, accountStopWait
	accountStopLook, accountStopWait = 5*time.Millisecond, 20*time.Second
	ctx, cancel := context.WithCancel(context.Background())
	r := &accountStopsRig{t: t, ctx: ctx, rdb: newTestRedis(t), runtime: newLiveDaytona(t, ids...), turns: &turns.Turns{}, stopCh: make(chan settler.StopSignal, 100)}
	hooks := productionStopHooks(true)
	hooks.onStopped = append(hooks.onStopped, func(_ context.Context, id string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.finished = append(r.finished, id)
	})
	r.stops = newAccountStops(daytona.NewClient(r.runtime.srv.URL, "k"), r.rdb, zap.NewNop(), func(_ context.Context, id string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.ended = append(r.ended, id)
	}, hooks, r.turns)
	done := make(chan struct{})
	go func() { defer close(done); r.stops.run(ctx, r.stopCh) }()
	t.Cleanup(func() {
		cancel()
		<-done
		r.idle()
		accountStopLook, accountStopWait = look, wait
	})
	return r
}

func (r *accountStopsRig) idle() {
	r.t.Helper()
	r.until("every stop is over", func() bool {
		r.stops.mu.Lock()
		defer r.stops.mu.Unlock()
		return len(r.stops.underWay) == 0
	})
}

func (r *accountStopsRig) until(what string, is func() bool) {
	r.t.Helper()
	for end := time.Now().Add(10 * time.Second); !is(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatalf("after 10 s still not: %s", what)
		}
	}
}

func (r *accountStopsRig) queue(id string) {
	r.t.Helper()
	if err := settler.QueueAccountStop(r.ctx, r.rdb, r.stopCh, id, "stop_asked", zap.NewNop()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *accountStopsRig) marker(id string) string {
	value, _ := r.rdb.Get(context.Background(), "stop:sandbox:"+id).Result()
	return value
}

// start is what the account route does with a start: it has the turn, the
// runtime takes the start, and the stop that waits is taken back.
func (r *accountStopsRig) start(id string) {
	r.t.Helper()
	done, err := r.turns.Lock(r.ctx, id)
	if err != nil {
		r.t.Fatal(err)
	}
	defer done()
	resp, err := http.Post(r.runtime.srv.URL+"/api/sandbox/"+id+"/start", "application/json", nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		r.t.Fatalf("the start: %v %v", resp, err)
	}
	resp.Body.Close()
	if err := settler.DropAccountStop(r.ctx, r.rdb, id); err != nil {
		r.t.Fatal(err)
	}
}

func (r *accountStopsRig) recorded() (finished, ended []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.finished), slices.Clone(r.ended)
}

func TestAnAccountStopIsCarriedOutAndRecorded(t *testing.T) {
	r := newAccountStopsRig(t, "sb")
	r.queue("sb")
	r.until("the sandbox rests and its marker is gone", func() bool { return r.runtime.is("sb", "stopped")() && r.marker("sb") == "" })
	r.idle()
	if finished, ended := r.recorded(); !slices.Equal(finished, []string{"sb"}) || !slices.Equal(ended, []string{"sb"}) || r.runtime.stopsOf("sb") != 1 {
		t.Fatalf("recorded as stopped %v, reported on %v, asked of the runtime %d times", finished, ended, r.runtime.stopsOf("sb"))
	}
}

func TestASandboxStartedRightAfterItsStopHoldsUpNoOtherStop(t *testing.T) {
	atOnce := accountStopsAtOnce
	accountStopsAtOnce = 1
	defer func() { accountStopsAtOnce = atOnce }()
	r := newAccountStopsRig(t, "again", "other")
	accountStopLook = 300 * time.Millisecond
	begun := time.Now()
	r.queue("again")
	r.until("the first sandbox is stopped", r.runtime.is("again", "stopped"))
	r.start("again")
	r.queue("other")
	r.until("the other sandbox is stopped", r.runtime.is("other", "stopped"))
	if took := time.Since(begun); took > 5*time.Second {
		t.Errorf("the other stop waited %s", took)
	}
	r.idle()
	if finished, _ := r.recorded(); !slices.Equal(finished, []string{"other"}) {
		t.Errorf("recorded as stopped: %v, the first was ended by a start", finished)
	}
	if !r.runtime.is("again", "started")() || r.runtime.stopsOf("again") != 1 {
		t.Errorf("the sandbox that was started again did not stay up")
	}
}

func TestTheEndOfOneStopLeavesTheNextAlone(t *testing.T) {
	r := newAccountStopsRig(t, "sb")
	accountStopLook = 200 * time.Millisecond
	r.queue("sb")
	r.until("stopped", r.runtime.is("sb", "stopped"))
	r.start("sb")
	r.queue("sb")
	r.until("stopped again", func() bool { return r.runtime.stopsOf("sb") == 2 && r.runtime.is("sb", "stopped")() })
	r.idle()
	if finished, _ := r.recorded(); !slices.Equal(finished, []string{"sb"}) || r.marker("sb") != "" {
		t.Fatalf("recorded as stopped %v, the marker is %q", finished, r.marker("sb"))
	}
}

func TestAStartRightBeforeTheEndOfAStopLeavesNoRecordOfIt(t *testing.T) {
	r := newAccountStopsRig(t, "sb")
	r.runtime.atRest = func(id string) {
		if err := settler.DropAccountStop(r.ctx, r.rdb, id); err != nil {
			t.Error(err)
		}
	}
	r.queue("sb")
	r.until("the sandbox rests", r.runtime.is("sb", "stopped"))
	r.idle()
	if finished, ended := r.recorded(); len(finished)+len(ended) != 0 {
		t.Fatalf("recorded as stopped %v, reported on %v", finished, ended)
	}
}

func TestAStopGivenUpTakesOnlyItsOwnMarker(t *testing.T) {
	r := newAccountStopsRig(t)
	const key = "stop:sandbox:sb"
	old := settler.StopSignal{SandboxID: "sb", Reason: "stop_asked", Token: "old", StopOnly: true}
	r.rdb.Set(r.ctx, key, "stop_asked|new|account", 0)
	if dropOwnMarker(r.ctx, r.rdb, old, zap.NewNop()) || r.marker("sb") != "stop_asked|new|account" {
		t.Fatalf("the marker of a newer stop is now %q", r.marker("sb"))
	}
	disk := settler.StopSignal{SandboxID: "sb", Reason: usage.ReasonDiskOverSize, Token: "old"}
	r.rdb.Set(r.ctx, key, usage.ReasonDiskOverSize+"|new", 0)
	finishStopWithoutArchive(r.ctx, disk, context.DeadlineExceeded, r.rdb, zap.NewNop(), nil, stopHooks{})
	if r.marker("sb") != usage.ReasonDiskOverSize+"|new" {
		t.Fatalf("the end of a disk stop took the next one's marker; it is now %q", r.marker("sb"))
	}
	disk.Token = "new"
	finishStopWithoutArchive(r.ctx, disk, context.DeadlineExceeded, r.rdb, zap.NewNop(), nil, stopHooks{})
	if r.marker("sb") != "" {
		t.Fatalf("a disk stop that did not come to its end left its marker %q", r.marker("sb"))
	}
}

func TestAccountStopsRunNextToEachOther(t *testing.T) {
	ids := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}
	r := newAccountStopsRig(t, ids...)
	r.runtime.stopTakes = 0
	for _, id := range ids {
		r.queue(id)
	}
	asked := func(n int) func() bool {
		return func() bool { r.runtime.mu.Lock(); defer r.runtime.mu.Unlock(); return len(r.runtime.stops) == n }
	}
	r.until("eight stops are with the runtime", asked(8))
	time.Sleep(100 * time.Millisecond)
	if !asked(8)() {
		t.Fatal("more than eight stops at once")
	}
	r.runtime.mu.Lock()
	first := r.runtime.stops[0]
	r.runtime.mu.Unlock()
	r.runtime.set(first, "stopped")
	r.until("the ninth follows", asked(9))
	for _, id := range ids {
		r.runtime.set(id, "stopped")
	}
	r.idle()
	for _, id := range ids {
		if r.marker(id) != "" {
			t.Errorf("the marker of %s is still %q", id, r.marker(id))
		}
	}
}

func TestAStopThatLeadsNowhereIsGivenUpAndCanBeAskedForAgain(t *testing.T) {
	for _, c := range []struct {
		name, state string
		wait        time.Duration
	}{
		{"the runtime refuses it", "starting", 20 * time.Second},
		{"the sandbox does not come to rest", "started", 60 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newAccountStopsRig(t, "sb")
			accountStopWait = c.wait
			r.runtime.stopTakes = 0
			r.runtime.set("sb", c.state)
			r.queue("sb")
			r.until("the stop was asked of the runtime", func() bool { return r.runtime.stopsOf("sb") == 1 })
			r.idle()
			if finished, ended := r.recorded(); r.marker("sb") != "" || len(finished)+len(ended) != 0 {
				t.Fatalf("the marker is %q, recorded as stopped %v, reported on %v", r.marker("sb"), finished, ended)
			}
			r.runtime.stopTakes = time.Millisecond
			r.runtime.set("sb", "started")
			r.queue("sb")
			r.until("the next one is carried out", r.runtime.is("sb", "stopped"))
		})
	}
}

func TestAStopOfWhatRestsAlreadyIsNotAskedOfTheRuntime(t *testing.T) {
	for state, stopped := range map[string]bool{"stopped": true, "error": true, "ARCHIVED": false, "": false} {
		t.Run("state "+state, func(t *testing.T) {
			r := newAccountStopsRig(t, "sb")
			r.runtime.set("sb", state)
			r.queue("sb")
			r.until("the marker is gone", func() bool { return r.marker("sb") == "" })
			r.idle()
			finished, ended := r.recorded()
			if r.runtime.stopsOf("sb") != 0 || len(finished) == 1 != stopped || !slices.Equal(ended, []string{"sb"}) {
				t.Fatalf("asked of the runtime %d times, recorded as stopped %v, reported on %v", r.runtime.stopsOf("sb"), finished, ended)
			}
		})
	}
}

func TestAStopWaitsForItsTurnAndGivesWayToTheStartThatHadIt(t *testing.T) {
	r := newAccountStopsRig(t, "sb", "other")
	done, err := r.turns.Lock(r.ctx, "sb")
	if err != nil {
		t.Fatal(err)
	}
	r.queue("sb")
	r.queue("other")
	r.until("another sandbox's stop does not wait", r.runtime.is("other", "stopped"))
	if r.runtime.stopsOf("sb") != 0 {
		t.Fatal("the stop went to the runtime while a start was under way")
	}
	if err := settler.DropAccountStop(r.ctx, r.rdb, "sb"); err != nil {
		t.Fatal(err)
	}
	done()
	r.idle()
	if r.runtime.stopsOf("sb") != 0 || !r.runtime.is("sb", "started")() {
		t.Fatal("the stop that the start had ended was carried out")
	}
}

func TestTheRuntimeHasAnsweredAStopBeforeTheNextOrderHasItsTurn(t *testing.T) {
	r := newAccountStopsRig(t, "sb")
	release := make(chan struct{})
	r.runtime.onStop = func(string) { <-release }
	r.queue("sb")
	r.until("the stop has its turn", func() bool {
		ctx, cancel := context.WithTimeout(r.ctx, 5*time.Millisecond)
		defer cancel()
		done, err := r.turns.Lock(ctx, "sb")
		if err == nil {
			done()
		}
		return err != nil
	})
	close(release)
	done, err := r.turns.Lock(r.ctx, "sb")
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if r.runtime.stopsOf("sb") != 1 || r.runtime.is("sb", "started")() {
		t.Fatal("the next order had its turn before the runtime had answered the stop")
	}
}

func TestAnAccountStopThatIsQueuedTwiceIsCarriedOutOnce(t *testing.T) {
	r := newAccountStopsRig(t, "sb")
	r.queue("sb")
	r.until("the stop is with the runtime", func() bool { return r.runtime.stopsOf("sb") == 1 })
	recoverPendingStops(r.ctx, r.rdb, nil, r.stopCh, zap.NewNop())
	r.until("the marker is gone", func() bool { return r.marker("sb") == "" })
	r.idle()
	if finished, _ := r.recorded(); r.runtime.stopsOf("sb") != 1 || len(finished) != 1 {
		t.Fatalf("asked of the runtime %d times, recorded %v", r.runtime.stopsOf("sb"), finished)
	}
}

func TestAnAccountStopWhoseMarkerCannotBeReadWaitsForTheNextPass(t *testing.T) {
	r := newAccountStopsRig(t, "sb")
	hook := &markerReadFails{failing: true}
	r.rdb.AddHook(hook)
	r.stops.take(r.ctx, settler.StopSignal{SandboxID: "sb", Reason: "stop_asked", Token: "tok", StopOnly: true})
	r.idle()
	hook.failing = false
	r.rdb.Set(r.ctx, "stop:sandbox:sb", "stop_asked|tok|account", 0)
	if r.runtime.stopsOf("sb") != 0 {
		t.Fatal("a stop that may have been taken back was carried out")
	}
	recoverPendingStops(r.ctx, r.rdb, nil, r.stopCh, zap.NewNop())
	r.until("the next pass carries it out", r.runtime.is("sb", "stopped"))
}

func TestAWaitingWalletStopHoldsUpNoAccountStop(t *testing.T) {
	r := newAccountStopsRig(t, "sb")
	walletCh := make(chan settler.StopSignal, 1)
	r.rdb.Set(r.ctx, "stop:sandbox:wallet", "insufficient_balance|tok", 0)
	r.rdb.Set(r.ctx, "stop:sandbox:sb", "no_funds|tok|account", 0)
	recoverPendingStops(r.ctx, r.rdb, walletCh, r.stopCh, zap.NewNop())
	r.until("the account sandbox is stopped", r.runtime.is("sb", "stopped"))
	if sig := <-walletCh; sig.SandboxID != "wallet" || sig.StopOnly || len(walletCh) != 0 {
		t.Fatalf("the wallet stops got %+v and %d more", sig, len(walletCh))
	}
}
