package proxy

import (
	"encoding/json"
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
	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

const sshAccessBody = `{"token":"tok-1","expiresAt":"2026-12-24T00:00:00Z","sshCommand":"ssh -p 2222 root@localhost -tt"}`

type enterRuntime struct {
	answerAs   string
	srv        *httptest.Server
	mu         sync.Mutex
	seen       []string
	lastHeader http.Header
	lastLen    int64
	lookupFail bool
	toolboxFn  func(http.ResponseWriter, *http.Request)
}

func (rt *enterRuntime) record(r *http.Request) {
	rt.mu.Lock()
	rt.seen = append(rt.seen, r.Method+" "+r.URL.RequestURI())
	rt.lastHeader = r.Header.Clone()
	rt.lastLen = r.ContentLength
	rt.mu.Unlock()
}

func (rt *enterRuntime) reset() {
	rt.mu.Lock()
	rt.seen = nil
	rt.mu.Unlock()
}

func (rt *enterRuntime) requests() []string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return append([]string(nil), rt.seen...)
}

func (rt *enterRuntime) forwardedHeader() http.Header {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.lastHeader
}

func (rt *enterRuntime) forwardedLength() int64 {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.lastLen
}

func newEnterRuntime(t *testing.T, sandboxes []daytona.Sandbox) *enterRuntime {
	t.Helper()
	byID := map[string]daytona.Sandbox{}
	for _, s := range sandboxes {
		byID[s.ID] = s
	}
	rt := &enterRuntime{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/sandbox", func(w http.ResponseWriter, r *http.Request) {
		rt.record(r)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(struct {
			Items      []daytona.Sandbox `json:"items"`
			NextCursor string            `json:"nextCursor"`
		}{Items: sandboxes}) //nolint:errcheck
	})
	mux.HandleFunc("GET /api/sandbox/", func(w http.ResponseWriter, r *http.Request) {
		rt.record(r)
		if rt.lookupFail {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		sb, ok := byID[r.URL.Path[len("/api/sandbox/"):]]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if rt.answerAs != "" {
			sb.ID = rt.answerAs
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(sb) //nolint:errcheck
	})
	mux.HandleFunc("POST /api/sandbox/", func(w http.ResponseWriter, r *http.Request) {
		rt.record(r)
		if strings.HasSuffix(r.URL.Path, "/ssh-access") {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(sshAccessBody)) //nolint:errcheck
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/toolbox/", func(w http.ResponseWriter, r *http.Request) {
		rt.record(r)
		if rt.toolboxFn != nil {
			rt.toolboxFn(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("X-Toolbox-Marker", "marker-9")
		w.WriteHeader(218)
		w.Write([]byte("hello toolbox answer")) //nolint:errcheck
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		rt.record(r)
		w.WriteHeader(http.StatusOK)
	})
	rt.srv = httptest.NewServer(mux)
	t.Cleanup(rt.srv.Close)
	return rt
}

type enterFixture struct {
	rt        *enterRuntime
	r         *gin.Engine
	rdb       *redis.Client
	mr        *miniredis.Miniredis
	h         *Handler
	appKey    *ecKey
	walletKey *ecKey
}

func newEnterFixture(t *testing.T, sandboxes func(walletOwner string) []daytona.Sandbox) *enterFixture {
	t.Helper()
	walletKey := newStaticKey(t)
	var sbs []daytona.Sandbox
	if sandboxes != nil {
		sbs = sandboxes(crypto.PubkeyToAddress(walletKey.PublicKey).Hex())
	}
	rt := newEnterRuntime(t, sbs)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	dtona := daytona.NewClient(rt.srv.URL, "key")
	appKey := newStaticKey(t)
	resolver, _ := appauth.NewStaticResolver("broker=" + crypto.PubkeyToAddress(appKey.PublicKey).Hex())
	h := NewHandler(dtona, &mockBilling{}, nil, nil, nil, nil, nil, nil, nil, "", nil, "", rdb, zap.NewNop(), "", nil, nil, 0)
	h.Account = &AccountRoute{Ledger: acctusage.NewLedger(rdb), Rate: accountTestRate}
	r := gin.New()
	walletMw := auth.MiddlewareWithOptions(rdb, auth.Options{})
	group := r.Group("/api", auth.AppOrWalletMiddleware(walletMw, rdb, "provider-app", resolver, resolver, func(id string) bool { return id == "broker" }, time.Now))
	h.Register(group)
	return &enterFixture{rt: rt, r: r, rdb: rdb, mr: mr, h: h, appKey: appKey, walletKey: walletKey}
}

func (f *enterFixture) appDo(t *testing.T, method, signPath, requestPath string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	payloadJSON, _ := json.Marshal(basePayload())
	hdr, err := appauth.Sign(f.appKey, "broker", "provider-app", method, signPath, body, payloadJSON, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	var req *http.Request
	if body == nil {
		req = httptest.NewRequest(method, requestPath, nil)
	} else {
		req = httptest.NewRequest(method, requestPath, strings.NewReader(string(body)))
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	f.r.ServeHTTP(w, req)
	return w
}

func (f *enterFixture) walletDo(t *testing.T, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	return doWalletRequest(t, f.r, f.walletKey, method, path)
}

func TestAccountEnter_SSHBothRoutes(t *testing.T) {
	f := newEnterFixture(t, func(walletOwner string) []daytona.Sandbox {
		return []daytona.Sandbox{
			{ID: "sb-a", State: "started", Labels: map[string]string{
				ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-1"}},
			{ID: "sb-other", State: "started", Labels: map[string]string{
				ownerLabel: "acct:acc-2", billingLabel: "account", orderLabel: "o-2"}},
			{ID: "sb-wallet", State: "started", Labels: map[string]string{
				ownerLabel: walletOwner}},
			{ID: "sb-sealed", State: "started", Labels: map[string]string{
				ownerLabel: "acct:acc-1", billingLabel: "account", sealedLabel: "true"}},
			{ID: "sb-sealed-w", State: "started", Labels: map[string]string{
				ownerLabel: walletOwner, sealedLabel: "true"}},
		}
	})
	sealedAccountSb := daytona.Sandbox{Labels: map[string]string{sealedLabel: "true"}}
	sealedWalletSb := daytona.Sandbox{Labels: map[string]string{sealedLabel: "true"}}
	sealedAppStatus := http.StatusForbidden
	if !sealBlocksAccess(&sealedAccountSb) {
		sealedAppStatus = http.StatusOK
	}
	sealedWalletStatus := http.StatusForbidden
	if !sealBlocksAccess(&sealedWalletSb) {
		sealedWalletStatus = http.StatusOK
	}
	rows := []struct {
		name    string
		caller  string
		path    string
		want    int
		bodyHas string
		seen    []string
	}{
		{"app plain", "app", "/api/sandbox/sb-a/ssh-access", http.StatusOK, "tok-1",
			[]string{"GET /api/sandbox/sb-a", "POST /api/sandbox/sb-a/ssh-access"}},
		{"app other account", "app", "/api/sandbox/sb-other/ssh-access", http.StatusForbidden, "forbidden",
			[]string{"GET /api/sandbox/sb-other"}},
		{"app unknown", "app", "/api/sandbox/sb-none/ssh-access", http.StatusNotFound, "sandbox not found",
			[]string{"GET /api/sandbox/sb-none"}},
		{"app sealed", "app", "/api/sandbox/sb-sealed/ssh-access", sealedAppStatus, sealedBody(sealBlocksAccess(&sealedAccountSb)), sealedSeen(sealBlocksAccess(&sealedAccountSb), "sb-sealed")},
		{"wallet plain", "wallet", "/api/sandbox/sb-wallet/ssh-access", http.StatusOK, "tok-1",
			[]string{"GET /api/sandbox/sb-wallet", "GET /api/sandbox/sb-wallet", "POST /api/sandbox/sb-wallet/ssh-access"}},
		{"wallet on account sandbox", "wallet", "/api/sandbox/sb-a/ssh-access", http.StatusForbidden, "forbidden",
			[]string{"GET /api/sandbox/sb-a"}},
		{"wallet sealed", "wallet", "/api/sandbox/sb-sealed-w/ssh-access", sealedWalletStatus, sealedBody(sealBlocksAccess(&sealedWalletSb)), walletSealedSeen(sealBlocksAccess(&sealedWalletSb), "sb-sealed-w")},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			f.rt.reset()
			var w *httptest.ResponseRecorder
			if row.caller == "app" {
				w = f.appDo(t, http.MethodPost, row.path, row.path, nil)
			} else {
				w = f.walletDo(t, http.MethodPost, row.path)
			}
			if w.Code != row.want {
				t.Fatalf("got %d %s, want %d", w.Code, w.Body.String(), row.want)
			}
			if !strings.Contains(w.Body.String(), row.bodyHas) {
				t.Errorf("body %q must mention %q", w.Body.String(), row.bodyHas)
			}
			if got := f.rt.requests(); !equalStrings(got, row.seen) {
				t.Errorf("runtime saw %v, want %v", got, row.seen)
			}
		})
	}
}

func TestAccountEnter_SSHRuntimeDown(t *testing.T) {
	f := newEnterFixture(t, func(string) []daytona.Sandbox {
		return []daytona.Sandbox{{ID: "sb-a", State: "started", Labels: map[string]string{
			ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-1"}}}
	})
	f.rt.lookupFail = true
	w := f.appDo(t, http.MethodPost, "/api/sandbox/sb-a/ssh-access", "/api/sandbox/sb-a/ssh-access", nil)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "sandbox lookup failed") {
		t.Fatalf("lookup failure: got %d %s, want 503 lookup failed", w.Code, w.Body.String())
	}
	if got := f.rt.requests(); !equalStrings(got, []string{"GET /api/sandbox/sb-a"}) {
		t.Errorf("runtime saw %v, want only the lookup", got)
	}
	wallet := f.walletDo(t, http.MethodPost, "/api/sandbox/sb-a/ssh-access")
	if wallet.Code != http.StatusForbidden || !strings.Contains(wallet.Body.String(), "forbidden") {
		t.Errorf("wallet lookup failure must answer as today: got %d %s", wallet.Code, wallet.Body.String())
	}
}

func TestAccountEnter_SSHSignatureBoundToPath(t *testing.T) {
	f := newEnterFixture(t, func(string) []daytona.Sandbox {
		return []daytona.Sandbox{{ID: "sb-a", State: "started", Labels: map[string]string{
			ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-1"}}}
	})
	w := f.appDo(t, http.MethodPost, "/api/sandbox/sb-a/start", "/api/sandbox/sb-a/ssh-access", nil)
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "wrong action") {
		t.Fatalf("signature for another path: got %d %s, want 401 wrong action", w.Code, w.Body.String())
	}
	if got := f.rt.requests(); len(got) != 0 {
		t.Errorf("runtime saw %v, want nothing", got)
	}
}

func TestAccountEnter_SSHMethodNotAllowed(t *testing.T) {
	f := newEnterFixture(t, func(string) []daytona.Sandbox {
		return []daytona.Sandbox{{ID: "sb-a", State: "started", Labels: map[string]string{
			ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-1"}}}
	})
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		w := f.appDo(t, method, "/api/sandbox/sb-a/ssh-access", "/api/sandbox/sb-a/ssh-access", nil)
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s ssh-access: got %d %s, want 405", method, w.Code, w.Body.String())
		}
	}
}

func TestAccountEnter_SSHWritesNothingToRedis(t *testing.T) {
	f := newEnterFixture(t, func(string) []daytona.Sandbox {
		return []daytona.Sandbox{{ID: "sb-a", State: "started", Labels: map[string]string{
			ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-1"}}}
	})
	if w := f.appDo(t, http.MethodPost, "/api/sandbox/sb-a/ssh-access", "/api/sandbox/sb-a/ssh-access", nil); w.Code != http.StatusOK {
		t.Fatalf("ssh: %d %s", w.Code, w.Body.String())
	}
	for _, key := range f.mr.Keys() {
		if !strings.HasPrefix(key, "auth:appnonce:") {
			t.Errorf("ssh-access wrote Redis key %q", key)
		}
	}
}

func TestAccountEnter_SSHPassesRuntimeAnswerThrough(t *testing.T) {
	f := newEnterFixture(t, func(string) []daytona.Sandbox {
		return []daytona.Sandbox{{ID: "sb-a", State: "started", Labels: map[string]string{
			ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-1"}}}
	})
	w := f.appDo(t, http.MethodPost, "/api/sandbox/sb-a/ssh-access", "/api/sandbox/sb-a/ssh-access", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
	var got, want daytona.SSHAccess
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(sshAccessBody), &want); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("ssh answer: got %+v want %+v", got, want)
	}
	if lookups := countSandboxLookups(f.rt.requests()); lookups != 1 {
		t.Errorf("one sandbox lookup per request, saw %d", lookups)
	}
}

func TestWalletEnter_ParitySSH(t *testing.T) {
	f := newEnterFixture(t, func(walletOwner string) []daytona.Sandbox {
		return []daytona.Sandbox{{ID: "sb-w", State: "started", Labels: map[string]string{
			ownerLabel: walletOwner}}}
	})
	w := f.walletDo(t, http.MethodPost, "/api/sandbox/sb-w/ssh-access")
	if w.Code != http.StatusOK {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
	var got, want daytona.SSHAccess
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(sshAccessBody), &want); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("wallet ssh answer changed: got %+v want %+v", got, want)
	}
}

func sealedBody(blocks bool) string {
	if blocks {
		return "sealed sandbox"
	}
	return "tok-1"
}

func sealedSeen(blocks bool, id string) []string {
	if blocks {
		return []string{"GET /api/sandbox/" + id}
	}
	return []string{"GET /api/sandbox/" + id, "POST /api/sandbox/" + id + "/ssh-access"}
}

func walletSealedSeen(blocks bool, id string) []string {
	if blocks {
		return []string{"GET /api/sandbox/" + id, "GET /api/sandbox/" + id}
	}
	return []string{"GET /api/sandbox/" + id, "GET /api/sandbox/" + id, "POST /api/sandbox/" + id + "/ssh-access"}
}

func countSandboxLookups(seen []string) int {
	n := 0
	for _, s := range seen {
		if strings.HasPrefix(s, "GET /api/sandbox/") {
			n++
		}
	}
	return n
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestAccountRequestsNeverReachASandboxByItsName(t *testing.T) {
	for _, name := range []string{"0b0c6d2e-6c8f-4f0a-9d53-0a2f1c1f7a11", "my-box"} {
		f := newEnterFixture(t, func(string) []daytona.Sandbox {
			return []daytona.Sandbox{{ID: name, State: "started", Labels: map[string]string{
				ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-1"}}}
		})
		f.rt.answerAs = "7e6f5d4c-1111-4222-8333-444455556666"
		for _, c := range [][2]string{
			{http.MethodPost, "/api/sandbox/" + name + "/ssh-access"},
			{http.MethodPost, "/api/toolbox/" + name + "/toolbox/process/execute"},
			{http.MethodPost, "/api/sandbox/" + name + "/stop"},
			{http.MethodDelete, "/api/sandbox/" + name},
		} {
			if w := f.appDo(t, c[0], c[1], c[1], nil); w.Code != http.StatusNotFound {
				t.Errorf("%s %s reached a sandbox by its name: %d %s", c[0], c[1], w.Code, w.Body)
			}
		}
	}
}
