package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

const stopTestT0 = int64(1800000000)

type stopAlerter struct {
	mu     sync.Mutex
	alerts []alert.Kind
}

func (a *stopAlerter) Notify(ctx context.Context, kind alert.Kind, severity alert.Severity, message string, details map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.alerts = append(a.alerts, kind)
}

func (a *stopAlerter) ofKind(kind alert.Kind) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, k := range a.alerts {
		if k == kind {
			n++
		}
	}
	return n
}

func setStopClock(f *userFixture, at int64) *atomic.Int64 {
	var t atomic.Int64
	t.Store(at)
	f.br.Now = func() time.Time { return time.Unix(t.Load(), 0) }
	return &t
}

func stopTestCreate(t *testing.T, f *userFixture) (string, string) {
	t.Helper()
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	id, _ := resp["id"].(string)
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil || len(orders) != 1 {
		t.Fatalf("orders after create: %v %v", orders, err)
	}
	return id, orders[0].ID
}

func stopTestReport(t *testing.T, f *userFixture, orderID, sandboxID string, windowStart, runSecs int64) (int, map[string]ItemAnswer, []AccountItem) {
	t.Helper()
	item := map[string]any{"sandbox_id": sandboxID, "order_id": orderID, "account_id": "acc-1", "cpu": 2, "mem_gb": 4,
		"disk_gb": 10, "run_secs": runSecs, "present": true, "closed": false}
	raw, err := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60,
		"items": []map[string]any{item}})
	if err != nil {
		t.Fatal(err)
	}
	code, resp, answers, billed, herr := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if herr != nil {
		t.Fatalf("handle usage: %d %s %v", code, resp, herr)
	}
	return code, answers, billed
}

func qtyOf(items []AccountItem, sku string) int64 {
	var q int64
	for _, it := range items {
		if it.SKU == sku {
			q += it.QuantityMicros
		}
	}
	return q
}

func stopTestOrder(t *testing.T, f *userFixture, id, sandboxID string) {
	t.Helper()
	at := stopTestT0 - 7200
	o := openOrder(id, "prov-1", sandboxID, "acc-1", "pr-1", f.addr)
	o.CreatedAt, o.UpdatedAt, o.OpenedAt = at, at, at
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
}

func stopTestFixture(t *testing.T) *userFixture {
	t.Helper()
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	return f
}

func TestStopCountsWhenProviderUnreachable(t *testing.T) {
	f := stopTestFixture(t)
	clock := setStopClock(f, stopTestT0-60)
	sbx, ord := stopTestCreate(t, f)
	clock.Store(stopTestT0)
	rec := &stopAlerter{}
	f.br.SetAlerter(rec)
	f.srv1.Close()
	began := time.Now()
	code, body := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil)
	if elapsed := time.Since(began); elapsed > 2*time.Second {
		t.Fatalf("a stop waited %s for a provider that cannot be reached", elapsed)
	}
	if code != http.StatusAccepted {
		t.Fatalf("stop: %d %s", code, body)
	}
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp["id"] != sbx || resp["state"] != "stopping" {
		t.Fatalf("stop answer = %s", body)
	}
	code, answers, billed := stopTestReport(t, f, ord, sbx, stopTestT0-60, 60)
	if code != http.StatusOK {
		t.Fatalf("report before the stop: %d", code)
	}
	if answers[sbx] != (ItemAnswer{Verdict: "stop", Reason: "stop_asked"}) {
		t.Fatalf("the report of the stopped sandbox was answered %v", answers[sbx])
	}
	if got := qtyOf(billed, "sandbox.cpu"); got != 120000 {
		t.Fatalf("cpu charged for the window before the stop = %d", got)
	}
	if got := qtyOf(billed, "sandbox.disk"); got != 10000 {
		t.Fatalf("disk charged for the window before the stop = %d", got)
	}
	clock.Store(stopTestT0 + 700)
	for w := int64(2); w < 7; w++ {
		code, answers, billed = stopTestReport(t, f, ord, sbx, stopTestT0+w*60, 60)
		if code != http.StatusOK {
			t.Fatalf("report after the stop: %d", code)
		}
		if answers[sbx] != (ItemAnswer{Verdict: "stop", Reason: "stop_asked"}) {
			t.Fatalf("report %d answered %v", w, answers[sbx])
		}
		if got := qtyOf(billed, "sandbox.cpu"); got != 0 {
			t.Fatalf("run seconds charged after the stop, report %d: %d", w, got)
		}
		if got := qtyOf(billed, "sandbox.disk"); got != 10000 {
			t.Fatalf("disk after the stop, report %d: %d", w, got)
		}
	}
	code, _, billed = stopTestReport(t, f, ord, sbx, stopTestT0+7*60, 60)
	if code != http.StatusOK {
		t.Fatalf("report over the cap: %d", code)
	}
	if got := qtyOf(billed, "sandbox.cpu"); got != 0 {
		t.Fatalf("run seconds over the cap = %d", got)
	}
	if rec.ofKind(alert.KindProviderIgnoresStop) < 1 {
		t.Fatal("no alert that the provider keeps reporting run seconds")
	}
}

