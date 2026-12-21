package proxy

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
	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/auth"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

var accountTestRate = AccountRate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000}

type accountRouteFixture struct {
	mr       *miniredis.Miniredis
	r        *gin.Engine
	rdb      *redis.Client
	h        *Handler
	captured *[][]byte
	key      *ecKey
}

func newAccountRouteFixture(t *testing.T, sandboxes []daytona.Sandbox) *accountRouteFixture {
	t.Helper()
	srv, captured := mockDaytona(t, sandboxes)
	return newAccountRouteFixtureRaw(t, srv, captured)
}

func newFailingDaytona(t *testing.T) (*httptest.Server, *[][]byte) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/sandbox", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &[][]byte{}
}

func newAccountRouteFixtureRaw(t *testing.T, srv *httptest.Server, captured *[][]byte) *accountRouteFixture {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	dtona := daytona.NewClient(srv.URL, "key")
	keys := newStaticKey(t)
	resolver, _ := appauth.NewStaticResolver("broker=" + crypto.PubkeyToAddress(keys.PublicKey).Hex())
	h := NewHandler(dtona, &mockBilling{}, nil, nil, nil, nil, nil, nil, nil, "", nil, "", rdb, zap.NewNop(), "", nil, nil, 0)
	h.Account = &AccountRoute{Ledger: acctusage.NewLedger(rdb), Rate: accountTestRate}
	f := &accountRouteFixture{mr: mr, rdb: rdb, h: h, captured: captured, key: keys}
	r := gin.New()
	walletMw := auth.MiddlewareWithOptions(rdb, auth.Options{})
	group := r.Group("/api", auth.AppOrWalletMiddleware(walletMw, rdb, "provider-app", resolver, func(id string) bool { return id == "broker" }, time.Now))
	h.Register(group)
	f.r = r
	return f
}

func (f *accountRouteFixture) do(t *testing.T, method, path string, body []byte, payload map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	payloadJSON, _ := json.Marshal(payload)
	hdr, err := appauth.Sign(f.key, "broker", "provider-app", method, path, body, payloadJSON, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	f.r.ServeHTTP(w, req)
	return w
}

func basePayload() map[string]any {
	return map[string]any{"account_id": "acc-1", "principal_id": "p1", "key_id": "0xk"}
}

func createPayload(orderID string) map[string]any {
	p := basePayload()
	p["order_id"] = orderID
	p["rate"] = accountTestRate
	return p
}

func lastLabels(t *testing.T, captured *[][]byte) map[string]any {
	t.Helper()
	for i := len(*captured) - 1; i >= 0; i-- {
		var m map[string]any
		if json.Unmarshal((*captured)[i], &m) == nil {
			if l, ok := m["labels"].(map[string]any); ok {
				return l
			}
		}
	}
	t.Fatal("no labeled request captured")
	return nil
}

func TestAccountRoute_CreateSetsLabelsLedgerAndOrder(t *testing.T) {
	f := newAccountRouteFixture(t, nil)
	body := []byte(`{"snapshot":"snap-x"}`)
	w := f.do(t, http.MethodPost, "/api/sandbox", body, createPayload("o-1"))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: got %d %s", w.Code, w.Body.String())
	}
	labels := lastLabels(t, f.captured)
	if got := labels[ownerLabel]; got != "acct:acc-1" {
		t.Errorf("owner label: %v", got)
	}
	if labels[billingLabel] != "account" {
		t.Errorf("billing label: %v", labels[billingLabel])
	}
	if labels[principalLabel] != "p1" || labels[keyLabel] != "0xk" || labels[orderLabel] != "o-1" {
		t.Errorf("principal/key/order labels: %v", labels)
	}
	if labels[rateLabel] != "1000:2000:3000" {
		t.Errorf("rate label: %v", labels[rateLabel])
	}
	orderVal, err := f.rdb.Get(context.Background(), "acctorder:o-1").Result()
	if err != nil {
		t.Fatal(err)
	}
	var led orderLedger
	if json.Unmarshal([]byte(orderVal), &led) != nil || led.SandboxID != "sb-new" || led.State != "created" {
		t.Errorf("acctorder after create: %q", orderVal)
	}
	if led.Rate != "1000:2000:3000" || led.AccountID != "acc-1" || led.OrderID != "o-1" {
		t.Errorf("order ledger fields: %+v", led)
	}
	rec, err := f.h.Account.Ledger.Get(context.Background(), "sb-new")
	if err != nil {
		t.Fatalf("ledger record missing: %v", err)
	}
	if rec.OrderID != "o-1" || rec.AccountID != "acc-1" || rec.Principal != "p1" || rec.KeyID != "0xk" {
		t.Errorf("ledger record: %+v", rec)
	}
	if rec.Rate != "1000:2000:3000" {
		t.Errorf("ledger rate: %s", rec.Rate)
	}
}

