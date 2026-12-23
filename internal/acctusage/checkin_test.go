package acctusage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"crypto/ecdsa"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type checkinAnswer struct {
	Status int
	Body   string
	Hang   bool
}

type checkinBroker struct {
	mu         sync.Mutex
	script     []checkinAnswer
	fallback   checkinAnswer
	rawCalls   []capturedReport
	refused    int
	refuseErrs []string
	srv        *httptest.Server
	resolver   appauth.Resolver
	nonces     *setNonces
	key        *ecdsa.PrivateKey
}

type setNonces struct {
	mu   sync.Mutex
	used map[string]bool
}

func (s *setNonces) Use(context.Context, string, time.Time) (bool, error) {
	return true, nil
}

func newCheckinBroker(t *testing.T, script []checkinAnswer) *checkinBroker {
	t.Helper()
	key, _ := crypto.GenerateKey()
	res, err := appauth.NewStaticResolver("provider-app=" + crypto.PubkeyToAddress(key.PublicKey).Hex())
	if err != nil {
		t.Fatal(err)
	}
	cb := &checkinBroker{script: script, fallback: checkinAnswer{Status: 200, Body: `{"app_id":"the-broker","state":"pending","note":"","code":""}`}, resolver: res, nonces: &setNonces{}, key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/checkin", func(w http.ResponseWriter, r *http.Request) {
		_, _, err := appauth.Verify(r, "the-broker", func(string) bool { return true }, cb.resolver, cb.nonces, time.Now())
		if err != nil {
			cb.mu.Lock()
			cb.refused++
			cb.refuseErrs = append(cb.refuseErrs, err.Error())
			cb.mu.Unlock()
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		cb.mu.Lock()
		cb.rawCalls = append(cb.rawCalls, capturedReport{r.Method, r.URL.Path, body, r.Header.Clone()})
		answer := cb.fallback
		if len(cb.script) > 0 {
			answer = cb.script[0]
			cb.script = cb.script[1:]
		}
		cb.mu.Unlock()
		if answer.Hang {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(answer.Status)
		fmt.Fprint(w, answer.Body)
	})
	mux.HandleFunc("/v1/usage", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"sandboxes":{}}`)
	})
	cb.srv = httptest.NewServer(mux)
	t.Cleanup(cb.srv.Close)
	return cb
}

func (cb *checkinBroker) calls() []capturedReport {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return append([]capturedReport(nil), cb.rawCalls...)
}

type alertRecorder struct {
	mu    sync.Mutex
	kinds []alert.Kind
	msgs  []string
}

func (a *alertRecorder) Notify(_ context.Context, kind alert.Kind, _ alert.Severity, message string, _ map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kinds = append(a.kinds, kind)
	a.msgs = append(a.msgs, message)
}

func (a *alertRecorder) count(kind alert.Kind) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, k := range a.kinds {
		if k == kind {
			n++
		}
	}
	return n
}

type logSink struct {
	obs *observer.ObservedLogs
	log *zap.Logger
}

func newCheckinFixture(t *testing.T, brokerURL string, key *ecdsa.PrivateKey) (*Checkin, *alertRecorder, *logSink) {
	t.Helper()
	if key == nil {
		key, _ = crypto.GenerateKey()
	}
	alerts := &alertRecorder{}
	core, obs := observer.New(zap.InfoLevel)
	c := NewCheckin(CheckinDeps{
		SignKey: key, OwnAppID: "provider-app", BrokerAppID: "the-broker",
		BrokerURL: brokerURL, PublicURL: "https://provider.example",
		Mock: true, Alerter: alerts, Now: time.Now,
		Log: zap.New(core), Timeout: 500 * time.Millisecond,
		RetryInterval: 40 * time.Millisecond, SteadyInterval: 240 * time.Millisecond,
		SilenceAfter: 150 * time.Millisecond,
	})
	return c, alerts, &logSink{obs: obs}
}

func TestCheckinSendsSignedUrl(t *testing.T) {
	cb := newCheckinBroker(t, nil)
	c, _, _ := newCheckinFixture(t, cb.srv.URL, cb.key)
	if ok := c.call(context.Background()); !ok {
		cb.mu.Lock()
		errs := append([]string(nil), cb.refuseErrs...)
		cb.mu.Unlock()
		t.Fatalf("the first check-in must succeed, broker refusals %v", errs)
	}
	calls := cb.calls()
	if len(calls) != 1 {
		t.Fatalf("one call, got %d", len(calls))
	}
	if calls[0].method != http.MethodPost || calls[0].path != "/v1/checkin" {
		t.Errorf("POST /v1/checkin, got %s %s", calls[0].method, calls[0].path)
	}
	if want := `{"url":"https://provider.example"}`; string(calls[0].body) != want {
		t.Errorf("body must be exactly %s, got %s", want, calls[0].body)
	}
	if cb.refused != 0 {
		t.Errorf("the stand-in broker must verify the signature, refusals %d", cb.refused)
	}
	st := c.State()
	if st.State != "pending" || st.Error != "" {
		t.Errorf("state after the first answer: %+v", st)
	}
}

func TestCheckinRetriesUntilFirst200ThenSteady(t *testing.T) {
	cb := newCheckinBroker(t, []checkinAnswer{
		{Status: 503, Body: ""},
		{Status: 503, Body: ""},
	})
	c, _, _ := newCheckinFixture(t, cb.srv.URL, cb.key)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	go c.Run(ctx)
	time.Sleep(200 * time.Millisecond)
	got := len(cb.calls())
	if got != 3 {
		t.Errorf("three calls by 200 ms (first, a minute again, a minute again), got %d at %v", got, time.Since(start))
	}
	time.Sleep(180 * time.Millisecond)
	got = len(cb.calls())
	if got != 4 {
		t.Errorf("the steady interval (240 ms) must run the fourth, got %d calls at %v", got, time.Since(start))
	}
}

func TestCheckinStateChangesAndPauseAlerts(t *testing.T) {
	cb := newCheckinBroker(t, []checkinAnswer{
		{Status: 200, Body: `{"app_id":"the-broker","state":"pending","note":"","code":""}`},
		{Status: 200, Body: `{"app_id":"the-broker","state":"listed","note":"","code":""}`},
		{Status: 200, Body: `{"app_id":"the-broker","state":"suspended","note":"the code is not approved","code":"x"}`},
		{Status: 200, Body: `{"app_id":"the-broker","state":"suspended","note":"the code is not approved","code":"x"}`},
		{Status: 200, Body: `{"app_id":"the-broker","state":"listed","note":"","code":""}`},
		{Status: 200, Body: `{"app_id":"the-broker","state":"suspended","note":"again","code":"x"}`},
	})
	c, alerts, _ := newCheckinFixture(t, cb.srv.URL, cb.key)
	for range 6 {
		c.call(context.Background())
	}
	if alerts.count(alert.Kind("provider_paused")) != 2 {
		t.Errorf("one pause alert per state change, got %d", alerts.count(alert.Kind("provider_paused")))
	}
	st := c.State()
	if st.State != "suspended" || st.Note != "again" {
		t.Errorf("final answer kept: %+v", st)
	}
}

func TestCheckinAnswerTable(t *testing.T) {
	t.Run("refused status", func(t *testing.T) {
		cb := newCheckinBroker(t, []checkinAnswer{{Status: 400, Body: ""}})
		c, _, _ := newCheckinFixture(t, cb.srv.URL, cb.key)
		c.call(context.Background())
		if got := c.State().Error; got != "the broker refused it: 400" {
			t.Errorf("error %q", got)
		}
	})
	t.Run("no answer", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		srv.Close()
		c, _, _ := newCheckinFixture(t, srv.URL, nil)
		c.call(context.Background())
		if got := c.State().Error; got != "the broker does not answer" {
			t.Errorf("error %q", got)
		}
	})
	t.Run("identity cannot be read", func(t *testing.T) {
		cb := newCheckinBroker(t, nil)
		c, _, _ := newCheckinFixture(t, cb.srv.URL, cb.key)
		c.deps.Mock = false
		c.deps.TLSPins = func(context.Context) ([]string, error) { return nil, context.DeadlineExceeded }
		c.call(context.Background())
		if got := c.State().Error; got != "the broker's identity cannot be read" {
			t.Errorf("error %q", got)
		}
	})
	t.Run("answer cannot be read", func(t *testing.T) {
		long, _ := json.Marshal(map[string]any{"app_id": "the-broker", "state": "listed", "note": strings.Repeat("n", 17*1024), "code": ""})
		for _, body := range []string{
			"not json",
			`{"app_id":"the-broker","state":"weird","note":"","code":""}`,
			`{"app_id":"the-broker","state":"listed"` + string(make([]byte, 17*1024)) + `}`,
			string(long),
		} {
			cb := newCheckinBroker(t, []checkinAnswer{{Status: 200, Body: body}})
			c, _, _ := newCheckinFixture(t, cb.srv.URL, cb.key)
			c.call(context.Background())
			if got := c.State().Error; got != "the answer cannot be read" {
				t.Errorf("body %.20q: error %q", body, got)
			}
		}
	})
	t.Run("note is cut and control characters removed", func(t *testing.T) {
		long := make([]byte, 300)
		for i := range long {
			long[i] = 'x'
		}
		copy(long, "a\x01b\x7fc")
		body, _ := json.Marshal(map[string]any{"app_id": "the-broker", "state": "pending", "note": string(long), "code": ""})
		cb := newCheckinBroker(t, []checkinAnswer{{Status: 200, Body: string(body)}})
		c, _, _ := newCheckinFixture(t, cb.srv.URL, cb.key)
		c.call(context.Background())
		st := c.State()
		if len(st.Note) != 200 {
			t.Errorf("note must be 200 characters, got %d", len(st.Note))
		}
		for _, ch := range st.Note {
			if ch < 0x20 || ch == 0x7f {
				t.Errorf("control character %d left in the note", ch)
			}
		}
	})
	t.Run("failure keeps the last answer", func(t *testing.T) {
		cb := newCheckinBroker(t, []checkinAnswer{
			{Status: 200, Body: `{"app_id":"the-broker","state":"listed","note":"welcome","code":""}`},
			{Status: 503, Body: ""},
		})
		c, _, _ := newCheckinFixture(t, cb.srv.URL, cb.key)
		c.call(context.Background())
		first := c.State()
		c.call(context.Background())
		second := c.State()
		if second.State != "listed" || second.Note != "welcome" || second.At != first.At {
			t.Errorf("a failure must keep the last answer: %+v then %+v", first, second)
		}
		if second.Error != "the broker refused it: 503" {
			t.Errorf("error %q", second.Error)
		}
	})
	t.Run("state empty before the first answer", func(t *testing.T) {
		c, _, _ := newCheckinFixture(t, "http://unused.invalid", nil)
		if st := c.State(); st.State != "" || st.Note != "" || st.At != 0 {
			t.Errorf("zero state expected, got %+v", st)
		}
	})
}

func TestCheckinHangingBrokerDoesNotDelayUsageReport(t *testing.T) {
	cb := newCheckinBroker(t, []checkinAnswer{{Status: 200, Hang: true}, {Status: 200, Hang: true}})
	c, _, _ := newCheckinFixture(t, cb.srv.URL, cb.key)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	callDone := make(chan struct{})
	callStart := time.Now()
	go func() { c.call(context.Background()); close(callDone) }()
	select {
	case <-callDone:
		if time.Since(callStart) > time.Second {
			t.Errorf("one check-in must give up after its own timeout, took %v", time.Since(callStart))
		}
	case <-time.After(3 * time.Second):
		t.Error("the check-in call did not give up while the broker hangs")
	}
	f := newReporterFixture(t, cb.srv.URL)
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", f.clock.t, 60, false)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- f.reporter.ReportOnce(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the usage report went out: %v", err)
		}
		if time.Since(start) > time.Second {
			t.Errorf("the usage report was delayed by the hanging check-in: %v", time.Since(start))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the hanging check-in delayed the usage report")
	}
}

func TestCheckinEndsWithContext(t *testing.T) {
	cb := newCheckinBroker(t, nil)
	c, _, _ := newCheckinFixture(t, cb.srv.URL, cb.key)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("Run did not end with the context")
	}
}

func (cb *checkinBroker) setFallback(answer checkinAnswer) {
	cb.mu.Lock()
	cb.fallback = answer
	cb.mu.Unlock()
}

func TestCheckinSilenceAlert(t *testing.T) {
	cb := newCheckinBroker(t, []checkinAnswer{{Status: 503, Body: ""}})
	cb.setFallback(checkinAnswer{Status: 503, Body: ""})
	c, alerts, _ := newCheckinFixture(t, cb.srv.URL, cb.key)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	time.Sleep(600 * time.Millisecond)
	if got := alerts.count(alert.Kind("provider_paused")); got != 1 {
		t.Errorf("an hour of silence must alert once, got %d", got)
	}
	cb.setFallback(checkinAnswer{Status: 200, Body: `{"app_id":"the-broker","state":"listed","note":"","code":""}`})
	time.Sleep(100 * time.Millisecond)
	cb.setFallback(checkinAnswer{Status: 503, Body: ""})
	time.Sleep(600 * time.Millisecond)
	if got := alerts.count(alert.Kind("provider_paused")); got != 2 {
		t.Errorf("a second silent hour after a good check-in must alert again, got %d", got)
	}
}

func TestCheckinLogsOncePerChange(t *testing.T) {
	cb := newCheckinBroker(t, []checkinAnswer{
		{Status: 200, Body: `{"app_id":"the-broker","state":"pending","note":"","code":""}`},
		{Status: 200, Body: `{"app_id":"the-broker","state":"pending","note":"","code":""}`},
		{Status: 200, Body: `{"app_id":"the-broker","state":"listed","note":"","code":""}`},
		{Status: 503, Body: ""},
		{Status: 503, Body: ""},
		{Status: 200, Body: `{"app_id":"the-broker","state":"listed","note":"","code":""}`},
	})
	c, _, logs := newCheckinFixture(t, cb.srv.URL, cb.key)
	for range 6 {
		c.call(context.Background())
	}
	n := logs.obs.FilterMessage("acctusage: check-in changed").Len()
	if n != 4 {
		t.Errorf("one log line per state or error change (pending, listed, failure, recovered), got %d", n)
	}
}
