package acctusage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

type capturedReport struct {
	method string
	path   string
	body   []byte
	hdr    http.Header
}

type fakeBroker struct {
	mu       sync.Mutex
	reports  []capturedReport
	status   int
	response string
	srv      *httptest.Server
}

func newFakeBroker(t *testing.T) *fakeBroker {
	fb := &fakeBroker{status: http.StatusOK, response: `{"sandboxes":{}}`}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/usage", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fb.mu.Lock()
		fb.reports = append(fb.reports, capturedReport{r.Method, r.URL.Path, body, r.Header.Clone()})
		status, response := fb.status, fb.response
		fb.mu.Unlock()
		w.WriteHeader(status)
		w.Write([]byte(response)) //nolint:errcheck
	})
	fb.srv = httptest.NewServer(mux)
	t.Cleanup(fb.srv.Close)
	return fb
}

func (fb *fakeBroker) calls() []capturedReport {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return append([]capturedReport(nil), fb.reports...)
}

type stopRecorder struct {
	mu    sync.Mutex
	calls []string
}

func (s *stopRecorder) queueStop(_ context.Context, sandboxID, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, sandboxID+"|"+reason)
	return nil
}

func (s *stopRecorder) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

type reporterFixture struct {
	mr       *miniredis.Miniredis
	ledger   *Ledger
	lister   *scriptedLister
	clock    *fakeClock
	stops    *stopRecorder
	reporter *Reporter
}

func newReporterFixture(t *testing.T, brokerURL string) *reporterFixture {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	key, _ := crypto.GenerateKey()
	f := &reporterFixture{
		mr:     mr,
		ledger: NewLedger(rdb),
		lister: &scriptedLister{},
		clock:  &fakeClock{t: anchor},
		stops:  &stopRecorder{},
	}
	f.reporter = NewReporter(ReporterDeps{
		Ledger: f.ledger, Lister: f.lister, SignKey: key,
		OwnAppID: "provider-app", BrokerAppID: "the-broker", BrokerURL: brokerURL,
		MaxStaleSecs: 600, QueueStop: f.stops.queueStop, Mock: true,
		Now: func() time.Time { return time.Unix(f.clock.t, 0) }, Log: zap.NewNop(),
	})
	return f
}

func seededWindow(sid string, start int64, run int, closed bool) Window {
	return Window{SandboxID: sid, OrderID: "o-" + sid, AccountID: "acc-1", CPU: 2, MemGB: 4, DiskGB: 10,
		Start: start, RunSecs: run, Present: true, Closed: closed}
}

func TestReportBodyByteForByte(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	w := seededWindow("sb-1", anchor, 60, false)
	if err := f.ledger.AddWindow(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 120

	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := fb.calls()
	if len(calls) != 1 {
		t.Fatalf("one report per window, got %d", len(calls))
	}
	want := fmt.Sprintf(`{"window_start":%d,"window_end":%d,"items":[{"sandbox_id":"sb-1","order_id":"o-sb-1","account_id":"acc-1","cpu":2,"mem_gb":4,"disk_gb":10,"run_secs":60,"present":true,"closed":false}]}`, anchor, anchor+60)
	if string(calls[0].body) != want {
		t.Errorf("report body:\n got %s\nwant %s", calls[0].body, want)
	}
	if calls[0].method != http.MethodPost || calls[0].path != "/v1/usage" {
		t.Errorf("request line: %s %s", calls[0].method, calls[0].path)
	}
	if calls[0].hdr.Get(appauth.AppIDHeader) != "provider-app" {
		t.Errorf("X-App-Id: %q", calls[0].hdr.Get(appauth.AppIDHeader))
	}
}

func TestReportRepeatAfterLostAnswerSameBytes(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 45, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 120

	fb.mu.Lock()
	fb.status = http.StatusInternalServerError
	fb.mu.Unlock()
	if err := f.reporter.ReportOnce(context.Background()); err == nil {
		t.Fatal("failed report must return an error")
	}
	ws, err := f.ledger.QueuedWindows(context.Background(), 0, anchor+60)
	if err != nil || len(ws) != 1 {
		t.Fatalf("failed report must leave the window queued: %v %+v", err, ws)
	}

	fb.mu.Lock()
	fb.status = http.StatusOK
	fb.mu.Unlock()
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := fb.calls()
	if len(calls) != 2 {
		t.Fatalf("want the retried report, got %d", len(calls))
	}
	if string(calls[0].body) != string(calls[1].body) {
		t.Errorf("repeat after a lost answer changed the bytes:\n%s\n%s", calls[0].body, calls[1].body)
	}
	ws, err = f.ledger.QueuedWindows(context.Background(), 0, anchor+60)
	if err != nil || len(ws) != 0 {
		t.Errorf("successful report must clear the queue: %v %+v", err, ws)
	}
}

func TestReportOldestFirstOneRequestPerWindow(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	for _, start := range []int64{anchor, anchor + 60, anchor + 120} {
		if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", start, 60, false)); err != nil {
			t.Fatal(err)
		}
		if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-2", start, 30, false)); err != nil {
			t.Fatal(err)
		}
	}
	f.clock.t = anchor + 240

	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := fb.calls()
	if len(calls) != 3 {
		t.Fatalf("one request per window, got %d", len(calls))
	}
	for i, wantStart := range []int64{anchor, anchor + 60, anchor + 120} {
		var body map[string]any
		if err := json.Unmarshal(calls[i].body, &body); err != nil {
			t.Fatal(err)
		}
		if int64(body["window_start"].(float64)) != wantStart {
			t.Errorf("report %d out of order: %v", i, body["window_start"])
		}
		items := body["items"].([]any)
		if len(items) != 2 {
			t.Errorf("window %d must carry one item per record, got %d", i, len(items))
		}
	}
}

