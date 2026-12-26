package acctbroker

import (
	"context"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"net/http"
)

func TestAnOldDatabaseGetsItsChargesOnce(t *testing.T) {
	path, s := k1OpenStore(t)
	old := k1Now - 40*86400
	k1InsertWindow(t, s, "prov-1", "sbx-sent", "acc-1", old, k1Settled, [][2]int64{{400, 300}}, false)
	k1InsertWindow(t, s, "prov-1", "sbx-refused", "acc-1", old, k1Refused, [][2]int64{{70, 60}}, false)
	k1InsertWindow(t, s, "prov-1", "sbx-unsent", "acc-1", old, k1Pending, [][2]int64{{9, 8}}, false)
	for _, stmt := range []string{`DROP TABLE usage_days`, `ALTER TABLE usage_windows DROP COLUMN charged`} {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	reopen := func() {
		t.Helper()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		var err error
		if s, err = OpenSQLite(path); err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(); err != nil {
			t.Fatalf("the database does not open: %v", err)
		}
	}
	reopen()
	t.Cleanup(func() { s.Close() })
	if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE charged=1 AND sandbox_id='sbx-sent'`); got != 1 {
		t.Fatal("a minute that was charged before the update does not count as charged")
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE charged=1`); got != 1 {
		t.Fatalf("%d minutes count as charged, only one was", got)
	}
	k1InsertWindow(t, s, "prov-1", "sbx-marker", "acc-1", k1Now-60, k1Settled, [][2]int64{{1, 1}}, false)
	if _, err := s.db.Exec(`UPDATE usage_windows SET charged=0 WHERE sandbox_id='sbx-marker'`); err != nil {
		t.Fatal(err)
	}
	reopen()
	if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE charged=1 AND sandbox_id='sbx-marker'`); got != 0 {
		t.Fatal("every start goes through the whole history again")
	}
	if _, err := s.CleanOldRows(context.Background(), 30, k1Now); err != nil {
		t.Fatal(err)
	}
	var tt k1Totals
	if err := s.db.QueryRow(`SELECT minutes, account_micros, provider_micros FROM usage_days`).Scan(&tt.minutes, &tt.accountMicros, &tt.providerMicros); err != nil {
		t.Fatal(err)
	}
	if tt != (k1Totals{1, 400, 300}) {
		t.Fatalf("the day holds %+v, want the one charged minute", tt)
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE sandbox_id='sbx-unsent'`); got != 1 {
		t.Fatal("a minute that is still to be charged was deleted")
	}
}

func TestL1EChargesWaitingAlertAtMostOnceAnHour(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	defer zap.ReplaceGlobals(zap.New(core))()
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	svc := l1Service(clock)
	alerter := &l1Alerter{}
	store, br := l1Broker(t, []string{"acc-1", "acc-2"}, svc, alerter, clock)
	arrived := now
	l1ReportMinute(t, br, now-2100, "acc-1", "acc-2") // a provider that was cut off hands in what is older than a quarter of an hour
	svc.fail["acc-1"] = true
	svc.fail["acc-2"] = true
	if err := br.DrainOutbox(context.Background(), 100); err == nil {
		t.Fatal("the drain should surface the injected failure")
	}
	if got := alerter.ofKind(alert.Kind("account_charges_waiting")); len(got) != 0 {
		t.Fatalf("charges that came in just now are said to have waited: %+v", got)
	}
	now += 16 * 60
	if err := br.DrainOutbox(context.Background(), 100); err == nil {
		t.Fatal("the drain should surface the injected failure")
	}
	logLines := logs.FilterMessage("usage minutes have waited for the account service for more than a quarter of an hour").All()
	if len(logLines) != 1 {
		t.Fatalf("the waiting charges were logged %d times, want 1", len(logLines))
	}
	logLine := logLines[0].ContextMap()
	if logLine["accounts"] != int64(2) || logLine["minutes"] != int64(2) || logLine["waiting_since"] != arrived {
		t.Fatalf("the log line = %v, want accounts=2 minutes=2 waiting_since=%d", logLine, arrived)
	}
	const waiting = alert.Kind("account_charges_waiting")
	entries := alerter.ofKind(waiting)
	if len(entries) != 1 {
		t.Fatalf("charges-waiting alerts = %d, want 1", len(entries))
	}
	e := entries[0]
	if e.Severity != alert.SeverityCritical {
		t.Fatalf("severity = %s, want critical", e.Severity)
	}
	if e.Details["accounts"] != int64(2) || e.Details["minutes"] != int64(2) || e.Details["waiting_since"] != arrived {
		t.Fatalf("alert details = %v, want accounts=2 minutes=2 waiting_since=%d", e.Details, arrived)
	}
	if err := br.DrainOutbox(context.Background(), 100); err == nil {
		t.Fatal("the drain should surface the injected failure")
	}
	if got := len(alerter.ofKind(waiting)); got != 1 {
		t.Fatalf("a second alert inside the hour: %d alerts", got)
	}
	now += 3601
	if err := br.DrainOutbox(context.Background(), 100); err == nil {
		t.Fatal("the drain should surface the injected failure")
	}
	if got := len(alerter.ofKind(waiting)); got != 2 {
		t.Fatalf("after an hour the alert should fire again: %d alerts", got)
	}
	second := alerter.ofKind(waiting)[1]
	if second.Details["waiting_since"] != arrived {
		t.Fatalf("the second alert says %v, want %d", second.Details["waiting_since"], arrived)
	}
	svc.fail["acc-1"] = false
	svc.fail["acc-2"] = false
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := l1Pending(t, store, "acc-1") + l1Pending(t, store, "acc-2"); got != 0 {
		t.Fatalf("backlog after recovery = %d", got)
	}
	now += 7200
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := len(alerter.ofKind(waiting)); got != 2 {
		t.Fatalf("an alert fired with everything sent: %d alerts", got)
	}
}

