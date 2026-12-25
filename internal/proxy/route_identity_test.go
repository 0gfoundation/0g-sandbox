package proxy

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

type routeIdentityResolver struct {
	mu     sync.Mutex
	signer common.Address
	err    error
}

func (r *routeIdentityResolver) Resolve(_ context.Context, _ string) (common.Address, []string, time.Time, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return common.Address{}, nil, time.Time{}, r.err
	}
	return r.signer, []string{"aabb"}, time.Now().Add(time.Minute), nil
}

func (r *routeIdentityResolver) setErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

func (r *routeIdentityResolver) setSigner(signer common.Address) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.signer = signer
}

type routeIdentityFixture struct {
	r       *gin.Engine
	h       *Handler
	rdb     *redis.Client
	appKey  *ecKey
	current *routeIdentityResolver
	known   *routeIdentityResolver
}

func newRouteIdentityFixture(t *testing.T, current, known *routeIdentityResolver) *routeIdentityFixture {
	t.Helper()
	rt := newEnterRuntime(t, []daytona.Sandbox{{ID: "sb-a", State: "started", Labels: map[string]string{
		ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-1", rateLabel: "1000:2000:3000"}}})
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	appKey := newStaticKey(t)
	known.setSigner(crypto.PubkeyToAddress(appKey.PublicKey))
	dtona := daytona.NewClient(rt.srv.URL, "key")
	h := NewHandler(dtona, &mockBilling{}, nil, nil, nil, nil, nil, nil, nil, "", nil, "", rdb, zap.NewNop(), "", nil, nil, 0)
	h.Account = &AccountRoute{Ledger: acctusage.NewLedger(rdb), Rate: accountTestRate}
	r := gin.New()
	walletMw := auth.MiddlewareWithOptions(rdb, auth.Options{})
	group := r.Group("/api", auth.AppOrWalletMiddlewareWithKnown(walletMw, rdb, "provider-app", current, known, func(id string) bool { return id == "broker" }, time.Now))
	h.Register(group)
	return &routeIdentityFixture{r: r, h: h, rdb: rdb, appKey: appKey, current: current, known: known}
}

func (f *routeIdentityFixture) do(t *testing.T, method, path string, payload map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	payloadJSON, _ := json.Marshal(payload)
	hdr, err := appauth.Sign(f.appKey, "broker", "provider-app", method, path, nil, payloadJSON, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.r.ServeHTTP(w, req)
	return w
}

func TestRouteIdentityKnownRoutesServeWhileCurrentLookupFails(t *testing.T) {
	current := &routeIdentityResolver{}
	known := &routeIdentityResolver{}
	current.setErr(errors.New("tapp away"))
	f := newRouteIdentityFixture(t, current, known)
	if err := f.h.Account.Ledger.Create(context.Background(), acctusage.Record{SandboxID: "sb-a", OrderID: "o-1", AccountID: "acc-1", Rate: "1000:2000:3000"}); err != nil {
		t.Fatal(err)
	}
	if err := f.rdb.Set(context.Background(), "acctorder:o-1", "sb-a", 0).Err(); err != nil {
		t.Fatal(err)
	}
	routes := []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodGet, "/api/sandbox", http.StatusOK},
		{http.MethodGet, "/api/sandbox/sb-a", http.StatusOK},
		{http.MethodPost, "/api/sandbox/sb-a/stop", http.StatusOK},
		{http.MethodPost, "/api/sandbox/sb-a/archive", http.StatusOK},
		{http.MethodDelete, "/api/sandbox/sb-a", http.StatusOK},
		{http.MethodPost, "/api/sandbox/sb-a/ssh-access", http.StatusOK},
		{http.MethodGet, "/api/toolbox/sb-a/x", 218},
	}
	for _, route := range routes {
		w := f.do(t, route.method, route.path, basePayload())
		if w.Code != route.want {
			t.Errorf("%s %s while the lookup is away: got %d want %d (%s)", route.method, route.path, w.Code, route.want, w.Body.String())
		}
	}
	for _, route := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/sandbox"},
		{http.MethodPost, "/api/sandbox/sb-a/start"},
		{http.MethodPost, "/api/grants"},
	} {
		w := f.do(t, route.method, route.path, basePayload())
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "identity lookup failed") {
			t.Errorf("%s %s must answer 503 identity lookup failed, got %d (%s)", route.method, route.path, w.Code, w.Body.String())
		}
	}
}

func TestRouteIdentityNotFoundRefusesEveryRoute(t *testing.T) {
	current := &routeIdentityResolver{}
	known := &routeIdentityResolver{}
	current.setErr(tee.NotVerified(errors.New("tee: ResolveAppIdentity: notfound")))
	known.setErr(tee.NotVerified(errors.New("tee: ResolveAppIdentity: notfound")))
	f := newRouteIdentityFixture(t, current, known)
	for _, route := range []string{
		"/api/sandbox", "/api/sandbox/sb-a", "/api/sandbox/sb-a/stop", "/api/sandbox/sb-a/archive",
		"/api/sandbox/sb-a/ssh-access", "/api/toolbox/sb-a/x",
	} {
		method := http.MethodGet
		if strings.Contains(route, "stop") || strings.Contains(route, "archive") || strings.Contains(route, "ssh-access") {
			method = http.MethodPost
		}
		w := f.do(t, method, route, basePayload())
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s with NotFound must answer 503, got %d (%s)", method, route, w.Code, w.Body.String())
		}
	}
	w := f.do(t, http.MethodDelete, "/api/sandbox/sb-a", basePayload())
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("DELETE /api/sandbox/sb-a with NotFound must answer 503, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestRouteIdentityRefusesTheOldSignerAfterAnotherOneWasNamed(t *testing.T) {
	current := &routeIdentityResolver{}
	known := &routeIdentityResolver{}
	current.setErr(errors.New("tapp away"))
	f := newRouteIdentityFixture(t, current, known)
	w := f.do(t, http.MethodGet, "/api/sandbox", basePayload())
	if w.Code != http.StatusOK {
		t.Fatalf("the old signer's request must serve first: %d (%s)", w.Code, w.Body.String())
	}
	known.setSigner(common.HexToAddress("0x1212121212121212121212121212121212121212"))
	w = f.do(t, http.MethodGet, "/api/sandbox", basePayload())
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("a request signed by the old signer after another one was named must answer 401, got %d (%s)", w.Code, w.Body.String())
	}
}