func TestStopChargingInTheWindowItFallsIn(t *testing.T) {
	f := stopTestFixture(t)
	clock := setStopClock(f, stopTestT0)
	_, _ = stopTestCreate(t, f)
	f.srv1.Close()
	type chargeRow struct {
		run, stopAtSecond int64
		id, sid           string
	}
	rows := []chargeRow{}
	names := "abcdefghi"
	i := 0
	for _, run := range []int64{15, 30, 60} {
		for _, stopAt := range []int64{0, 20, 59} {
			rows = append(rows, chargeRow{run: run, stopAtSecond: stopAt,
				id: "ord-w" + names[i:i+1], sid: "sbx-w" + names[i:i+1]})
			i++
		}
	}
	var reportItems []map[string]any
	for _, r := range rows {
		stopTestOrder(t, f, r.id, r.sid)
		clock.Store(stopTestT0 + r.stopAtSecond)
		code, body := f.call(t, http.MethodPost, "/api/sandbox/"+r.sid+"/stop", nil, nil)
		if code != http.StatusAccepted && code != http.StatusOK {
			t.Fatalf("stop %s: %d %s", r.id, code, body)
		}
		reportItems = append(reportItems, map[string]any{"sandbox_id": r.sid, "order_id": r.id, "account_id": "acc-1",
			"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": r.run, "present": true, "closed": false})
	}
	clock.Store(stopTestT0 + 500)
	raw, err := json.Marshal(map[string]any{"window_start": stopTestT0, "window_end": stopTestT0 + 60,
		"items": reportItems})
	if err != nil {
		t.Fatal(err)
	}
	code, resp, _, billed, herr := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if herr != nil {
		t.Fatalf("handle usage: %d %s %v", code, resp, herr)
	}
	byResource := map[string]int64{}
	for _, it := range billed {
		if it.SKU == "sandbox.cpu" {
			byResource[it.Resource] += it.QuantityMicros
		}
	}
	for _, r := range rows {
		want := min(r.run, r.stopAtSecond) * 2000
		if byResource[r.sid] != want {
			t.Fatalf("run %d, stop at second %d: charged %d, want %d", r.run, r.stopAtSecond, byResource[r.sid], want)
		}
	}
}

func TestStartAfterStopEndsIt(t *testing.T) {
	f := stopTestFixture(t)
	clock := setStopClock(f, stopTestT0)
	sbx, ord := stopTestCreate(t, f)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("start in the same second: %d %s", code, body)
	}
	clock.Store(stopTestT0 + 500)
	_, answers, billed := stopTestReport(t, f, ord, sbx, stopTestT0, 60)
	if answers[sbx] != (ItemAnswer{Verdict: "continue"}) {
		t.Fatalf("after a start in the same second the sandbox was answered %v", answers[sbx])
	}
	if got := qtyOf(billed, "sandbox.cpu"); got != 120000 {
		t.Fatalf("run seconds after a start in the same second = %d", got)
	}
}

