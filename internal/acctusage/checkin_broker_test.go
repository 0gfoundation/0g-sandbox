package acctusage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
)

func pinnedCheckin(t *testing.T, url string, pins ...string) *Checkin {
	t.Helper()
	key, _ := crypto.GenerateKey()
	return NewCheckin(CheckinDeps{SignKey: key, OwnAppID: "provider-app", BrokerAppID: "the-broker", BrokerURL: url,
		PublicURL: "https://provider.example", Alerter: &alertRecorder{}, Now: time.Now, Log: zap.NewNop(), Timeout: 5 * time.Second,
		TLSPins: func(context.Context) ([]string, error) { return pins, nil }})
}

func tlsBroker(t *testing.T, h http.HandlerFunc) (url, pin string) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(srv.Certificate().RawSubjectPublicKeyInfo)
	return srv.URL, hex.EncodeToString(sum[:])
}

func TestARedirectIsNotFollowed(t *testing.T) {
	var elsewhere atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		elsewhere.Add(1)
		io.WriteString(w, `{"state":"listed","note":"","sandboxes":{}}`)
	}))
	defer other.Close()
	redirect := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}
	url, pin := tlsBroker(t, redirect)
	c := pinnedCheckin(t, url, pin)
	if c.call(context.Background()) || c.State().Error != "the broker refused it: 307" {
		t.Errorf("a check-in that is sent elsewhere: %+v", c.State())
	}
	plain := httptest.NewServer(http.HandlerFunc(redirect))
	defer plain.Close()
	for name, f := range map[string]*reporterFixture{"pinned": newReporterFixture(t, url), "mock": newReporterFixture(t, plain.URL)} {
		if name == "pinned" {
			f.reporter.deps.Mock = false
			f.reporter.deps.TLSPins = func(context.Context) ([]string, error) { return []string{pin}, nil }
		}
		if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 60, false)); err != nil {
			t.Fatal(err)
		}
		f.clock.t = anchor + 120
		if err := f.reporter.ReportOnce(context.Background()); err == nil {
			t.Errorf("%s: a report that is sent elsewhere counts as delivered", name)
		}
	}
	if n := elsewhere.Load(); n != 0 {
		t.Fatalf("a machine that nobody has pinned was asked %d times", n)
	}
}

func TestABrokerThatNeverFinishesTheHandshakeCostsNoConnection(t *testing.T) {
	defer func(d time.Duration) { connectLimit = d }(connectLimit)
	connectLimit = 100 * time.Millisecond
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	left := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			left <- err
			return
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, err = io.Copy(io.Discard, conn)
		left <- err
	}()
	start := time.Now()
	c := pinnedCheckin(t, "https://"+ln.Addr().String(), strings.Repeat("ab", 32))
	if c.call(context.Background()) || c.State().Error != "the broker does not answer" {
		t.Errorf("%+v", c.State())
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("it took %v to give up", took)
	}
	if err := <-left; err != nil {
		t.Fatalf("the connection stays open: %v", err)
	}
}

func TestTheProviderSaysThatAnotherMachineAnswers(t *testing.T) {
	var asked atomic.Int64
	url, _ := tlsBroker(t, func(http.ResponseWriter, *http.Request) { asked.Add(1) })
	c := pinnedCheckin(t, url, strings.Repeat("ab", 32))
	if c.call(context.Background()) || !strings.Contains(c.State().Error, "another TLS key") || asked.Load() != 0 {
		t.Fatalf("%+v, asked %d times", c.State(), asked.Load())
	}
}