func TestStopVerdictStopsOnlyThatSandbox(t *testing.T) {
	fb := newFakeBroker(t)
	fb.mu.Lock()
	fb.response = `{"sandboxes":{"sb-1":{"verdict":"stop","reason":"unknown_order"},"sb-2":{"verdict":"continue"}}}`
	fb.mu.Unlock()
	f := newReporterFixture(t, fb.srv.URL)
	f.lister.frames = [][]daytona.Sandbox{{acct("sb-1", "started"), acct("sb-2", "started")}}
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-2", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 120

	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	stops := f.stops.snapshot()
	if len(stops) != 1 || stops[0] != "sb-1|unknown_order" {
		t.Errorf("only the stop-verdict sandbox may be stopped, got %v", stops)
	}
}

func TestStaleSweepOnlyAccountStartedOncePerEpisode(t *testing.T) {
	fb := newFakeBroker(t)
	fb.mu.Lock()
	fb.status = http.StatusInternalServerError
	fb.mu.Unlock()
	f := newReporterFixture(t, fb.srv.URL)
	f.lister.frames = [][]daytona.Sandbox{{
		acct("sb-acct1", "started"),
		acct("sb-acct2", "stopped"),
		{ID: "sb-chain", State: "started", Labels: map[string]string{"daytona-owner": "0xW"}},
	}}
	if err := f.ledger.MarkReportOK(context.Background(), anchor); err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-acct1", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 601

	for i := 0; i < 2; i++ {
		if err := f.reporter.ReportOnce(context.Background()); err == nil {
			t.Fatal("a failing broker must fail the report cycle")
		}
	}
	stops := f.stops.snapshot()
	if len(stops) != 1 || stops[0] != "sb-acct1|broker_unreachable" {
		t.Fatalf("one stop per stale episode, only for started account sandboxes, got %v", stops)
	}
}

func TestReportRequiresPinsOutsideMockMode(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	f.reporter.deps.Mock = false
	f.reporter.deps.TLSPins = nil
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 120

	if err := f.reporter.ReportOnce(context.Background()); err == nil {
		t.Fatal("a report without the broker's pinned TLS keys must not be sent")
	}
	if calls := fb.calls(); len(calls) != 0 {
		t.Fatalf("no request may leave without pins, saw %d", len(calls))
	}
	ws, err := f.ledger.QueuedWindows(context.Background(), 0, anchor+60)
	if err != nil || len(ws) != 1 {
		t.Errorf("the window must stay queued, got %v %v", err, ws)
	}
}

func TestReportMockModeUsesPlainClient(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 120
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatalf("mock mode must allow a plain http client: %v", err)
	}
	if calls := fb.calls(); len(calls) != 1 {
		t.Fatalf("mock mode must send the report, got %d calls", len(calls))
	}
}