func TestAStopInTheSecondOfTheStartCounts(t *testing.T) {
	f := stopTestFixture(t)
	clock := setStopClock(f, stopTestT0)
	sbx, ord := stopTestCreate(t, f)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("start: %d %s", code, body)
	}
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("stop in the same second: %d %s", code, body)
	}
	clock.Store(stopTestT0 + 500)
	_, answers, billed := stopTestReport(t, f, ord, sbx, stopTestT0, 60)
	if answers[sbx] != (ItemAnswer{Verdict: "stop", Reason: "stop_asked"}) {
		t.Fatalf("a stop in the same second as the start answered %v", answers[sbx])
	}
	if got := qtyOf(billed, "sandbox.cpu"); got != 0 {
		t.Fatalf("the provider took the stop on in the second of the start; charged %d", got)
	}
}

func TestSecondStopKeepsTheFirstTime(t *testing.T) {
	f := stopTestFixture(t)
	clock := setStopClock(f, stopTestT0)
	sbx, ord := stopTestCreate(t, f)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	clock.Store(stopTestT0 + 30)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("second stop: %d %s", code, body)
	}
	clock.Store(stopTestT0 + 500)
	_, answers, billed := stopTestReport(t, f, ord, sbx, stopTestT0, 60)
	if answers[sbx] != (ItemAnswer{Verdict: "stop", Reason: "stop_asked"}) {
		t.Fatalf("second stop answered %v", answers[sbx])
	}
	if got := qtyOf(billed, "sandbox.cpu"); got != 0 {
		t.Fatalf("the first stop's second must hold, not the second stop's; charged %d", got)
	}
}

func TestStopDuringARefusedStartStays(t *testing.T) {
	f := stopTestFixture(t)
	clock := setStopClock(f, stopTestT0)
	sbx, ord := stopTestCreate(t, f)
	f.srv1.Close()
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil); code != http.StatusAccepted {
		t.Fatalf("stop: %d %s", code, body)
	}
	startCode, startBody := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, nil)
	if startCode != http.StatusBadGateway {
		t.Fatalf("a refused start answered %d %s", startCode, startBody)
	}
	clock.Store(stopTestT0 + 500)
	_, answers, billed := stopTestReport(t, f, ord, sbx, stopTestT0+120, 60)
	if answers[sbx] != (ItemAnswer{Verdict: "stop", Reason: "stop_asked"}) {
		t.Fatalf("after a refused start answered %v", answers[sbx])
	}
	if got := qtyOf(billed, "sandbox.cpu"); got != 0 {
		t.Fatalf("run seconds after a refused start = %d", got)
	}
}

func TestStopAnsweredAtOnceIsPassedOn(t *testing.T) {
	f := stopTestFixture(t)
	setStopClock(f, stopTestT0)
	sbx, _ := stopTestCreate(t, f)
	code, body := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"id": sbx, "cpu": float64(2), "memory": float64(4), "disk": float64(10)}
	if len(resp) != len(want) {
		t.Fatalf("stop answer = %s", body)
	}
	for k, v := range want {
		if resp[k] != v {
			t.Fatalf("stop answer = %s", body)
		}
	}
}

func TestBrokerRestartBetweenStopWriteAndCall(t *testing.T) {
	f := stopTestFixture(t)
	setStopClock(f, stopTestT0)
	sbx, ord := stopTestCreate(t, f)
	f.srv1.Close()
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil); code != http.StatusAccepted {
		t.Fatalf("stop: %d %s", code, body)
	}
	restarted := &Broker{Store: f.store, AppID: f.br.AppID,
		Now: func() time.Time { return time.Unix(stopTestT0+500, 0) }}
	item := map[string]any{"sandbox_id": sbx, "order_id": ord, "account_id": "acc-1", "cpu": 2, "mem_gb": 4,
		"disk_gb": 10, "run_secs": 60, "present": true, "closed": false}
	raw, err := json.Marshal(map[string]any{"window_start": stopTestT0, "window_end": stopTestT0 + 60,
		"items": []map[string]any{item}})
	if err != nil {
		t.Fatal(err)
	}
	code, resp, answers, _, herr := restarted.HandleUsage(context.Background(), "prov-1", raw)
	if herr != nil {
		t.Fatalf("handle usage: %d %s %v", code, resp, herr)
	}
	if answers[sbx] != (ItemAnswer{Verdict: "stop", Reason: "stop_asked"}) {
		t.Fatalf("after a restart the report was answered %v", answers[sbx])
	}
}