func TestM3TheSizeOfTheNextCall(t *testing.T) {
	for _, c := range []struct {
		name   string
		before int
		items  int
		took   time.Duration
		end    callEnd
		want   int
	}{
		{"a full call that fails", 0, 200, time.Second, callFailed, 100},
		{"one item that fails", 1, 1, time.Second, callFailed, 1},
		{"a full call that is answered", 0, 200, 14 * time.Second, callAnswered, 0},
		{"as many as fit into 7.5 s", 3, 3, 240 * time.Millisecond, callAnswered, 93},
		{"all fit into 7.5 s", 3, 3, 100 * time.Millisecond, callAnswered, 0},
		{"a quarter more", 40, 40, 11 * time.Second, callAnswered, 50},
		{"small ones grow too", 4, 4, 11 * time.Second, callAnswered, 7},
		{"a quarter more would take too long", 120, 120, 12 * time.Second, callAnswered, 123},
		{"an account with little to send keeps its size", 100, 3, 3 * time.Second, callAnswered, 100},
		{"an answer in part is an answer", 40, 40, 11 * time.Second, callAnsweredInPart, 50},
	} {
		br := &Broker{reportTurns: map[string]reportTurn{"acc": {maxItems: c.before}}}
		br.noteCall(&waitingAccount{id: "acc"}, c.items, c.took, c.end)
		if got := br.reportTurns["acc"].maxItems; got != c.want {
			t.Errorf("%s: the next call has at most %d items, want %d", c.name, got, c.want)
		}
	}
}

func TestR4RoutingHourlyFigureEqualsSixtyBilledWindows(t *testing.T) {
	rate := appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 1000}
	billed := int64(0)
	for i := 0; i < 60; i++ {
		cq, mq, dq := appauth.WindowQuantities(2, 4, 10, 60, true)
		billed += appauth.Amount(cq, rate.CPUKSecMicros) + appauth.Amount(mq, rate.MemGBKSecMicros) + appauth.Amount(dq, rate.DiskGBKMinMicros)
	}
	score := hourlyScore(2, 4, 10, rate)
	if score != billed {
		t.Fatalf("routing hourly score = %d, want the sum of 60 billed windows = %d", score, billed)
	}
	_ = time.Second
}

func TestR7bClosedOrderBillsNoRunSecondsPastTheClose(t *testing.T) {
	now := int64(1800000000)
	f, sbx, orderID := closingWindowFixture(t, now-270)
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["window_start"] = now - 300
		body["window_end"] = now - 240
		body["items"] = []map[string]any{{"sandbox_id": sbx, "order_id": orderID, "account_id": "acc-1",
			"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false}}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers[sbx].Verdict != "continue" {
		t.Fatalf("answer = %+v", answers[sbx])
	}
	for _, it := range items {
		if it.SKU == "cpu" {
			if it.QuantityMicros != 2*30*1000 {
				t.Fatalf("cpu billed quantity %d, want the 30 seconds before the close %d", it.QuantityMicros, 2*30*1000)
			}
		}
		if it.SKU == "mem" {
			if it.QuantityMicros != 4*30*1000 {
				t.Fatalf("mem billed quantity %d, want the 30 seconds before the close", it.QuantityMicros)
			}
		}
	}
}

func TestTheSmallestRemainderIsWhatIsLeft(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	left := func(micros int64) *int64 { return &micros }
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true, Scopes: []Scope{
		{Kind: "account", ID: "acc-1", LeftMicros: left(900)},
		{Kind: "key", ID: "key-1", LeftMicros: left(300)},
		{Kind: "principal", ID: "pr-1", LeftMicros: left(500)},
	}}
	if code, page := ar4Get(t, f); code != http.StatusOK || page["left_micros"] != float64(300) {
		t.Fatalf("%d left %v, want 300", code, page["left_micros"])
	}
}