func TestReportRefused4xxMovedAside(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	alerter := &recordingAlerter{}
	f.reporter.deps.Alerter = alerter
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	fb.status = http.StatusBadRequest
	fb.mu.Unlock()
	f.clock.t = anchor + 60

	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatalf("a 4xx refusal must not fail the cycle or block later windows: %v", err)
	}
	if _, err := f.ledger.Window(context.Background(), "sb-1", anchor); err != nil {
		t.Error("a refused window must be kept for 6h")
	}
	if ws, err := f.ledger.QueuedWindows(context.Background(), 0, anchor); err != nil || len(ws) != 0 {
		t.Errorf("a refused window must leave the queue, got %v %v", err, ws)
	}
	if got := alerter.snapshot(); len(got) != 1 {
		t.Errorf("a 4xx refusal must alert exactly once, got %v", got)
	}

	fb.mu.Lock()
	fb.status = http.StatusOK
	fb.mu.Unlock()
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-2", anchor+60, 30, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 120
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := fb.calls()
	if len(calls) != 2 {
		t.Fatalf("the newer window must be sent after a 4xx refusal, got %d calls", len(calls))
	}
	var body map[string]any
	if err := json.Unmarshal(calls[1].body, &body); err != nil {
		t.Fatal(err)
	}
	if int64(body["window_start"].(float64)) != anchor+60 {
		t.Errorf("the second report must carry only the newer window: %v", body["window_start"])
	}
	if _, err := f.ledger.Window(context.Background(), "sb-2", anchor+60); err == nil {
		t.Error("the second window must be acknowledged and removed")
	}
	if _, err := f.ledger.Window(context.Background(), "sb-1", anchor); err != nil {
		t.Error("the refused window must still be kept aside")
	}
}

