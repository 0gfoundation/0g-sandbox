package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

// The stop handler takes one stop after the other, minutes each when many wait,
// and leaves out a signal whose marker is gone. A start ends the stops the
// broker had asked for before it, so none of them may still wait here when the
// runtime hears of the start.
func TestAnAccountStartDropsTheStopThatStillWaits(t *testing.T) {
	const marker = "stop:sandbox:sb-a"
	for _, c := range []struct {
		name, rate   string
		stale        bool
		before, then string // the marker before the request, and when the runtime is asked
		want         int
		after        string
	}{
		{name: "a stop of the broker", before: "stop_asked|tok|account", then: "", want: 200, after: ""},
		{name: "nothing waits", before: "", then: "", want: 200, after: ""},
		{name: "a stop of this provider's own", before: "disk_over_size|tok", then: "disk_over_size|tok", want: 200, after: "disk_over_size|tok"},
		{name: "another price", rate: "1:2:3", before: "no_funds|tok|account", want: 409, after: "no_funds|tok|account"},
		{name: "a broker gone for too long", stale: true, before: "broker_unreachable|tok|account", want: 503, after: "broker_unreachable|tok|account"},
		{name: "a marker that cannot be read", before: "junk", want: 503},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.rate == "" {
				c.rate = "1000:2000:3000"
			}
			sb := daytona.Sandbox{ID: "sb-a", State: "stopped", CPU: 2, Memory: 4, Disk: 10, Labels: map[string]string{
				ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-9", rateLabel: c.rate}}
			var f *accountRouteFixture
			seen := []string{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/start") {
					value, _ := f.mr.Get(marker)
					seen = append(seen, value)
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(sb) //nolint:errcheck
			}))
			t.Cleanup(srv.Close)
			f = newAccountRouteFixtureRaw(t, srv, &[][]byte{})
			switch c.before {
			case "":
			case "junk":
				f.mr.HSet(marker, "not", "a string")
			default:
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
			if c.want == 200 && (len(seen) != 1 || seen[0] != c.then) {
				t.Errorf("the runtime was asked to start %d times, and the marker was then %q, want once and %q", len(seen), seen, c.then)
			}
			if c.want != 200 && len(seen) != 0 {
				t.Errorf("a refused start reached the runtime")
			}
			if c.before == "junk" {
				return
			}
			if value, _ := f.mr.Get(marker); value != c.after {
				t.Errorf("after it the marker is %q, want %q", value, c.after)
			}
		})
	}
}