func TestEveryPauseReachesTheOperator(t *testing.T) {
	var mu sync.Mutex
	var got []string
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var p struct {
			Kind    string
			Details struct{ Note string }
		}
		json.NewDecoder(r.Body).Decode(&p)
		mu.Lock()
		defer mu.Unlock()
		got = append(got, p.Kind+": "+p.Details.Note)
	}))
	defer hook.Close()
	cb := newCheckinBroker(t, nil)
	c, _, _ := newCheckinFixture(t, cb.srv.URL, cb.key)
	var now atomic.Int64
	now.Store(time.Now().Unix())
	c.deps.Now = func() time.Time { return time.Unix(now.Load(), 0) }
	c.deps.Alerter = alert.NewWebhook(hook.URL, "node", nil, time.Hour, zap.NewNop())
	for _, answer := range []string{
		`{"state":"suspended","note":"provider unreachable"}`,
		`{"state":"suspended","note":"provider unreachable"}`,
		`{"state":"suspended","note":"code not approved"}`,
		`{"state":"listed","note":""}`,
		`{"state":"suspended","note":"code not approved"}`,
		`{"state":"stopped","note":"too slow"}`,
	} {
		cb.mu.Lock()
		cb.fallback = checkinAnswer{Status: 200, Body: answer}
		cb.mu.Unlock()
		if !c.call(context.Background()) {
			t.Fatal(c.State())
		}
		now.Add(10)
	}
	want := []string{"broker_suspended_us: provider unreachable", "broker_suspended_us: code not approved",
		"broker_suspended_us: code not approved", "broker_stopped_us: too slow"}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= len(want) {
			break
		}
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	count := func(list []string) map[string]int {
		m := map[string]int{}
		for _, s := range list {
			m[s]++
		}
		return m
	}
	if g, w := count(got), count(want); len(got) != len(want) || len(g) != len(w) || g[want[1]] != w[want[1]] {
		t.Fatalf("the operator heard\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestAFailureIsKeptWithItsTimeUntilTheNextAnswer(t *testing.T) {
	cb := newCheckinBroker(t, []checkinAnswer{{Status: 200, Body: `{"state":"listed","note":"fine"}`}, {Status: 503}})
	c, _, logs := newCheckinFixture(t, cb.srv.URL, cb.key)
	var now atomic.Int64
	start := time.Now().Unix()
	now.Store(start)
	c.deps.Now = func() time.Time { return time.Unix(now.Load(), 0) }
	c.call(context.Background())
	now.Add(60)
	c.call(context.Background())
	if got, want := c.State(), (CheckinState{State: "listed", Note: "fine", At: start, Error: "the broker refused it: 503", FailedAt: start + 60}); got != want {
		t.Fatalf("%+v, want %+v", got, want)
	}
	now.Add(60)
	c.call(context.Background())
	if got, want := c.State(), (CheckinState{State: "pending", At: start + 120}); got != want {
		t.Fatalf("%+v, want %+v", got, want)
	}
	if n := logs.obs.FilterMessage("acctusage: check-in changed").Len(); n != 3 {
		t.Fatalf("%d log lines for three changes", n)
	}
}

func TestAFailureIsFollowedByAQuickTryAndAnAnswerByAnOrdinaryOne(t *testing.T) {
	d := NewCheckin(CheckinDeps{}).deps
	if d.Timeout != 45*time.Second || d.RetryInterval != time.Minute || d.SteadyInterval != 10*time.Minute || d.SilenceAfter != time.Hour {
		t.Fatalf("%v, %v, %v, %v", d.Timeout, d.RetryInterval, d.SteadyInterval, d.SilenceAfter)
	}
	var mu sync.Mutex
	var at []time.Time
	answers := []int{503, 200, 503, 200, 200}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		status := 200
		if len(at) < len(answers) {
			status = answers[len(at)]
		}
		at = append(at, time.Now())
		w.WriteHeader(status)
		io.WriteString(w, `{"state":"listed","note":""}`)
	}))
	defer srv.Close()
	c, _, _ := newCheckinFixture(t, srv.URL, nil)
	c.deps.RetryInterval, c.deps.SteadyInterval = 20*time.Millisecond, 400*time.Millisecond
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		mu.Lock()
		n := len(at)
		mu.Unlock()
		if n >= len(answers) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d check-ins", n)
		}
	}
	stop()
	<-done
	mu.Lock()
	defer mu.Unlock()
	for i := 1; i < len(answers); i++ {
		gap := at[i].Sub(at[i-1])
		if quick := answers[i-1] != 200; quick != (gap < 300*time.Millisecond) {
			t.Errorf("%v between a %d and the next check-in", gap, answers[i-1])
		}
	}
}
