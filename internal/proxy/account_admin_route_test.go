package proxy

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/auth"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/events"
	"github.com/alicebob/miniredis/v2"
	miniredisserver "github.com/alicebob/miniredis/v2/server"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

type frameLister struct {
	frames [][]daytona.Sandbox
	calls  int
}

func (l *frameLister) ListSandboxes(context.Context) ([]daytona.Sandbox, error) {
	if len(l.frames) == 0 {
		return nil, nil
	}
	if l.calls >= len(l.frames) {
		return l.frames[len(l.frames)-1], nil
	}
	l.calls++
	return l.frames[l.calls-1], nil
}

type wallClockNow struct{}

func (wallClockNow) Now() time.Time { return time.Now() }

type adminFixture struct {
	h        *Handler
	r        *gin.Engine
	mr       *miniredis.Miniredis
	rdb      *redis.Client
	ledger   *acctusage.Ledger
	sampler  *acctusage.Sampler
	adminKey *ecdsa.PrivateKey
	otherKey *ecdsa.PrivateKey
	badKey   *ecdsa.PrivateKey
}

type stubSandboxGetter struct {
	state string
	err   error
}

func (g stubSandboxGetter) GetSandbox(context.Context, string) (*daytona.Sandbox, error) {
	if g.err != nil {
		return nil, g.err
	}
	if g.state == "" {
		return nil, daytona.ErrNotFound
	}
	return &daytona.Sandbox{ID: "sb-live", State: g.state}, nil
}

type retireStopRecorder struct {
	mu    sync.Mutex
	calls []string
}

func (r *retireStopRecorder) queueStop(_ context.Context, sandboxID, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, sandboxID+"|"+reason)
	return nil
}