func TestAckedWindowLeavesRedis(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	w := seededWindow("sb-1", anchor, 60, false)
	if err := f.ledger.AddWindow(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 60

	mr := f.mr
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ledger.Window(context.Background(), "sb-1", anchor); err == nil {
		t.Error("an acknowledged window must leave its key behind")
	}
	if keys := func() []string {
		k := mr.Keys()
		var out []string
		for _, key := range k {
			if strings.HasPrefix(key, "acct:win:") {
				out = append(out, key)
			}
		}
		return out
	}(); len(keys) != 0 {
		t.Errorf("acknowledged windows must leave no keys, found %v", keys)
	}
	if members, _ := f.ledger.rdb.ZCard(context.Background(), windowIndexKey).Result(); members != 0 {
		t.Errorf("acknowledged windows must leave the index, %d members left", members)
	}
	if members, _ := f.ledger.rdb.ZCard(context.Background(), windowQueueKey).Result(); members != 0 {
		t.Errorf("acknowledged windows must leave the queue, %d members left", members)
	}
}

func TestReportAtSevenHoursNoAlertWhenSentNothingQueued(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	alerter := &recordingAlerter{}
	sampler := NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 60
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 7*3600
	if err := sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := alerter.snapshot(); len(got) != 0 {
		t.Errorf("a report that was sent and acknowledged must not raise a dropped alert 7h later, got %v", got)
	}
}

func TestUnsentWindowAtSevenHoursAlertsOnce(t *testing.T) {
	f := newReporterFixture(t, "http://unused")
	alerter := &recordingAlerter{}
	sampler := NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	f.lister.frames = [][]daytona.Sandbox{{}}
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 7*3600
	for i := 0; i < 2; i++ {
		if err := sampler.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	got := alerter.snapshot()
	if len(got) != 1 {
		t.Fatalf("a window still queued at 7h must raise exactly one drop alert, got %v", got)
	}
}

func TestReporterRetiresRecordAfterClosedWindowAck(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	rec := seeded("sb-gone")
	rec.Closed = true
	if err := f.ledger.Create(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-gone", anchor, 30, true)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 60

	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), nil).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ledger.Get(context.Background(), "sb-gone"); err == nil {
		t.Error("a record whose closed window was acknowledged must be retired")
	}
}

func TestStaleMissingLastOKCountsProcessStart(t *testing.T) {
	f := newReporterFixture(t, "http://unused")
	if f.reporter.startedAt != anchor {
		t.Fatalf("the reporter must remember its process start, got %d", f.reporter.startedAt)
	}
	f.clock.t = anchor
	if Stale(0, 700, 600, 1000) {
		t.Error("a fresh process inside its first ACCOUNT_MAX_STALE_SECS must not be stale")
	}
	if Stale(0, 0, 600, 601) {
		t.Error("with neither a last ok nor a first start the provider must not read as past the limit")
	}
	if !Stale(0, 700, 600, 1301) {
		t.Error("a missing last_ok past the first start plus the limit must count as stale")
	}
	if !Stale(400, 0, 600, 1001) {
		t.Error("an old last_ok past the limit must count as stale")
	}
	if Stale(400, 0, 600, 1000) {
		t.Error("a fresh last_ok must not be stale")
	}
	if Stale(1000, 0, 0, 99999) {
		t.Error("a disabled stale rule must never be stale")
	}

	if f.reporter.Stale(context.Background()) {
		t.Error("a fresh process with no last_ok must not be stale inside the grace window")
	}
	f.clock.t = anchor + 601
	if !f.reporter.Stale(context.Background()) {
		t.Error("past its grace window with no last_ok the provider must be stale")
	}
	if err := f.ledger.MarkReportOK(context.Background(), anchor+601); err != nil {
		t.Fatal(err)
	}
	if f.reporter.Stale(context.Background()) {
		t.Error("a fresh last_ok must clear staleness")
	}
}

func TestReportHeartbeatEveryWindow(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	f.lister.frames = [][]daytona.Sandbox{{}}
	f.clock.t = anchor + 60
	for i := 0; i < 15; i++ {
		if err := f.reporter.ReportOnce(context.Background()); err != nil {
			t.Fatalf("heartbeat %d: %v", i, err)
		}
		if f.reporter.Stale(context.Background()) {
			t.Fatalf("a reachable broker with no account sandbox must never go stale (minute %d)", i)
		}
		f.clock.t += 60
	}
	calls := fb.calls()
	if len(calls) != 15 {
		t.Fatalf("one heartbeat per minute, got %d", len(calls))
	}
	for i, c := range calls {
		var body map[string]any
		if err := json.Unmarshal(c.body, &body); err != nil {
			t.Fatal(err)
		}
		at := anchor + 60 + int64(i)*60
		want := at - at%60 - 120
		if int64(body["window_start"].(float64)) != want {
			t.Errorf("heartbeat %d window_start: %v", i, body["window_start"])
		}
		items, ok := body["items"].([]any)
		if !ok || len(items) != 0 {
			t.Errorf("heartbeat %d must carry an empty items list, got %v", i, body["items"])
		}
	}

	fb.mu.Lock()
	fb.status = http.StatusInternalServerError
	fb.mu.Unlock()
	for i := 0; i < 11; i++ {
		f.reporter.ReportOnce(context.Background()) //nolint:errcheck
		f.clock.t += 60
	}
	if !f.reporter.Stale(context.Background()) {
		t.Fatal("an unreachable broker must go stale at the limit")
	}

	fb.mu.Lock()
	fb.status = http.StatusOK
	fb.mu.Unlock()
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.reporter.Stale(context.Background()) {
		t.Fatal("the first successful report must clear staleness")
	}
}

func TestVerdictActsOnlyOnReportedAccountSandboxes(t *testing.T) {
	fb := newFakeBroker(t)
	fb.mu.Lock()
	fb.response = `{"sandboxes":{"sb-acct1":{"verdict":"continue"},"sb-chain":{"verdict":"stop","reason":"unknown_order"},"sb-ghost":{"verdict":"stop","reason":"unknown_order"}}}`
	fb.mu.Unlock()
	f := newReporterFixture(t, fb.srv.URL)
	f.lister.frames = [][]daytona.Sandbox{{
		acct("sb-acct1", "started"),
		{ID: "sb-chain", State: "started", Labels: map[string]string{"daytona-owner": "0xW"}},
	}}
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-acct1", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 120

	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if stops := f.stops.snapshot(); len(stops) != 0 {
		t.Fatalf("a chain sandbox or an unreported id must not be stopped, got %v", stops)
	}

	fb.mu.Lock()
	fb.response = `{"sandboxes":{"sb-acct1":{"verdict":"stop","reason":"unknown_order"}}}`
	fb.mu.Unlock()
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-acct1", anchor+60, 60, false)); err != nil {
		t.Fatal(err)
	}
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	stops := f.stops.snapshot()
	if len(stops) != 1 || stops[0] != "sb-acct1|unknown_order" {
		t.Fatalf("a reported account sandbox with a stop verdict must be stopped, got %v", stops)
	}
}

