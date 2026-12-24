package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

// A start ends the stops that the broker had asked for before it. One of them may
// still wait here; it goes once the runtime has taken the start, and stays when
// the runtime refused it: the sandbox runs on and has to be stopped.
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
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/start") {
					asked.Add(1)
					if c.answer == 0 {
						panic(http.ErrAbortHandler)
					}
					w.WriteHeader(c.answer)
				}
				json.NewEncoder(w).Encode(sb) //nolint:errcheck
			}))
			t.Cleanup(srv.Close)
			f := newAccountRouteFixtureRaw(t, srv, &[][]byte{})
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