func (r *retireStopRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func newAdminFixture(t *testing.T, frames [][]daytona.Sandbox) *adminFixture {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	srv, _ := mockDaytona(t, nil)
	adminKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	ledger := acctusage.NewLedger(rdb)
	sampler := acctusage.NewSampler(ledger, &frameLister{frames: frames}, wallClockNow{}, zap.NewNop(), nil)
	sampler.Lookup = stubSandboxGetter{err: fmt.Errorf("daytona GetSandbox: dial tcp: connection refused")}
	h := NewHandler(daytona.NewClient(srv.URL, "key"), &mockBilling{}, nil, nil, nil, nil, nil, nil, nil, "", []string{crypto.PubkeyToAddress(adminKey.PublicKey).Hex()}, "", rdb, zap.NewNop(), "", nil, nil, 0)
	h.Account = &AccountRoute{Ledger: ledger, Rate: accountTestRate}
	h.Account.Retire = sampler.RetireOrder
	h.Account.Orders = sampler.Orders
	r := gin.New()
	walletMw := auth.MiddlewareWithOptions(rdb, auth.Options{ProviderAddress: adminFixtureProvider})
	group := r.Group("/api", auth.AppOrWalletMiddleware(walletMw, rdb, "provider-app", nil, nil, func(string) bool { return false }, time.Now))
	h.Register(group)
	return &adminFixture{h: h, r: r, mr: mr, rdb: rdb, ledger: ledger, sampler: sampler, adminKey: adminKey, otherKey: otherKey}
}

func nonceFor(t *testing.T) string {
	t.Helper()
	b := make([]byte, 12)
	rand.Read(b) //nolint:errcheck
	return hex.EncodeToString(b)
}

const adminFixtureProvider = "0x47a8C0Ca5cCEC440b17fd859Dee6a72438aCc31e"

func (f *adminFixture) walletDo(t *testing.T, key *ecdsa.PrivateKey, method, path string, body []byte, bind bool, resourceID string) *httptest.ResponseRecorder {
	t.Helper()
	sr := auth.SignedRequest{
		Action: method + ":" + path, ExpiresAt: time.Now().Add(2 * time.Minute).Unix(),
		Nonce: nonceFor(t), Payload: json.RawMessage("{}"), ResourceID: resourceID,
		Provider: adminFixtureProvider,
	}
	if bind {
		sum := sha256.Sum256(body)
		sr.BodySHA256 = hex.EncodeToString(sum[:])
	}
	msg, err := json.Marshal(sr)
	if err != nil {
		t.Fatal(err)
	}
	hash := auth.HashMessage(msg)
	sig, err := crypto.Sign(hash, key)
	if err != nil {
		t.Fatal(err)
	}
	sig[64] += 27
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("X-Wallet-Address", crypto.PubkeyToAddress(key.PublicKey).Hex())
	req.Header.Set("X-Signed-Message", base64.StdEncoding.EncodeToString(msg))
	req.Header.Set("X-Wallet-Signature", "0x"+hex.EncodeToString(sig))
	f.r.ServeHTTP(w, req)
	return w
}

func (f *adminFixture) walletDoWithoutProvider(t *testing.T, key *ecdsa.PrivateKey, method, path string, body []byte, bind bool, resourceID string) *httptest.ResponseRecorder {
	t.Helper()
	sr := auth.SignedRequest{
		Action: method + ":" + path, ExpiresAt: time.Now().Add(2 * time.Minute).Unix(),
		Nonce: nonceFor(t), Payload: json.RawMessage("{}"), ResourceID: resourceID,
	}
	if bind {
		sum := sha256.Sum256(body)
		sr.BodySHA256 = hex.EncodeToString(sum[:])
	}
	msg, err := json.Marshal(sr)
	if err != nil {
		t.Fatal(err)
	}
	hash := auth.HashMessage(msg)
	sig, err := crypto.Sign(hash, key)
	if err != nil {
		t.Fatal(err)
	}
	sig[64] += 27
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("X-Wallet-Address", crypto.PubkeyToAddress(key.PublicKey).Hex())
	req.Header.Set("X-Signed-Message", base64.StdEncoding.EncodeToString(msg))
	req.Header.Set("X-Wallet-Signature", "0x"+hex.EncodeToString(sig))
	f.r.ServeHTTP(w, req)
	return w
}

func seedAccountRecord(t *testing.T, f *adminFixture, orderID, sandboxID string) {
	t.Helper()
	if err := f.ledger.Create(context.Background(), acctusage.Record{
		SandboxID: sandboxID, OrderID: orderID, AccountID: "acc-1",
		Rate: "1000:2000:3000", CPU: 2, MemGB: 4, DiskGB: 10,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.SetOrderCreated(context.Background(), orderID, sandboxID); err != nil {
		t.Fatal(err)
	}
}

func TestAdminRetireClosesAStuckRecord(t *testing.T) {
	f := newAdminFixture(t, [][]daytona.Sandbox{{}})
	seedAccountRecord(t, f, "o-stuck", "sb-stuck")
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.sampler.Lookup = stubSandboxGetter{}

	body, _ := json.Marshal(map[string]string{"reason": "operator note"})
	w := f.walletDo(t, f.adminKey, http.MethodPost, "/api/account/orders/o-stuck/retire", body, true, "o-stuck")
	if w.Code != http.StatusOK {
		t.Fatalf("retire of a stuck record must succeed, got %d: %s", w.Code, w.Body.String())
	}
	rec, err := f.ledger.Get(context.Background(), "sb-stuck")
	if err != nil || !rec.Closed {
		t.Fatalf("the record must be closed after retire, got %+v %v", rec, err)
	}
	if order, ok, _ := f.ledger.OrderState(context.Background(), "o-stuck"); !ok || order.State != "closed" {
		t.Fatalf("the order key must be closed after retire, got %+v %v", order, ok)
	}
	now := time.Now().Unix()
	windows, err := f.ledger.QueuedWindows(context.Background(), 0, now+60)
	if err != nil {
		t.Fatal(err)
	}
	closedItems := 0
	for _, win := range windows {
		if win.Closed && win.RunSecs == 0 {
			closedItems++
		}
	}
	if closedItems != 1 {
		t.Fatalf("retire must queue exactly one closed item with no run seconds, got %d", closedItems)
	}
	list, err := events.List(context.Background(), f.rdb)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range list {
		if e.Type == "order_retired" && e.Message == "operator note" && e.SandboxID == "sb-stuck" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the retire reason must reach the audit log, got %+v", list)
	}
}

func TestAdminRetireRefusedWhileTheSandboxIsRunning(t *testing.T) {
	f := newAdminFixture(t, [][]daytona.Sandbox{{}})
	seedAccountRecord(t, f, "o-live", "sb-live")
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.sampler.Lookup = stubSandboxGetter{state: "started"}

	body, _ := json.Marshal(map[string]string{"reason": "no"})
	w := f.walletDo(t, f.adminKey, http.MethodPost, "/api/account/orders/o-live/retire", body, true, "o-live")
	if w.Code != http.StatusConflict {
		t.Fatalf("retire of a running sandbox must be refused with 409, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Error string `json:"error"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Error != "sandbox_exists" || resp.State != "started" {
		t.Fatalf("the refusal must name sandbox_exists with the sandbox's state, got %s", w.Body.String())
	}
}

func TestAdminRetireForceClosesAndReportsTheQueuedStop(t *testing.T) {
	f := newAdminFixture(t, [][]daytona.Sandbox{{}})
	seedAccountRecord(t, f, "o-live", "sb-live")
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.sampler.Lookup = stubSandboxGetter{state: "started"}
	stops := &retireStopRecorder{}
	f.sampler.QueueStop = stops.queueStop

	body, _ := json.Marshal(map[string]any{"reason": "operator note", "force": true})
	w := f.walletDo(t, f.adminKey, http.MethodPost, "/api/account/orders/o-live/retire", body, true, "o-live")
	if w.Code != http.StatusOK {
		t.Fatalf("a forced retire must close the order, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		StopQueued bool `json:"stop_queued"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || !resp.StopQueued {
		t.Fatalf("the response must say a stop was queued, got %s", w.Body.String())
	}
	if got := stops.snapshot(); len(got) != 1 || got[0] != "sb-live|order_closed" {
		t.Fatalf("a forced retire must queue exactly one stop, got %v", got)
	}
	rec, err := f.ledger.Get(context.Background(), "sb-live")
	if err != nil || !rec.Closed {
		t.Fatalf("a forced retire must close the record, got %+v %v", rec, err)
	}
	list, err := events.List(context.Background(), f.rdb)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range list {
		if e.Type == "order_retired" && e.SandboxID == "sb-live" && strings.Contains(e.Message, "a stop was queued") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the audit entry must say a stop was queued, got %+v", list)
	}
}

func TestAdminRetireRefusesAnUnboundSignature(t *testing.T) {
	f := newAdminFixture(t, [][]daytona.Sandbox{{}})
	seedAccountRecord(t, f, "o-stuck", "sb-stuck")
	body, _ := json.Marshal(map[string]string{"reason": "no"})
	w := f.walletDo(t, f.adminKey, http.MethodPost, "/api/account/orders/o-stuck/retire", body, false, "o-stuck")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("an unbound signature must be refused, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAdminRetireRefusesANonAdmin(t *testing.T) {
	f := newAdminFixture(t, [][]daytona.Sandbox{{}})
	seedAccountRecord(t, f, "o-stuck", "sb-stuck")
	body, _ := json.Marshal(map[string]string{"reason": "no"})
	w := f.walletDo(t, f.otherKey, http.MethodPost, "/api/account/orders/o-stuck/retire", body, true, "o-stuck")
	if w.Code != http.StatusForbidden {
		t.Fatalf("a non-admin signature must be refused, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAdminOrdersListShowsTheStuckRecord(t *testing.T) {
	f := newAdminFixture(t, [][]daytona.Sandbox{{}})
	seedAccountRecord(t, f, "o-stuck", "sb-stuck")
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}

	w := f.walletDo(t, f.adminKey, http.MethodGet, "/api/account/orders", nil, false, "")
	if w.Code != http.StatusOK {
		t.Fatalf("the admin order list must answer, got %d: %s", w.Code, w.Body.String())
	}
	var body struct {
		Orders []struct {
			OrderID      string `json:"order_id"`
			SandboxID    string `json:"sandbox_id"`
			AccountID    string `json:"account_id"`
			State        string `json:"state"`
			LastSampleAt int64  `json:"last_sample_at"`
			MissingSince int64  `json:"missing_since"`
			Closed       bool   `json:"closed"`
		} `json:"orders"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var stuck *struct {
		OrderID      string `json:"order_id"`
		SandboxID    string `json:"sandbox_id"`
		AccountID    string `json:"account_id"`
		State        string `json:"state"`
		LastSampleAt int64  `json:"last_sample_at"`
		MissingSince int64  `json:"missing_since"`
		Closed       bool   `json:"closed"`
	}
	for i := range body.Orders {
		if body.Orders[i].OrderID == "o-stuck" {
			stuck = &body.Orders[i]
		}
	}
	if stuck == nil {
		t.Fatalf("the stuck record must be listed, got %s", w.Body.String())
	}
	if stuck.SandboxID != "sb-stuck" || stuck.AccountID != "acc-1" || stuck.State != "created" || stuck.Closed || stuck.MissingSince == 0 {
		t.Fatalf("the stuck record must show sandbox, account, state and missing-since, got %+v", stuck)
	}
}

func TestAdminOrdersRefuseANonAdmin(t *testing.T) {
	f := newAdminFixture(t, [][]daytona.Sandbox{{}})
	w := f.walletDo(t, f.otherKey, http.MethodGet, "/api/account/orders", nil, false, "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("a non-admin must not list orders, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAccountRoutesAnswer404WhenTheAppRouteIsUnset(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	srv, _ := mockDaytona(t, nil)
	key, _ := crypto.GenerateKey()
	h := NewHandler(daytona.NewClient(srv.URL, "key"), &mockBilling{}, nil, nil, nil, nil, nil, nil, nil, "", []string{crypto.PubkeyToAddress(key.PublicKey).Hex()}, "", rdb, zap.NewNop(), "", nil, nil, 0)
	r := gin.New()
	walletMw := auth.MiddlewareWithOptions(rdb, auth.Options{ProviderAddress: adminFixtureProvider})
	group := r.Group("/api", auth.AppOrWalletMiddleware(walletMw, rdb, "provider-app", nil, nil, func(string) bool { return false }, time.Now))
	h.Register(group)
	f := &adminFixture{h: h, r: r, rdb: rdb, adminKey: key}

	w := f.walletDo(t, key, http.MethodGet, "/api/account/orders", nil, false, "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("the order list must answer 404 with the app route unset, got %d", w.Code)
	}
	body, _ := json.Marshal(map[string]string{"reason": "no"})
	w = f.walletDo(t, key, http.MethodPost, "/api/account/orders/o-x/retire", body, true, "o-x")
	if w.Code != http.StatusNotFound {
		t.Fatalf("retire must answer 404 with the app route unset, got %d", w.Code)
	}
}

func TestAdminRetireAnswersServiceUnavailableWhenTheSamplerIsBusy(t *testing.T) {
	f := newAdminFixture(t, [][]daytona.Sandbox{{}})
	seedAccountRecord(t, f, "o-busy", "sb-busy")
	f.h.Account.Retire = func(context.Context, acctusage.RetireRequest) (*acctusage.RetireResult, error) {
		return nil, acctusage.ErrLockBusy
	}
	body, _ := json.Marshal(map[string]string{"reason": "no"})
	w := f.walletDo(t, f.adminKey, http.MethodPost, "/api/account/orders/o-busy/retire", body, true, "o-busy")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("retire while the sampler is busy must answer 503, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAdminRetireWithAFailingStoreSaysWhetherItIsRecorded(t *testing.T) {
	for _, tc := range []struct {
		failing string
		code    int
	}{
		{"acct", http.StatusServiceUnavailable},
		{"acct:win:", http.StatusInternalServerError},
	} {
		f := newAdminFixture(t, [][]daytona.Sandbox{{}})
		seedAccountRecord(t, f, "o-fail", "sb-fail")
		if err := f.sampler.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		f.sampler.Lookup = stubSandboxGetter{}
		fail := true
		f.mr.Server().SetPreHook(func(c *miniredisserver.Peer, cmd string, args ...string) bool {
			if fail && len(args) > 0 && strings.HasPrefix(args[0], tc.failing) &&
				(strings.EqualFold(cmd, "set") || strings.EqualFold(cmd, "zadd") || strings.EqualFold(cmd, "del")) {
				c.WriteError("WRITEDOWN the store is down")
				return true
			}
			return false
		})
		body, _ := json.Marshal(map[string]string{"reason": "no"})
		w := f.walletDo(t, f.adminKey, http.MethodPost, "/api/account/orders/o-fail/retire", body, true, "o-fail")
		if w.Code != tc.code {
			t.Fatalf("writes to %s* fail: want %d, got %d: %s", tc.failing, tc.code, w.Code, w.Body.String())
		}
		for _, e := range auditEntries(f) {
			if e.Type == events.TypeOrderRetired {
				t.Fatalf("a failed close must write no retired audit entry, got %+v", e)
			}
		}
		rec, err := f.ledger.Get(context.Background(), "sb-fail")
		if err != nil || rec.Closed {
			t.Fatalf("a failed close must leave the record open, got %+v %v", rec, err)
		}
		fail = false
		w = f.walletDo(t, f.adminKey, http.MethodPost, "/api/account/orders/o-fail/retire", body, true, "o-fail")
		if w.Code != http.StatusOK {
			t.Fatalf("the retry must succeed once the store is back, got %d: %s", w.Code, w.Body.String())
		}
		rec, err = f.ledger.Get(context.Background(), "sb-fail")
		if err != nil || !rec.Closed {
			t.Fatalf("the retry must close the record, got %+v %v", rec, err)
		}
	}
}

func TestAdminRetireRequiresTheProviderInTheSignedMessage(t *testing.T) {
	f := newAdminFixture(t, [][]daytona.Sandbox{{}})
	seedAccountRecord(t, f, "o-prov", "sb-prov")
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.sampler.Lookup = stubSandboxGetter{}
	body, _ := json.Marshal(map[string]string{"reason": "no"})
	w := f.walletDoWithoutProvider(t, f.adminKey, http.MethodPost, "/api/account/orders/o-prov/retire", body, true, "o-prov")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("retire without the provider in the signed message must answer 401, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAdminRetireAnswers404WhenTheSamplerIsMissing(t *testing.T) {
	f := newAdminFixture(t, [][]daytona.Sandbox{{}})
	seedAccountRecord(t, f, "o-x", "sb-x")
	f.h.Account.Retire = nil
	body, _ := json.Marshal(map[string]string{"reason": "no"})
	w := f.walletDo(t, f.adminKey, http.MethodPost, "/api/account/orders/o-x/retire", body, true, "o-x")
	if w.Code != http.StatusNotFound {
		t.Fatalf("retire on a provider without the sampler must answer 404, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAdminRetireRefusesAnAppSignedRequest(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	srv, _ := mockDaytona(t, nil)
	adminKey, _ := crypto.GenerateKey()
	keys := newStaticKey(t)
	resolver, _ := appauth.NewStaticResolver("broker=" + crypto.PubkeyToAddress(keys.PublicKey).Hex())
	ledger := acctusage.NewLedger(rdb)
	h := NewHandler(daytona.NewClient(srv.URL, "key"), &mockBilling{}, nil, nil, nil, nil, nil, nil, nil, "", []string{crypto.PubkeyToAddress(adminKey.PublicKey).Hex()}, "", rdb, zap.NewNop(), "", nil, nil, 0)
	h.Account = &AccountRoute{Ledger: ledger, Rate: accountTestRate}
	r := gin.New()
	walletMw := auth.MiddlewareWithOptions(rdb, auth.Options{ProviderAddress: adminFixtureProvider})
	group := r.Group("/api", auth.AppOrWalletMiddleware(walletMw, rdb, "provider-app", resolver, resolver, func(id string) bool { return id == "broker" }, time.Now))
	h.Register(group)
	body := []byte(`{"reason":"no"}`)
	hdr, err := appauth.Sign(keys, "broker", "provider-app", http.MethodPost, "/api/account/orders/o-app/retire", body, []byte(`{}`), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/account/orders/o-app/retire", bytes.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("an app-signed retire must answer 403, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAdminRetireRefusesASignedResourceForAnotherOrder(t *testing.T) {
	f := newAdminFixture(t, [][]daytona.Sandbox{{}})
	seedAccountRecord(t, f, "o-res", "sb-res")
	body, _ := json.Marshal(map[string]string{"reason": "no"})
	w := f.walletDo(t, f.adminKey, http.MethodPost, "/api/account/orders/o-res/retire", body, true, "o-other")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("a signed resource id that is not the order must answer 401, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAdminOrdersIncludeTheTruncatedFlag(t *testing.T) {
	f := newAdminFixture(t, [][]daytona.Sandbox{{}})
	seedAccountRecord(t, f, "o-stuck", "sb-stuck")
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	w := f.walletDo(t, f.adminKey, http.MethodGet, "/api/account/orders", nil, false, "")
	if w.Code != http.StatusOK {
		t.Fatalf("the admin order list must answer, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"truncated":false`) {
		t.Fatalf("the order list must carry an explicit truncated flag, got %s", w.Body.String())
	}
}