func TestStaleRuleStopsAndClears(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	f.lister.frames = [][]daytona.Sandbox{{acct("sb-1", "started"), acct("sb-2", "stopped")}}
	if err := f.ledger.MarkReportOK(context.Background(), anchor); err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	fb.status = http.StatusInternalServerError
	fb.mu.Unlock()
	f.clock.t = anchor + 601

	if err := f.reporter.ReportOnce(context.Background()); err == nil {
		t.Fatal("a failing broker must fail the report cycle")
	}
	if !f.reporter.Stale(context.Background()) {
		t.Error("the staleness gate must be set while no report has succeeded")
	}
	stops := f.stops.snapshot()
	if len(stops) != 1 || stops[0] != "sb-1|broker_unreachable" {
		t.Fatalf("stale rule must stop every started account sandbox, got %v", stops)
	}

	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-2", anchor+60, 60, false)); err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	fb.status = http.StatusOK
	fb.mu.Unlock()
	f.clock.t = anchor + 610
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.reporter.Stale(context.Background()) {
		t.Error("the next successful report must clear the staleness gate")
	}
	stops = f.stops.snapshot()
	if len(stops) != 1 {
		t.Errorf("a recovered broker must not stop anything more, got %v", stops)
	}
	ws, err := f.ledger.QueuedWindows(context.Background(), 0, anchor+560)
	if err != nil || len(ws) != 0 {
		t.Errorf("queued windows must be drained, got %v %v", err, ws)
	}
}

func TestStaleSweepRunsWhenTheHTTPClientFails(t *testing.T) {
	f := newReporterFixture(t, "http://unused")
	f.reporter.deps.Mock = false
	f.reporter.deps.TLSPins = nil
	f.lister.frames = [][]daytona.Sandbox{{
		acct("sb-acct", "started"),
		{ID: "sb-chain", State: "started", Labels: map[string]string{"daytona-owner": "0xW"}},
	}}
	if err := f.ledger.MarkReportOK(context.Background(), anchor); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 601

	if err := f.reporter.ReportOnce(context.Background()); err == nil {
		t.Fatal("a report without pinned TLS keys must fail")
	}
	stops := f.stops.snapshot()
	if len(stops) != 1 || stops[0] != "sb-acct|broker_unreachable" {
		t.Fatalf("the stale rule must run on every tick, stopping started account sandboxes, got %v", stops)
	}
}

func TestReport401RetriesEveryWindowInOrder(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	for i := 0; i < 3; i++ {
		if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor+int64(i)*60, 60, i == 2)); err != nil {
			t.Fatal(err)
		}
	}
	fb.mu.Lock()
	fb.status = http.StatusUnauthorized
	fb.mu.Unlock()
	f.clock.t = anchor + 240
	if err := f.reporter.ReportOnce(context.Background()); err == nil {
		t.Fatal("a 401 must fail the cycle and be retried")
	}
	ws, err := f.ledger.QueuedWindows(context.Background(), 0, anchor+240)
	if err != nil || len(ws) != 3 {
		t.Fatalf("a 401 must leave every window queued for retry, got %v %+v", err, ws)
	}

	fb.mu.Lock()
	fb.status = http.StatusOK
	fb.mu.Unlock()
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := fb.calls()
	if len(calls) != 4 {
		t.Fatalf("the refused attempt plus the retry must deliver every window, got %d calls", len(calls))
	}
	for i, c := range calls[1:] {
		var body map[string]any
		if err := json.Unmarshal(c.body, &body); err != nil {
			t.Fatal(err)
		}
		if int64(body["window_start"].(float64)) != anchor+int64(i)*60 {
			t.Errorf("window %d out of order: %v", i, body["window_start"])
		}
	}
}

func TestReport400RetiresClosedRecordMovedAside(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	rec := seeded("sb-gone")
	rec.Closed = true
	if err := f.ledger.Create(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-gone", anchor, 30, true)); err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	fb.status = http.StatusBadRequest
	fb.mu.Unlock()
	f.clock.t = anchor + 60

	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ledger.Window(context.Background(), "sb-gone", anchor); err != nil {
		t.Error("a set-aside window must be kept 6h")
	}
	if err := NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), nil).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ledger.Get(context.Background(), "sb-gone"); err == nil {
		t.Error("a closed record whose last window was moved aside must still be retired")
	}
}