func TestAccountRoute_CreateRateMismatch(t *testing.T) {
	f := newAccountRouteFixture(t, nil)
	p := createPayload("o-2")
	p["rate"] = AccountRate{CPUKSecMicros: 999, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000}
	before := len(*f.captured)
	w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), p)
	if w.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d %s", w.Code, w.Body.String())
	}
	var out map[string]any
	json.Unmarshal(w.Body.Bytes(), &out) //nolint:errcheck
	if out["error"] != "rate_mismatch" {
		t.Errorf("error: %v", out["error"])
	}
	if len(*f.captured) != before {
		t.Error("a rate mismatch must not reach Daytona")
	}
}

func TestAccountRoute_OrderStates(t *testing.T) {
	f := newAccountRouteFixture(t, nil)
	ctx := context.Background()
	setOrder := func(key, state, sandboxID string) {
		led, _ := json.Marshal(orderLedger{OrderID: key[len("acctorder:"):], State: state, SandboxID: sandboxID})
		if err := f.rdb.Set(ctx, key, string(led), 0).Err(); err != nil {
			t.Fatal(err)
		}
	}
	setOrder("acctorder:o-inflight", orderStateInFlight, "")
	setOrder("acctorder:o-closed", orderStateClosed, "")
	sb := daytona.Sandbox{ID: "sb-existing", State: "stopped", Labels: map[string]string{
		ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-existing"}}
	f2 := newAccountRouteFixture(t, []daytona.Sandbox{sb})
	led, _ := json.Marshal(orderLedger{OrderID: "o-existing", State: orderStateCreated, SandboxID: "sb-existing"})
	if err := f2.rdb.Set(ctx, "acctorder:o-existing", string(led), 0).Err(); err != nil {
		t.Fatal(err)
	}

	if w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{}`), createPayload("o-inflight")); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "order_in_progress") {
		t.Errorf("in-progress: %d %s", w.Code, w.Body.String())
	}
	if w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{}`), createPayload("o-closed")); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "order_closed") {
		t.Errorf("closed: %d %s", w.Code, w.Body.String())
	}
	if w := f2.do(t, http.MethodPost, "/api/sandbox", []byte(`{}`), createPayload("o-existing")); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "sb-existing") {
		t.Errorf("repeat create must return the existing sandbox: %d %s", w.Code, w.Body.String())
	}
}

func TestAccountRoute_ExistingOrderOnlyForItsOwnAccount(t *testing.T) {
	sb := daytona.Sandbox{ID: "sb-other", State: "stopped", Labels: map[string]string{
		ownerLabel: "acct:acc-2", billingLabel: "account", orderLabel: "o-x", rateLabel: "1000:2000:3000"}}
	f := newAccountRouteFixture(t, []daytona.Sandbox{sb})
	led, _ := json.Marshal(orderLedger{OrderID: "o-x", AccountID: "acc-2", State: orderStateCreated, SandboxID: "sb-other"})
	if err := f.rdb.Set(context.Background(), "acctorder:o-x", string(led), 0).Err(); err != nil {
		t.Fatal(err)
	}
	if w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{}`), createPayload("o-x")); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "order_closed") {
		t.Errorf("another account's order must answer 409 order_closed: got %d %s", w.Code, w.Body.String())
	}

	sbOwn := daytona.Sandbox{ID: "sb-own", State: "stopped", Labels: map[string]string{
		ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-y", rateLabel: "1000:2000:3000"}}
	f2 := newAccountRouteFixture(t, []daytona.Sandbox{sbOwn})
	ledOwn, _ := json.Marshal(orderLedger{OrderID: "o-y", AccountID: "acc-1", State: orderStateCreated, SandboxID: "sb-own"})
	if err := f2.rdb.Set(context.Background(), "acctorder:o-y", string(ledOwn), 0).Err(); err != nil {
		t.Fatal(err)
	}
	if w := f2.do(t, http.MethodPost, "/api/sandbox", []byte(`{}`), createPayload("o-y")); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "sb-own") {
		t.Errorf("the order's own account must get the existing sandbox: got %d %s", w.Code, w.Body.String())
	}
}

func TestAccountRoute_RepeatCreateAfterPriceChangeReturnsExisting(t *testing.T) {
	sbRow := daytona.Sandbox{ID: "sb-p", State: "stopped", Labels: map[string]string{
		ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-r", rateLabel: "1000:2000:3000"}}
	f := newAccountRouteFixture(t, []daytona.Sandbox{sbRow})
	led, _ := json.Marshal(orderLedger{OrderID: "o-r", AccountID: "acc-1", Rate: "1000:2000:3000", State: orderStateCreated, SandboxID: "sb-p"})
	if err := f.rdb.Set(context.Background(), "acctorder:o-r", string(led), 0).Err(); err != nil {
		t.Fatal(err)
	}
	f.h.Account.Rate = AccountRate{CPUKSecMicros: 4242, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000}
	p := createPayload("o-r")
	p["rate"] = AccountRate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000}
	if w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{}`), p); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "sb-p") {
		t.Errorf("a repeat create after a price change must return the existing sandbox, got %d %s", w.Code, w.Body.String())
	}
}

