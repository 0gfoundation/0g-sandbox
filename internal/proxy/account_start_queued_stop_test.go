package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

// A start ends the stops that the broker had asked for before it. One of them may
// still wait here: it is gone when the runtime gets the start, and there again
// when the runtime refused it, for the sandbox runs on and has to be stopped.
func TestAStartThatTheRuntimeTookEndsTheStopThatWaits(t *testing.T) {
	const marker, stop = "stop:sandbox:sb-a", "stop_asked|tok|account"
	for _, c := range []struct {
		name, rate string
		stale      bool
		answer     int // the runtime's; 0 breaks the connection off
		before     string
		want       int
		after      string
	}{
		{name: "taken", answer: 200, before: stop, want: 200, after: ""},
		{name: "taken, nothing waits", answer: 200, want: 200},
		{name: "taken, a stop of this provider's own", answer: 200, before: "disk_over_size|tok", want: 200, after: "disk_over_size|tok"},
		{name: "refused", answer: 400, before: stop, want: 400, after: stop},
		{name: "refused for another one under way", answer: 409, before: stop, want: 409, after: stop},
		{name: "no such sandbox", answer: 404, before: stop, want: 404, after: stop},
		{name: "refused for now", answer: 503, before: stop, want: 503, after: stop},
		{name: "perhaps taken: an error", answer: 500, before: stop, want: 500, after: ""},
		{name: "perhaps taken: no answer", answer: 0, before: stop, want: 502, after: ""},
		{name: "another price", answer: 200, rate: "1:2:3", before: stop, want: 409, after: stop},
		{name: "a broker gone for too long", answer: 200, stale: true, before: "broker_unreachable|tok|account", want: 503, after: "broker_unreachable|tok|account"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.rate == "" {
				c.rate = "1000:2000:3000"
			}
			sb := daytona.Sandbox{ID: "sb-a", State: "stopped", CPU: 2, Memory: 4, Disk: 10, Labels: map[string]string{
				ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-9", rateLabel: c.rate}}
			var asked atomic.Int32
			var f *accountRouteFixture
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/start") {
					asked.Add(1)
					if value, _ := f.mr.Get(marker); strings.HasSuffix(value, "|account") {
						t.Errorf("the runtime gets the start while %q waits", value)
					}
					if c.answer == 0 {
						panic(http.ErrAbortHandler)
					}
					w.WriteHeader(c.answer)
				}
				json.NewEncoder(w).Encode(sb) //nolint:errcheck
			}))
			t.Cleanup(srv.Close)
			f = newAccountRouteFixtureRaw(t, srv, &[][]byte{})
			if c.before != "" {
				f.mr.Set(marker, c.before) //nolint:errcheck
			}
			if c.stale {
				f.h.Account.MaxStaleSecs = 600
				f.mr.Set("acct:report:last_ok", "1") //nolint:errcheck
			}
			p := basePayload()
			p["rate"] = accountTestRate
			w := f.do(t, http.MethodPost, "/api/sandbox/sb-a/start", nil, p)
			if w.Code != c.want {
				t.Fatalf("the start: %d %s, want %d", w.Code, w.Body, c.want)
			}
			if forwarded := c.rate == "1000:2000:3000" && !c.stale; asked.Load() == 1 != forwarded {
				t.Errorf("the runtime was asked %d times", asked.Load())
			}
			if value, _ := f.mr.Get(marker); value != c.after {
				t.Errorf("after it the marker is %q, want %q", value, c.after)
			}
		})
	}
}

// scriptHook stands between a start and Redis when the start takes a stop back,
// which is the one script on its way, until it is over.
type scriptHook struct {
	away  bool   // Redis does not answer
	after func() // the stop is taken back, the start has not heard of it yet
	over  atomic.Bool
}

func (h *scriptHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *scriptHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *scriptHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if h.over.Load() || !strings.HasPrefix(cmd.Name(), "eval") {
			return next(ctx, cmd)
		}
		if h.away {
			err := errors.New("connection refused")
			cmd.SetErr(err)
			return err
		}
		err := next(ctx, cmd)
		if h.after != nil && (err == nil || errors.Is(err, redis.Nil)) {
			h.after()
		}
		return err
	}
}

// A start that is taken on while the older stop cannot be taken back would be
// stopped again as soon as Redis answers.
func TestAStartIsNotSentWhileTheOlderStopCannotBeTakenBack(t *testing.T) {
	const marker, stop = "stop:sandbox:sb-a", "stop_asked|tok|account"
	var starts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/start") {
			starts.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(daytona.Sandbox{ID: "sb-a", State: "stopped", CPU: 2, Memory: 4, Disk: 10, Labels: map[string]string{ //nolint:errcheck
			ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-9", rateLabel: "1000:2000:3000"}})
	}))
	t.Cleanup(srv.Close)
	f := newAccountRouteFixtureRaw(t, srv, &[][]byte{})
	hook := &scriptHook{away: true}
	f.rdb.AddHook(hook)
	f.mr.Set(marker, stop) //nolint:errcheck
	p := basePayload()
	p["rate"] = accountTestRate
	for _, c := range []struct {
		away   bool
		status int
		starts int32
		marker string
	}{{true, http.StatusServiceUnavailable, 0, stop}, {false, http.StatusOK, 1, ""}} {
		hook.over.Store(!c.away)
		w := f.do(t, http.MethodPost, "/api/sandbox/sb-a/start", nil, p)
		if value, _ := f.mr.Get(marker); w.Code != c.status || starts.Load() != c.starts || value != c.marker {
			t.Fatalf("Redis away %v: answered %d, sent %d times, the marker is %q", c.away, w.Code, starts.Load(), value)
		}
	}
}

// A sandbox stopped for the size of its disk gets time to delete files once it
// is started again, and is watched from then on.
func TestAnAccountStartIsToldToTheDiskWatch(t *testing.T) {
	for answer, told := range map[int]bool{200: true, 502: true, 400: false, 503: false} {
		t.Run(strconv.Itoa(answer), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/start") {
					w.WriteHeader(answer)
				}
				json.NewEncoder(w).Encode(daytona.Sandbox{ID: "sb-a", State: "stopped", CPU: 2, Memory: 4, Disk: 10, Labels: map[string]string{ //nolint:errcheck
					ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-9", rateLabel: "1000:2000:3000"}})
			}))
			t.Cleanup(srv.Close)
			f, watch := newAccountRouteFixtureRaw(t, srv, &[][]byte{}), &fakeUsage{}
			f.h.Usage = watch
			p := basePayload()
			p["rate"] = accountTestRate
			if w := f.do(t, http.MethodPost, "/api/sandbox/sb-a/start", nil, p); w.Code != answer {
				t.Fatalf("answered %d", w.Code)
			}
			started := func() []string {
				watch.mu.Lock()
				defer watch.mu.Unlock()
				return slices.Clone(watch.started)
			}
			limit := 100 * time.Millisecond
			if told {
				limit = 5 * time.Second
			}
			for end := time.Now().Add(limit); len(started()) == 0 && time.Now().Before(end); {
				time.Sleep(2 * time.Millisecond)
			}
			if got := started(); told != slices.Equal(got, []string{"sb-a"}) || !told && len(got) != 0 {
				t.Errorf("told of %v, want it told: %v", got, told)
			}
		})
	}
}