func TestStoppedOrderIsNotRunningCost(t *testing.T) {
	f := stopTestFixture(t)
	clock := setStopClock(f, stopTestT0)
	sbx, _ := stopTestCreate(t, f)
	f.srv1.Close()
	if code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil); code != http.StatusAccepted {
		t.Fatal("the stop did not count")
	}
	clock.Store(stopTestT0 + 120)
	code, body := f.call(t, http.MethodGet, "/v1/account", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("account: %d %s", code, body)
	}
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if got, _ := resp["running_hourly_micros"].(float64); got != 0 {
		t.Fatalf("a stopped sandbox counts as running: %v", resp["running_hourly_micros"])
	}
}

func TestOrdersFromBeforeHaveNoStop(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenSQLite(dir + "/old.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	for _, m := range migrations {
		if strings.Contains(m, "stop_asked_at") {
			break
		}
		if _, err := store.db.Exec(m); err != nil {
			if strings.Contains(err.Error(), "duplicate column name") {
				continue
			}
			t.Fatalf("old migration: %v", err)
		}
	}
	if _, err := store.db.Exec(`INSERT INTO orders
		(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,
		cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at)
		VALUES ('ord-old','prov-1','sbx-old','acc-1','pr-1','key-old',2,4,10,100,100,100,?,?,?)`,
		"open", stopTestT0-7200, stopTestT0-7200); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(); err != nil {
		t.Fatalf("a database of the version before does not open: %v", err)
	}
	o, err := store.GetOrder(context.Background(), "ord-old")
	if err != nil {
		t.Fatal(err)
	}
	if o.State != OrderOpen {
		t.Fatalf("the old order = %+v", o)
	}
	if err := store.UpsertListing(context.Background(), &Listing{AppID: "prov-1", URL: "https://prov-1.example",
		Registry: "0x1234567890123456789012345678901234567890", ChainID: 16602,
		Owner: "0xowner", Nonce: "n1", ExpiresAt: stopTestT0 + 3600, State: ListingListed,
		BrokerAppID: "broker-1", FirstListedAt: stopTestT0 - 7200, CreatedAt: stopTestT0 - 7200, UpdatedAt: stopTestT0 - 7200,
		Rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1",
		KeyID: "key-old", Serve: true, RefreshedAt: stopTestT0}); err != nil {
		t.Fatal(err)
	}
	br := &Broker{Store: store, Now: func() time.Time { return time.Unix(stopTestT0+600, 0) }}
	item := map[string]any{"sandbox_id": "sbx-old", "order_id": "ord-old", "account_id": "acc-1", "cpu": 2,
		"mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false}
	raw, err := json.Marshal(map[string]any{"window_start": stopTestT0 - 60, "window_end": stopTestT0,
		"items": []map[string]any{item}})
	if err != nil {
		t.Fatal(err)
	}
	code, resp, answers, billed, herr := br.HandleUsage(context.Background(), "prov-1", raw)
	if herr != nil {
		t.Fatalf("a report about an old order: %d %s %v", code, resp, herr)
	}
	if answers["sbx-old"] != (ItemAnswer{Verdict: "continue"}) {
		t.Fatalf("an old order is answered %v", answers["sbx-old"])
	}
	if got := qtyOf(billed, "sandbox.cpu"); got != 120000 {
		t.Fatalf("an old order's run seconds = %d", got)
	}
}
