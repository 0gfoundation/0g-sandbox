package acctusage

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

func hangingBroker(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return srv
}

func TestAReportToABrokerThatNeverAnswersEnds(t *testing.T) {
	old := reportLimit
	reportLimit = 200 * time.Millisecond
	t.Cleanup(func() { reportLimit = old })
	f := newReporterFixture(t, hangingBroker(t).URL)
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 120
	done := make(chan error, 1)
	go func() { done <- f.reporter.ReportOnce(context.Background()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("an unanswered report counts as sent")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the report waits for ever, and with it every minute after it")
	}
}

func TestThePinnedClientOfTheReporterHasALimit(t *testing.T) {
	r := &Reporter{deps: ReporterDeps{TLSPins: func(context.Context) ([]string, error) { return []string{strings.Repeat("ab", 32)}, nil }}}
	client, err := r.httpClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if client.Timeout != 2*time.Minute {
		t.Fatalf("the limit is %v, want 2 minutes", client.Timeout)
	}
}

func TestAReportThatCannotBeBuiltIsAnError(t *testing.T) {
	f := newReporterFixture(t, "http://a broker")
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 120
	if err := f.reporter.ReportOnce(context.Background()); err == nil {
		t.Fatal("a report that was never built counts as sent")
	}
}

func TestABrokerThatHangsIsSaid(t *testing.T) {
	c, _, _ := newCheckinFixture(t, hangingBroker(t).URL, nil)
	c.deps.Timeout = 100 * time.Millisecond
	if c.call(context.Background()) {
		t.Fatal("an unanswered check-in counts as good")
	}
	if got := c.State().Error; got != "the broker does not answer" {
		t.Fatalf("the error is %q", got)
	}
}

func TestAShutdownIsNoFailureOfTheBroker(t *testing.T) {
	c, alerts, logs := newCheckinFixture(t, hangingBroker(t).URL, nil)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	c.Run(ctx)
	if got := c.State().Error; got != "" || logs.obs.Len() != 0 || len(alerts.kinds) != 0 {
		t.Fatalf("a shutdown is reported as %q, %d log lines, alerts %v", got, logs.obs.Len(), alerts.kinds)
	}
}

type steppedClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *steppedClock) read() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *steppedClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func answeringBroker(t *testing.T, answer func() (int, string)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		status, body := answer()
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestTheSilenceAlertComesAfterAnHourAndOnce(t *testing.T) {
	status := http.StatusServiceUnavailable
	c, alerts, _ := newCheckinFixture(t, answeringBroker(t, func() (int, string) { return status, `{"state":"listed","note":""}` }), nil)
	clock := &steppedClock{now: time.Now()}
	c.deps.Now, c.deps.SilenceAfter = clock.read, time.Hour
	c.started = clock.read()
	fail := func(minutes int) {
		for range minutes {
			clock.add(time.Minute)
			if c.call(context.Background()) {
				t.Fatal("a 503 counts as good")
			}
			c.silenceCheck(context.Background())
		}
	}
	fail(59)
	if n := alerts.count(alert.KindCheckinSilent); n != 0 {
		t.Fatalf("%d alerts after 59 minutes", n)
	}
	fail(90)
	if n := alerts.count(alert.KindCheckinSilent); n != 1 {
		t.Fatalf("%d alerts after two and a half silent hours, want 1", n)
	}
	status = http.StatusOK
	if !c.call(context.Background()) {
		t.Fatal("a good answer counts as a failure")
	}
	status = http.StatusServiceUnavailable
	fail(59)
	if n := alerts.count(alert.KindCheckinSilent); n != 1 {
		t.Fatalf("%d alerts 59 minutes after a good check-in, want the first one only", n)
	}
	fail(1)
	if n := alerts.count(alert.KindCheckinSilent); n != 2 {
		t.Fatalf("%d alerts after the second silent hour, want 2", n)
	}
}

func TestNoAlertOfTheCheckInSwallowsAnother(t *testing.T) {
	said := []string{`{"state":"suspended","note":"provider unreachable"}`, `{"state":"stopped","note":""}`}
	c, _, _ := newCheckinFixture(t, answeringBroker(t, func() (int, string) {
		if len(said) == 0 {
			return http.StatusServiceUnavailable, ""
		}
		next := said[0]
		said = said[1:]
		return http.StatusOK, next
	}), nil)
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	c.deps.Alerter = alert.NewWebhook("", "0xprovider", rdb, 6*time.Hour, zap.NewNop())
	clock := &steppedClock{now: time.Now()}
	c.deps.Now, c.deps.SilenceAfter = clock.read, time.Hour
	c.call(context.Background())
	c.call(context.Background())
	clock.add(2 * time.Hour)
	c.call(context.Background())
	c.silenceCheck(context.Background())
	history, err := alert.History(context.Background(), rdb, 10)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range history {
		kinds = append(kinds, string(e.Kind))
	}
	if got := strings.Join(kinds, " "); got != "checkin_silent broker_stopped_us broker_suspended_us" {
		t.Fatalf("the operator sees %q", got)
	}
}
