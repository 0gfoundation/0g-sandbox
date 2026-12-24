package acctbroker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"crypto/ecdsa"
	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"net/http"
	"net/http/httptest"
)

func closeWindowOrder(t *testing.T, f *usageFixture, sbx, orderID string, closedAt int64) {
	t.Helper()
	if err := f.store.CreateOrder(context.Background(), openOrder(orderID, "prov-1", sbx, "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.CloseOrderWithDelete(context.Background(), orderID, "prov-1", "", nil, closedAt); err != nil {
		t.Fatal(err)
	}
}

func r4P1Fixture(t *testing.T) *usageFixture {
	t.Helper()
	f := newUsageFixture(t)
	if _, err := f.store.db.Exec(`UPDATE orders SET cpu_ksec_micros=1000, mem_gb_ksec_micros=2000, disk_gb_kmin_micros=1000`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE listings SET cpu_ksec_micros=1000, mem_gb_ksec_micros=2000, disk_gb_kmin_micros=1000 WHERE app_id='prov-1'`); err != nil {
		t.Fatal(err)
	}
	return f
}

func r5ReportWindow(t *testing.T, b *Broker, windowStart int64, orderID, accountID string, runSecs int64, cpu int64) []AccountItem {
	t.Helper()
	b.Now = func() time.Time { return time.Unix(windowStart+65, 0) }
	body := map[string]any{
		"window_start": windowStart,
		"window_end":   windowStart + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": orderID, "account_id": accountID, "cpu": cpu, "mem_gb": 4, "disk_gb": 10,
				"run_secs": runSecs, "present": true, "closed": false},
		},
	}
	raw, _ := json.Marshal(body)
	code, _, _, items, err := b.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	return items
}

func windowItem(sbx, orderID string, closed bool) map[string]any {
	return map[string]any{"sandbox_id": sbx, "order_id": orderID, "account_id": "acc-1",
		"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 45, "present": true, "closed": closed}
}

type failingForwardStore struct {
	*SQLiteStore
	forwardErr error
}

type b3Resolver struct {
	mu       sync.Mutex
	calls    int64
	delay    time.Duration
	hangFor  map[string]bool
	signers  map[string]common.Address
	lifetime time.Duration
}

func r4P4BilledRunWindow(t *testing.T, b *Broker, windowStart int64) []AccountItem {
	t.Helper()
	return r4P1WindowReport(t, b, windowStart)
}

type k3SnapStore struct {
	Store
	failSnapshot bool
}

func closingWindowFixture(t *testing.T, closedAt int64) (*usageFixture, string, string) {
	f := newUsageFixture(t)
	closeWindowOrder(t, f, "sbx-cw", "ord-cw", closedAt)
	return f, "sbx-cw", "ord-cw"
}

func (s *failingForwardStore) SetOrderForward(ctx context.Context, id string, state OrderState, now int64) error {
	if s.forwardErr != nil {
		return s.forwardErr
	}
	return s.SQLiteStore.SetOrderForward(ctx, id, state, now)
}

func r4P4RunTotal(items []AccountItem) (windows, micros int64) {
	for _, it := range items {
		if it.SKU == "sandbox.cpu" {
			windows++
			micros += it.AmountMicros
		}
	}
	return windows, micros
}

var errK3StoreDown = errors.New("k3: store down")

func (r *b3Resolver) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	if r.hangFor[appID] {
		<-ctx.Done()
		return common.Address{}, nil, time.Time{}, ctx.Err()
	}
	if r.delay > 0 {
		time.Sleep(r.delay)
	}
	r.mu.Lock()
	signer, ok := r.signers[appID]
	r.mu.Unlock()
	if !ok {
		return common.Address{}, nil, time.Time{}, fmt.Errorf("no identity for %s", appID)
	}
	lifetime := r.lifetime
	if lifetime == 0 {
		lifetime = time.Hour
	}
	return signer, nil, time.Now().Add(lifetime), nil
}

func (s *failingForwardStore) AbandonPlacing(ctx context.Context, orderID string, now int64) error {
	if s.forwardErr != nil {
		return s.forwardErr
	}
	return s.SQLiteStore.AbandonPlacing(ctx, orderID, now)
}

func k3Logs(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zap.WarnLevel)
	undo := zap.ReplaceGlobals(zap.New(core))
	t.Cleanup(undo)
	return logs
}

func r5CpuWindows(items []AccountItem) int64 {
	n := int64(0)
	for _, it := range items {
		if it.SKU == "sandbox.cpu" {
			n++
		}
	}
	return n
}

func (s *failingForwardStore) AbandonPlacingWithDelete(ctx context.Context, orderID string, now int64, providerAppID, sandboxID string, payload []byte) error {
	if s.forwardErr != nil {
		return s.forwardErr
	}
	return s.SQLiteStore.AbandonPlacingWithDelete(ctx, orderID, now, providerAppID, sandboxID, payload)
}

// r4P4Told: two good minutes, the money ends, and the provider is told so with
// the answer to the next one. An hour later it is p.
func r4P4Told(t *testing.T, f *usageFixture, p int64) {
	t.Helper()
	f.br.Now = func() time.Time { return time.Unix(p-3600, 0) }
	for _, pre := range []int64{p - 3780, p - 3720} {
		r4P4BilledRunWindow(t, f.br, pre)
	}
	r4P4StopFrom(t, f, p-3600)
	if w, _ := r4P4RunTotal(r4P4BilledRunWindow(t, f.br, p-3660)); w != 1 {
		t.Fatalf("the minute with whose answer it was told: %d billed", w)
	}
	f.br.Now = func() time.Time { return time.Unix(p, 0) }
}

func (s *failingForwardStore) CloseOrderWithDelete(ctx context.Context, orderID, providerAppID, sandboxID string, payload []byte, now int64) (int64, int64, error) {
	if s.forwardErr != nil {
		return 0, 0, s.forwardErr
	}
	rowID, attempts, err := s.SQLiteStore.CloseOrderWithDelete(ctx, orderID, providerAppID, sandboxID, payload, now)
	return rowID, attempts, err
}

func (f *httpUsageFixture) postFrom(appID string, body map[string]any) int {
	f.t.Helper()
	key, _ := crypto.GenerateKey()
	return f.postAs(appID, key, body)
}

func (f *httpUsageFixture) postAs(appID string, key *ecdsa.PrivateKey, body map[string]any) int {
	f.t.Helper()
	f.nonceSeq++
	raw, _ := json.Marshal(body)
	headers, err := appauth.SignWithNonce(key, appID, "broker-1", http.MethodPost, "/v1/usage", raw, nil, f.br.Now(), fmt.Sprintf("%032x", f.nonceSeq))
	if err != nil {
		f.t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, "/v1/usage", bytes.NewReader(raw))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func k8Listing(t *testing.T, f *userFixture, appID, url string, rate appauth.Rate) {
	t.Helper()
	now := f.br.Now()
	l := &Listing{AppID: appID,
		URL:           url,
		Owner:         "0xownerk8",
		State:         ListingListed,
		Rate:          rate,
		SealedOnly:    false,
		BrokerAppID:   "broker-1",
		FirstListedAt: now.Unix() - 3600,
		CreatedAt:     now.Unix(),
		UpdatedAt:     now.Unix()}
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
}

func TestAR5ReportTwiceCountsOnce(t *testing.T) {
	f := newUsageFixture(t)
	_, items, code, _ := f.report(t, nil)
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	after := ar5Total(ar5SpendRows(t, f.store))
	if after == 0 {
		t.Fatalf("nothing was spent: %+v", items)
	}
	_, _, code2, _ := f.report(t, nil)
	if code2 != 200 {
		t.Fatalf("repeat report: %d", code2)
	}
	if again := ar5Total(ar5SpendRows(t, f.store)); again != after {
		t.Fatalf("a report twice counted twice: %d then %d", after, again)
	}
}

func TestAR5ReportOfAThousandItemsStaysWithinItsLimit(t *testing.T) {
	store, br, _, _, _, _ := newPerfFixture(t, false)
	br.MaxItemAge = 30 * 86400
	windowStart := time.Now().Unix()/60*60 - 60
	for i := 0; i < 1000; i++ {
		id := fmt.Sprintf("ord-prov-a-%04d", i)
		o := &Order{ID: id, ProviderAppID: "prov-a", SandboxID: fmt.Sprintf("sbx-prov-a-%04d", i),
			AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", CPU: 2, MemGB: 4, DiskGB: 10,
			Rate:  appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
			State: OrderOpen, CreatedAt: windowStart - 180, UpdatedAt: windowStart - 180, OpenedAt: windowStart - 180}
		if err := store.CreateOrder(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	items := []map[string]any{}
	for i := 0; i < 1000; i++ {
		items = append(items, map[string]any{
			"sandbox_id": fmt.Sprintf("sbx-prov-a-%04d", i), "order_id": fmt.Sprintf("ord-prov-a-%04d", i),
			"account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
			"run_secs": 45, "present": true, "closed": false})
	}
	report := map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": items}
	raw, _ := json.Marshal(report)
	store.QueryCountReset()
	start := time.Now()
	code, _, answers, billed, err := br.HandleUsage(context.Background(), "prov-a", raw)
	elapsed := time.Since(start)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	if len(answers) != 1000 || len(billed) != 3000 {
		t.Fatalf("answers = %d billed = %d", len(answers), len(billed))
	}
	if queries := store.QueryCount(); queries > 4 {
		t.Fatalf("report used %d queries, budget 4", queries)
	}
	if elapsed > 2*time.Second*raceSlowdown {
		t.Fatalf("report took %s, budget 2s", elapsed)
	}
	t.Logf("report: %d queries, %s, items billed: %d", store.QueryCount(), elapsed, len(billed))
}

func TestB3FiftyConcurrentExpiredReportsShareOneLookup(t *testing.T) {
	f := newHTTPUsageFixture(t)
	provSigner := crypto.PubkeyToAddress(f.provKey.PublicKey)
	res := &b3Resolver{delay: 400 * time.Millisecond, signers: map[string]common.Address{"prov-1": provSigner}}
	f.br.Resolver = res
	window := alignedNow() - 60
	raw := b3Raw(f, map[string]any{
		"window_start": window, "window_end": window + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-sbx-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 45, "present": true, "closed": false},
		},
	})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var nonOK int
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(n int64) {
			defer wg.Done()
			code := b3Serve(f, f.provKey, "prov-1", n, raw)
			if code != http.StatusOK {
				mu.Lock()
				nonOK++
				mu.Unlock()
			}
		}(int64(i) + 1)
	}
	wg.Wait()
	if nonOK != 0 {
		t.Fatalf("%d of 50 concurrent reports failed", nonOK)
	}
	if got := res.calls; got != 1 {
		t.Fatalf("50 concurrent reports caused %d identity lookups, want 1", got)
	}
}

func b3Raw(f *httpUsageFixture, report map[string]any) []byte {
	raw, _ := json.Marshal(report)
	return raw
}

func b3Serve(f *httpUsageFixture, key *ecdsa.PrivateKey, appID string, nonce int64, raw []byte) int {
	headers, err := appauth.SignWithNonce(key, appID, "broker-1", http.MethodPost, "/v1/usage", raw, nil, time.Now(), fmt.Sprintf("b3%030x", nonce))
	if err != nil {
		return -1
	}
	req, _ := http.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader(string(raw)))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptestRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func TestB5AReportWithItemsKeepsTheFirstListingRule(t *testing.T) {
	f := newHTTPUsageFixture(t)
	window := alignedNow() - 60
	if l, err := f.store.GetListing(context.Background(), "prov-1"); err != nil {
		t.Fatal(err)
	} else {
		l.FirstListedAt = window + 60 + 121
		if err := f.store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
	}
	raw := b3Raw(f, map[string]any{
		"window_start": window, "window_end": window + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-sbx-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 45, "present": true, "closed": false},
		},
	})
	if code := b3Serve(f, f.provKey, "prov-1", 52, raw); code != 400 {
		t.Fatalf("a report with items before the first listing answered %d, want 400", code)
	}
}

func TestReportRefusalCountsOnlyWithOpenOrders(t *testing.T) {
	for _, state := range []ListingState{ListingStopped, ListingPending} {
		t.Run(string(state), func(t *testing.T) {
			f := newE2Fixture(t)
			f.wired(t, "prov-x", false)
			e3Insert(t, f, "prov-x")
			if state == ListingStopped {
				if _, err := f.store.StopListing(context.Background(), "prov-x", "0xadmin", "operator asked", 2); err != nil {
					t.Fatal(err)
				}
			}
			rec := &e3Alerter{}
			f.br.SetAlerter(rec)
			for i := 0; i < 3; i++ {
				raw := []byte(`not json`)
				hdrs, err := appauth.SignWithNonce(f.keys["prov-x"], "prov-x", "broker-1",
					http.MethodPost, "/v1/usage", raw, nil, time.Now(), fmt.Sprintf("%032x", i+1))
				if err != nil {
					t.Fatal(err)
				}
				req, _ := http.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader(string(raw)))
				for k, v := range hdrs {
					req.Header.Set(k, v)
				}
				w := httptest.NewRecorder()
				f.br.reportRefusalLogged = nil
				f.br.Handler().ServeHTTP(w, req)
				if w.Code == http.StatusOK {
					t.Fatal("a bad report was accepted")
				}
			}
			if len(rec.kindsSoFar()) != 0 {
				t.Fatalf("refusals of a %s provider without open orders alerted: %v", state, rec.kindsSoFar())
			}
			f.openOrderOn("prov-x")
			for i := 0; i < 3; i++ {
				raw := []byte(`not json`)
				hdrs, err := appauth.SignWithNonce(f.keys["prov-x"], "prov-x", "broker-1",
					http.MethodPost, "/v1/usage", raw, nil, time.Now(), fmt.Sprintf("%032x", i+10))
				if err != nil {
					t.Fatal(err)
				}
				req, _ := http.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader(string(raw)))
				for k, v := range hdrs {
					req.Header.Set(k, v)
				}
				w := httptest.NewRecorder()
				f.br.reportRefusalLogged = nil
				f.br.Handler().ServeHTTP(w, req)
			}
			found := false
			for _, k := range rec.kindsSoFar() {
				if k == string(alert.KindProviderReportsRefused) {
					found = true
				}
			}
			if !found {
				t.Fatalf("refusals of a %s provider with open orders never alerted: %v", state, rec.kindsSoFar())
			}
		})
	}
}

func TestK1ReportUsageVerdictsRefreshTriples(t *testing.T) {
	f := newK1Fixture(t)
	f.report(t, 1800000000-120, "key-1", "key-2")
	if err := f.br.DrainOutbox(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if a := f.report(t, 1800000000-60, "key-1", "key-2"); a["sbx-key-1"].Verdict != "stop" || a["sbx-key-2"].Verdict != "stop" {
		t.Fatalf("verdicts from ReportUsage were thrown away: %+v", a)
	}
}

func TestAReportFromAFastClockLeavesAWarning(t *testing.T) {
	logs := k3Logs(t)
	f := newHTTPUsageFixture(t)
	body := acctJSON{"window_start": alignedNow() + 60, "window_end": alignedNow() + 120, "items": []acctJSON{}}
	if code, _ := f.post(body); code != http.StatusTooEarly {
		t.Fatalf("a minute that is not over answered %d, want 425", code)
	}
	warns := logs.FilterMessageSnippet("refused").All()
	if len(warns) != 1 || warns[0].ContextMap()["status"] != int64(http.StatusTooEarly) {
		t.Fatalf("a provider whose clock runs ahead leaves no trace: %v", warns)
	}
}

func TestAReportThatCannotBeStoredLeavesAWarning(t *testing.T) {
	logs := k3Logs(t)
	f := newHTTPUsageFixture(t)
	rec := &d10Alerter{}
	f.br.SetAlerter(rec)
	f.br.Store = k3SnapStore{Store: f.store, failSnapshot: true}
	body := acctJSON{"window_start": alignedNow() - 60, "window_end": alignedNow(), "items": []acctJSON{}}
	code, _ := f.post(body)
	if code != 500 {
		t.Fatalf("a broken store answered %d, want 500", code)
	}
	warns := logs.FilterMessageSnippet("refused").All()
	if len(warns) != 1 {
		t.Fatalf("%d warnings for a 500, want 1", len(warns))
	}
	if warns[0].ContextMap()["status"] != int64(500) {
		t.Fatalf("the warning does not name the status: %v", warns[0].ContextMap())
	}
}

func (f *httpUsageFixture) postBadSignature(body map[string]any) int {
	f.t.Helper()
	other, _ := crypto.GenerateKey()
	return f.postAs("prov-1", other, body)
}

func TestTheRefusalWarningComesBackAfterTheWindow(t *testing.T) {
	logs := k3Logs(t)
	f := newHTTPUsageFixture(t)
	oldEvery := reportRefusalLogEvery
	reportRefusalLogEvery = 20 * time.Millisecond
	t.Cleanup(func() { reportRefusalLogEvery = oldEvery })
	body := acctJSON{"window_start": alignedNow() - 60, "window_end": alignedNow(), "items": []acctJSON{}}
	f.postBadSignature(body)
	f.postBadSignature(body)
	if warns := logs.FilterMessageSnippet("refused").All(); len(warns) != 1 {
		t.Fatalf("%d warnings inside the window, want 1", len(warns))
	}
	time.Sleep(40 * time.Millisecond)
	f.postBadSignature(body)
	if warns := logs.FilterMessageSnippet("refused").All(); len(warns) != 2 {
		t.Fatalf("%d warnings after the window, want 2", len(warns))
	}
}

func TestM8FourAccountsAreReportedAtTheSameTime(t *testing.T) {
	accounts := m1Many(16, "acc", m1Always(10*time.Second))
	svc := m1Run(t, 5, 0, accounts)
	if svc.mostOnce != 4 {
		t.Fatalf("%d calls at the same time, want 4", svc.mostOnce)
	}
	for _, a := range accounts {
		if svc.charged[a.id] != 15 {
			t.Fatalf("%s: %d of 15 items charged: 16 accounts at 10 s fit into a pass", a.id, svc.charged[a.id])
		}
	}
}

func r4P1WindowReport(t *testing.T, b *Broker, windowStart int64) []AccountItem {
	t.Helper()
	body := map[string]any{
		"window_start": windowStart,
		"window_end":   windowStart + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": false},
		},
	}
	raw, _ := json.Marshal(body)
	code, _, _, items, err := b.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	return items
}

func TestR4SixtyParallelReportsAfterAStopBillFiveRunWindows(t *testing.T) {
	f := r4P4Fixture(t)
	p := int64(1800000000)
	r4P4Told(t, f, p)
	var mu sync.Mutex
	windows, micros := int64(0), int64(0)
	var wg sync.WaitGroup
	for i := 0; i < 60; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			items := r4P1WindowReport(t, f.br, p-3600+60*int64(i))
			w, m := r4P4RunTotal(items)
			if w > 0 {
				mu.Lock()
				windows += w
				micros += m
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if windows != 5 {
		t.Fatalf("60 parallel reports after a stop billed %d windows of run time, want 5", windows)
	}
	if micros == 0 {
		t.Fatal("no run time billed at all")
	}
}

func TestR7bUsageReportLimitIs4MiB(t *testing.T) {
	f := newHTTPUsageFixture(t)
	mkReport := func(size int64) []byte {
		report := map[string]any{"window_start": alignedNow() - 60, "window_end": alignedNow(),
			"items": []map[string]any{{"sandbox_id": "sbx-lim", "order_id": "pad", "account_id": "acc-sbx-1"}}}
		padLen := size
		for i := 0; i < 8; i++ {
			report["items"].([]map[string]any)[0]["order_id"] = "pad" + strings.Repeat("p", int(padLen))
			raw, _ := json.Marshal(report)
			delta := size - int64(len(raw))
			if delta == 0 {
				return raw
			}
			padLen += delta
			if padLen < 0 {
				padLen = 0
			}
		}
		panic("usage report padding did not converge")
	}
	if code := f.postRaw(mkReport(4 << 20)); code != http.StatusOK {
		t.Fatalf("report at 4 MiB: code %d, want 200", code)
	}
	if code := f.postRaw(mkReport(4<<20 + 1)); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("report over 4 MiB: code %d, want 413", code)
	}
}

func TestDeleteALeftoverItemNeverTargetsALiveSandbox(t *testing.T) {
	f := newUsageFixture(t)
	b10AbandonedOrder(t, f, "ord-dead", "acc-1", "pr-1", "key-1")
	live := openOrder("ord-live", "prov-1", "sbx-live", "acc-2", "pr-2", "key-2")
	if err := f.store.CreateOrder(context.Background(), live); err != nil {
		t.Fatal(err)
	}
	_, _, code, answers := b10Report(t, f, []map[string]any{b10LeftoverItem("sbx-live", "ord-dead", "acc-1")})
	if code != 200 {
		t.Fatalf("report: %d", code)
	}
	if answers["sbx-live"].Verdict != "stop" || answers["sbx-live"].Reason != "unknown_order" {
		t.Fatalf("answer %+v, want stop/unknown_order", answers["sbx-live"])
	}
	if rows := b10DeleteRows(t, f); len(rows) != 0 {
		t.Fatalf("a delete of a live sandbox is queued: %+v", rows)
	}
}