func TestAccountRoute_CreateFailureFreesOrderAndWritesNoLedger(t *testing.T) {
	srv, captured := newFailingDaytona(t)
	f := newAccountRouteFixtureRaw(t, srv, captured)
	w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-3"))
	if w.Code >= 200 && w.Code < 300 {
		t.Fatalf("expected failure, got %d", w.Code)
	}
	if exists, _ := f.rdb.Exists(context.Background(), "acctorder:o-3").Result(); exists != 0 {
		t.Error("failed create left a ledger record")
	}
	second := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-3"))
	if second.Code == http.StatusConflict {
		t.Error("order was not freed after the failed create")
	}
}

func TestAccountRoute_ConcurrentCreatesOneSandbox(t *testing.T) {
	f := newAccountRouteFixture(t, nil)
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-race"))
			codes[i] = w.Code
		}(i)
	}
	wg.Wait()
	creates := 0
	for _, b := range *f.captured {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			if _, ok := m["labels"].(map[string]any); ok {
				creates++
			}
		}
	}
	if creates != 1 {
		t.Errorf("two concurrent creates with one order must make one Daytona create, saw %d", creates)
	}
	oneOK, oneConflict := false, false
	for _, c := range codes {
		if c == http.StatusCreated {
			oneOK = true
		}
		if c == http.StatusConflict {
			oneConflict = true
		}
	}
	if !oneOK || !oneConflict {
		t.Errorf("want exactly one success and one conflict, got %v", codes)
	}
}