func TestARefusedCloseIsStatedOnceMoreAndThenGivenUp(t *testing.T) {
	f := newReporterFixture(t, "http://unused")
	alerter := &recordingAlerter{}
	sampler := NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	if err := f.ledger.Create(context.Background(), seeded("sb-gone")); err != nil {
		t.Fatal(err)
	}
	sampler.Lookup = goneGetter
	f.lister.frames = [][]daytona.Sandbox{{}}
	f.clock.t = anchor
	if err := sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	first, err := f.ledger.QueuedWindows(context.Background(), 0, anchor)
	if err != nil || len(first) != 1 || !first[0].Closed {
		t.Fatalf("the vanished sandbox must be closed, got %+v %v", first, err)
	}
	if err := f.ledger.SettleAside(context.Background(), first[0]); err != nil {
		t.Fatal(err)
	}
	const later = anchor + 7*3600
	f.clock.t = later
	if err := sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	ws, err := f.ledger.QueuedWindows(context.Background(), 0, later)
	if err != nil || len(ws) != 1 || ws[0].Start != later || !ws[0].Closed || ws[0].Present || ws[0].RunSecs != 0 {
		t.Fatalf("a refused close must be stated once more in the current minute with nothing to bill, got %+v %v", ws, err)
	}
	if err := f.ledger.SettleAside(context.Background(), ws[0]); err != nil {
		t.Fatal(err)
	}
	f.clock.t = later + 15
	if err := sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := alerter.snapshot()
	found := false
	for _, k := range got {
		if k == "acctusage_windows_dropped" {
			found = true
		}
	}
	if !found {
		t.Errorf("an expired set-aside window must raise the dropped-windows alert, got %v", got)
	}
	if _, err := f.ledger.Get(context.Background(), "sb-gone"); err == nil {
		t.Error("a close refused twice must be given up")
	}
}

type failingLister struct{}

func (failingLister) ListSandboxes(context.Context) ([]daytona.Sandbox, error) {
	return nil, errors.New("daytona list failed")
}

func TestReportNotAckedWhenSandboxListFails(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	f.reporter.deps.Lister = failingLister{}
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 60

	if err := f.reporter.ReportOnce(context.Background()); err == nil {
		t.Fatal("a cycle whose verdicts could not be applied must fail")
	}
	if calls := fb.calls(); len(calls) != 0 {
		t.Fatalf("a report whose verdicts could not be applied must not be sent or acknowledged, saw %d", len(calls))
	}
	ws, err := f.ledger.QueuedWindows(context.Background(), 0, anchor)
	if err != nil || len(ws) != 1 {
		t.Errorf("the window must stay queued, got %v %+v", err, ws)
	}
	if last, _ := f.ledger.LastReportOK(context.Background()); last != 0 {
		t.Errorf("no report may be acknowledged while the sandbox list fails, got last_ok %d", last)
	}
}

func TestReporterReusesOneTransportPerPinSet(t *testing.T) {
	f := newReporterFixture(t, "https://unused")
	f.reporter.deps.Mock = false
	_, pinA := selfSignedCert(t, "a")
	_, pinB := selfSignedCert(t, "b")
	_, pinC := selfSignedCert(t, "c")
	f.reporter.deps.TLSPins = func(context.Context) ([]string, error) { return []string{pinA, pinB}, nil }
	c1, err := f.reporter.httpClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c2, err := f.reporter.httpClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c1 != c2 {
		t.Error("the same pins must reuse one HTTP client and transport")
	}
	f.reporter.deps.TLSPins = func(context.Context) ([]string, error) { return []string{pinC}, nil }
	c3, err := f.reporter.httpClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c3 == c1 {
		t.Error("a pin change must rebuild the client")
	}
}

func TestReporterFirstStartSurvivesRestart(t *testing.T) {
	f := newReporterFixture(t, "http://unused")
	f.clock.t = anchor
	f.clock.t = anchor + 400
	restarted := NewReporter(f.reporter.deps)
	if restarted.Stale(context.Background()) {
		t.Error("inside the grace window a restart must not be stale")
	}
	f.clock.t = anchor + 601
	if !restarted.Stale(context.Background()) {
		t.Error("a crash loop with no successful report must go stale at the limit counted from the first start")
	}
}