func TestAccountRoute_Start(t *testing.T) {
	sb := daytona.Sandbox{ID: "sb-a", State: "stopped", CPU: 2, Memory: 4, Disk: 10, Labels: map[string]string{
		ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-9", rateLabel: "1000:2000:3000"}}
	f := newAccountRouteFixture(t, []daytona.Sandbox{sb})
	p := basePayload()
	p["rate"] = accountTestRate
	if w := f.do(t, http.MethodPost, "/api/sandbox/sb-a/start", nil, p); w.Code != http.StatusOK {
		t.Fatalf("start: %d %s", w.Code, w.Body.String())
	}

	p["rate"] = AccountRate{CPUKSecMicros: 1, MemGBKSecMicros: 2, DiskGBKMinMicros: 3}
	w := f.do(t, http.MethodPost, "/api/sandbox/sb-a/start", nil, p)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "rate_mismatch") {
		t.Errorf("start with wrong rate: %d %s", w.Code, w.Body.String())
	}
}

func TestAccountRoute_StopDeleteArchive(t *testing.T) {
	sb := daytona.Sandbox{ID: "sb-a", State: "started", Labels: map[string]string{
		ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-10", rateLabel: "1000:2000:3000"}}
	f := newAccountRouteFixture(t, []daytona.Sandbox{sb})
	if err := f.h.Account.Ledger.Create(context.Background(), acctusage.Record{SandboxID: "sb-a", OrderID: "o-10", AccountID: "acc-1", Rate: "1000:2000:3000"}); err != nil {
		t.Fatal(err)
	}
	if err := f.rdb.Set(context.Background(), "acctorder:o-10", "sb-a", 0).Err(); err != nil {
		t.Fatal(err)
	}

	if w := f.do(t, http.MethodPost, "/api/sandbox/sb-a/stop", nil, basePayload()); w.Code != http.StatusOK {
		t.Fatalf("stop: %d %s", w.Code, w.Body.String())
	}
	if w := f.do(t, http.MethodPost, "/api/sandbox/sb-a/archive", nil, basePayload()); w.Code != http.StatusOK {
		t.Fatalf("archive: %d %s", w.Code, w.Body.String())
	}
	if w := f.do(t, http.MethodDelete, "/api/sandbox/sb-a", nil, basePayload()); w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if n, _ := f.rdb.Exists(context.Background(), "acct:delint:sb-a").Result(); n != 1 {
		t.Error("delete must mark its intent in the dedicated key for the sampler to close the record")
	}
	closeOrderThroughSampler(t, f)
	v, _ := f.rdb.Get(context.Background(), "acctorder:o-10").Result()
	var closedLed orderLedger
	if json.Unmarshal([]byte(v), &closedLed) != nil || closedLed.State != orderStateClosed {
		t.Errorf("order must be closed after delete, got %q", v)
	}
	if n, _ := f.rdb.Exists(context.Background(), "acct:delint:sb-a").Result(); n != 0 {
		t.Error("the sampler must clear the delete intent when it closes the order")
	}
	rec, err := f.h.Account.Ledger.Get(context.Background(), "sb-a")
	if err != nil || !rec.Closed {
		t.Errorf("the handler must not rewrite the record; the sampler closes it: %+v %v", rec, err)
	}
	for _, b := range *f.captured {
		if strings.Contains(string(b), "archive") {
			t.Error("account-route stop must forward a stop, never an archive")
		}
	}
}

func TestAccountRoute_StopCallsNoBillingHook(t *testing.T) {
	sb := daytona.Sandbox{ID: "sb-a", State: "started", Labels: map[string]string{
		ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-11"}}
	f := newAccountRouteFixture(t, []daytona.Sandbox{sb})
	bh := &ensureTrackingBilling{}
	f.h.billing = bh
	if w := f.do(t, http.MethodPost, "/api/sandbox/sb-a/stop", nil, basePayload()); w.Code != http.StatusOK {
		t.Fatalf("stop: %d", w.Code)
	}
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		bh.mu.Lock()
		n := len(bh.onStop)
		bh.mu.Unlock()
		if n > 0 {
			t.Fatal("wallet billing OnStop fired on the account route")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAccountRoute_GetAndList(t *testing.T) {
	own := daytona.Sandbox{ID: "sb-own", State: "started", Labels: map[string]string{
		ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-12"}}
	other := daytona.Sandbox{ID: "sb-other", State: "started", Labels: map[string]string{
		ownerLabel: "acct:acc-2", billingLabel: "account", orderLabel: "o-13"}}
	chain := daytona.Sandbox{ID: "sb-chain", State: "started", Labels: map[string]string{ownerLabel: "0xU"}}
	f := newAccountRouteFixture(t, []daytona.Sandbox{own, other, chain})

	if w := f.do(t, http.MethodGet, "/api/sandbox/sb-own", nil, basePayload()); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "sb-own") {
		t.Errorf("get own: %d %s", w.Code, w.Body.String())
	}
	if w := f.do(t, http.MethodGet, "/api/sandbox/sb-other", nil, basePayload()); w.Code != http.StatusForbidden {
		t.Errorf("get another account's sandbox: %d", w.Code)
	}
	if w := f.do(t, http.MethodGet, "/api/sandbox/sb-chain", nil, basePayload()); w.Code != http.StatusForbidden {
		t.Errorf("get chain sandbox: %d", w.Code)
	}

	w := f.do(t, http.MethodGet, "/api/sandbox", nil, basePayload())
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d", w.Code)
	}
	var out []daytona.Sandbox
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].ID != "sb-own" {
		t.Errorf("list must hold only this account's sandboxes, got %+v", out)
	}
}

func TestAccountRoute_EverythingElseForbidden(t *testing.T) {
	sb := daytona.Sandbox{ID: "sb-a", State: "started", Labels: map[string]string{
		ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-14"}}
	f := newAccountRouteFixture(t, []daytona.Sandbox{sb})
	routes := []struct {
		method string
		path   string
	}{
		{http.MethodPut, "/api/sandbox/sb-a/labels"},
		{http.MethodPost, "/api/sandbox/sb-a/ssh-access"},
		{http.MethodGet, "/api/sandbox/sb-a/usage"},
		{http.MethodGet, "/api/sandbox/sb-a/ports/8080/preview-url"},
		{http.MethodGet, "/api/toolbox/sb-a/x"},
		{http.MethodPost, "/api/sandbox/sb-a/ensure-billing"},
	}
	for _, rt := range routes {
		if w := f.do(t, rt.method, rt.path, nil, basePayload()); w.Code != http.StatusForbidden {
			t.Errorf("%s %s on the account route: got %d want 403", rt.method, rt.path, w.Code)
		}
	}
}

type ecKey = ecdsa.PrivateKey

func newStaticKey(t *testing.T) *ecKey {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestAccountRoute_StaleGate(t *testing.T) {
	f := newAccountRouteFixture(t, nil)
	f.h.Account.MaxStaleSecs = 600
	ctx := context.Background()
	old := time.Now().Add(-700 * time.Second).Unix()
	if err := f.h.Account.Ledger.MarkReportOK(ctx, old); err != nil {
		t.Fatal(err)
	}
	if w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-s")); w.Code != http.StatusServiceUnavailable {
		t.Errorf("stale create: got %d want 503", w.Code)
	}
	sb := daytona.Sandbox{ID: "sb-a", State: "stopped", Labels: map[string]string{
		ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-9", rateLabel: "1000:2000:3000"}}
	f2 := newAccountRouteFixture(t, []daytona.Sandbox{sb})
	f2.h.Account.MaxStaleSecs = 600
	if err := f2.h.Account.Ledger.MarkReportOK(ctx, time.Now().Add(-700*time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	p := basePayload()
	p["rate"] = accountTestRate
	if w := f2.do(t, http.MethodPost, "/api/sandbox/sb-a/start", nil, p); w.Code != http.StatusServiceUnavailable {
		t.Errorf("stale start: got %d want 503", w.Code)
	}
	if err := f2.h.Account.Ledger.MarkReportOK(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := f.h.Account.Ledger.MarkReportOK(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if w := f2.do(t, http.MethodPost, "/api/sandbox/sb-a/start", nil, p); w.Code != http.StatusOK {
		t.Errorf("recovered start: got %d %s", w.Code, w.Body.String())
	}
	if w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-s2")); w.Code != http.StatusCreated {
		t.Errorf("recovered create: got %d %s", w.Code, w.Body.String())
	}
}

func TestAccountRoute_StaleGateMissingLastOK(t *testing.T) {
	f := newAccountRouteFixture(t, nil)
	f.h.Account.MaxStaleSecs = 600
	if err := f.rdb.Set(context.Background(), "acct:report:started_at", time.Now().Add(-700*time.Second).Unix(), 0).Err(); err != nil {
		t.Fatal(err)
	}
	if w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-missing")); w.Code != http.StatusServiceUnavailable {
		t.Errorf("a missing last_ok past the grace window must be stale: got %d %s", w.Code, w.Body.String())
	}

	f2 := newAccountRouteFixture(t, nil)
	f2.h.Account.MaxStaleSecs = 600
	if err := f2.rdb.Set(context.Background(), "acct:report:started_at", time.Now().Unix(), 0).Err(); err != nil {
		t.Fatal(err)
	}
	if w := f2.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-fresh")); w.Code != http.StatusCreated {
		t.Errorf("a fresh first start inside the grace window must accept creates: got %d %s", w.Code, w.Body.String())
	}
}

func TestAccountRoute_CreateRedisRoundTrips(t *testing.T) {
	f := newAccountRouteFixture(t, nil)
	f.rdb.Ping(context.Background()) //nolint:errcheck
	warm := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-warm"))
	if warm.Code != http.StatusCreated {
		t.Fatalf("warm-up create: %d %s", warm.Code, warm.Body.String())
	}
	before := f.mr.CommandCount()
	w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-perf"))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	used := f.mr.CommandCount() - before
	if used > 6 {
		t.Errorf("account create used %d Redis commands (nonce SETNX + order SETNX + last_ok GET + ledger pipeline + order SET); the budget is 3 round trips on top of today's create", used)
	}
}

type orderProbe struct {
	rdb  *redis.Client
	seen string
	mu   *sync.Mutex
}

func TestAccountRoute_OrderLedgerWrittenBeforeDaytona(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	var mu sync.Mutex
	probeVal := ""
	var createBody []byte
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/sandbox", func(w http.ResponseWriter, r *http.Request) {
		createBody, _ = io.ReadAll(r.Body)
		v, err := rdb.Get(context.Background(), "acctorder:o-probe").Result()
		mu.Lock()
		probeVal = fmt.Sprintf("%s|%v", v, err)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":"sb-new"}`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	keys := newStaticKey(t)
	resolver, _ := appauth.NewStaticResolver("broker=" + crypto.PubkeyToAddress(keys.PublicKey).Hex())
	h := NewHandler(daytona.NewClient(srv.URL, "key"), &mockBilling{}, nil, nil, nil, nil, nil, nil, nil, "", nil, "", rdb, zap.NewNop(), "", nil, nil, 0)
	h.Account = &AccountRoute{Ledger: acctusage.NewLedger(rdb), Rate: accountTestRate}
	r := gin.New()
	walletMw := auth.MiddlewareWithOptions(rdb, auth.Options{})
	group := r.Group("/api", auth.AppOrWalletMiddleware(walletMw, rdb, "provider-app", resolver, func(id string) bool { return id == "broker" }, time.Now))
	h.Register(group)

	payloadJSON, _ := json.Marshal(createPayload("o-probe"))
	hdr, err := appauth.Sign(keys, "broker", "provider-app", http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), payloadJSON, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/sandbox", strings.NewReader(`{"snapshot":"snap-x"}`))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	mu.Lock()
	snapshot := probeVal
	mu.Unlock()
	parts := strings.SplitN(snapshot, "|", 2)
	var led orderLedger
	if strings.TrimSpace(parts[0]) == "" || parts[1] == "nil" {
		t.Fatalf("the order ledger record must exist before Daytona is called; probe saw %q", snapshot)
	}
	if err := json.Unmarshal([]byte(parts[0]), &led); err != nil {
		t.Fatalf("the order record must be the ledger JSON, got %q", parts[0])
	}
	if led.State != orderStateInFlight || led.OrderID != "o-probe" || led.Rate != "1000:2000:3000" {
		t.Errorf("probe record: %+v", led)
	}
	var create map[string]any
	if err := json.Unmarshal(createBody, &create); err != nil {
		t.Fatalf("the Daytona create request must be JSON, got %q", createBody)
	}
	labels, _ := create["labels"].(map[string]any)
	if labels == nil {
		t.Fatalf("the protected labels must be in the Daytona create request, got %q", createBody)
	}
	if labels[ownerLabel] != "acct:acc-1" || labels[billingLabel] != "account" ||
		labels[orderLabel] != "o-probe" || labels[principalLabel] != "p1" || labels[keyLabel] != "0xk" ||
		labels[rateLabel] != "1000:2000:3000" {
		t.Errorf("protected labels in the create request: %v", labels)
	}
}

func TestAllThreeCallerKindsOnEveryIdRoute(t *testing.T) {
	routes := []struct {
		name       string
		method     string
		path       string
		appPayload map[string]any
		wantWallet int
		wantAdmin  int
		wantApp    int
	}{
		{"get", http.MethodGet, "/api/sandbox/sb-r", nil, http.StatusForbidden, http.StatusOK, http.StatusOK},
		{"delete", http.MethodDelete, "/api/sandbox/sb-r", nil, http.StatusForbidden, http.StatusOK, http.StatusOK},
		{"start", http.MethodPost, "/api/sandbox/sb-r/start", withRatePayload(), http.StatusForbidden, http.StatusForbidden, http.StatusOK},
		{"stop", http.MethodPost, "/api/sandbox/sb-r/stop", basePayload(), http.StatusForbidden, http.StatusOK, http.StatusOK},
		{"archive", http.MethodPost, "/api/sandbox/sb-r/archive", basePayload(), http.StatusForbidden, http.StatusOK, http.StatusOK},
		{"ensure-billing", http.MethodPost, "/api/sandbox/sb-r/ensure-billing", basePayload(), http.StatusForbidden, http.StatusOK, http.StatusForbidden},
		{"ssh-access", http.MethodPost, "/api/sandbox/sb-r/ssh-access", basePayload(), http.StatusForbidden, http.StatusForbidden, http.StatusForbidden},
		{"labels", http.MethodPut, "/api/sandbox/sb-r/labels", basePayload(), http.StatusForbidden, http.StatusForbidden, http.StatusForbidden},
		{"usage", http.MethodGet, "/api/sandbox/sb-r/usage", basePayload(), http.StatusForbidden, http.StatusServiceUnavailable, http.StatusForbidden},
		{"ports", http.MethodGet, "/api/sandbox/sb-r/ports/8080/preview-url", basePayload(), http.StatusForbidden, http.StatusForbidden, http.StatusForbidden},
		{"force-stop", http.MethodPost, "/api/sandbox/sb-r/force-stop", basePayload(), http.StatusForbidden, http.StatusOK, http.StatusForbidden},
		{"force", http.MethodDelete, "/api/sandbox/sb-r/force", basePayload(), http.StatusForbidden, http.StatusOK, http.StatusForbidden},
		{"toolbox", http.MethodGet, "/api/toolbox/sb-r/x", basePayload(), http.StatusForbidden, http.StatusForbidden, http.StatusForbidden},
	}

	for _, rt := range routes {
		t.Run(rt.name, func(t *testing.T) {
			sb := accountSandbox("sb-r")
			walletKey, _ := crypto.GenerateKey()
			adminKey2, _ := crypto.GenerateKey()
			rWallet, _ := newSeparationEngine(t, []daytona.Sandbox{sb}, walletKey, nil)
			if w := doWalletRequest(t, rWallet, walletKey, rt.method, rt.path); w.Code != rt.wantWallet {
				t.Errorf("wallet-noAdmin: got %d want %d", w.Code, rt.wantWallet)
			}
			rAdmin, _ := newSeparationEngine(t, []daytona.Sandbox{sb}, adminKey2, []string{crypto.PubkeyToAddress(adminKey2.PublicKey).Hex()})
			if w := doWalletRequest(t, rAdmin, adminKey2, rt.method, rt.path); w.Code != rt.wantAdmin {
				t.Errorf("admin: got %d want %d", w.Code, rt.wantAdmin)
			}
			f := newAccountRouteFixture(t, []daytona.Sandbox{sb})
			if err := f.rdb.Set(context.Background(), "acct:report:last_ok", time.Now().Unix(), 0).Err(); err != nil {
				t.Fatal(err)
			}
			payload := rt.appPayload
			if payload == nil {
				payload = basePayload()
			}
			if w := f.do(t, rt.method, rt.path, nil, payload); w.Code != rt.wantApp {
				t.Errorf("app caller: got %d want %d (%s)", w.Code, rt.wantApp, w.Body.String())
			}
		})
	}
}

func TestAppRequestOutsideAccountRoutesForbiddenEarly(t *testing.T) {
	sb := accountSandbox("sb-r")
	routes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/balance"},
		{http.MethodPost, "/api/grants"},
		{http.MethodPost, "/api/snapshots"},
		{http.MethodPost, "/api/archive-all"},
		{http.MethodGet, "/api/sessions"},
		{http.MethodGet, "/api/toolbox/sb-r/x"},
		{http.MethodPost, "/api/sandbox/sb-r/labels"},
		{http.MethodPost, "/api/sandbox/sb-r/force-stop"},
		{http.MethodPost, "/api/sandbox/sb-r/ssh-access"},
		{http.MethodGet, "/api/sandbox/paginated"},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			f := newAccountRouteFixture(t, []daytona.Sandbox{sb})
			if err := f.rdb.Set(context.Background(), "acct:report:last_ok", time.Now().Unix(), 0).Err(); err != nil {
				t.Fatal(err)
			}
			w := f.do(t, rt.method, rt.path, nil, basePayload())
			if w.Code != http.StatusForbidden {
				t.Errorf("an app-signed request outside the account route must 403 before any wallet handler: got %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func withRatePayload() map[string]any {
	p := basePayload()
	p["rate"] = accountTestRate
	return p
}

func doPlainRequest(r *gin.Engine, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}
