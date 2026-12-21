package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

type ensureTrackingBilling struct {
	mu       sync.Mutex
	ensures  []string
	onCreate []string
	onStop   []string
	onStart  []string
}

func (m *ensureTrackingBilling) OnCreate(_ context.Context, sandboxID, _ string, _, _ int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onCreate = append(m.onCreate, sandboxID)
}
func (m *ensureTrackingBilling) OnStart(_ context.Context, sandboxID, _ string, _, _ int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onStart = append(m.onStart, sandboxID)
}
func (m *ensureTrackingBilling) OnStop(_ context.Context, sandboxID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onStop = append(m.onStop, sandboxID)
}
func (m *ensureTrackingBilling) OnDelete(_ context.Context, _ string)  {}
func (m *ensureTrackingBilling) OnArchive(_ context.Context, _ string) {}
func (m *ensureTrackingBilling) EnsureSession(_ context.Context, sandboxID, _ string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensures = append(m.ensures, sandboxID)
}

func accountSandbox(id string) daytona.Sandbox {
	return daytona.Sandbox{
		ID:    id,
		State: "stopped",
		Labels: map[string]string{
			ownerLabel:       "acct:acc-1",
			billingLabel:     "account",
			principalLabel:   "p1",
			keyLabel:         "0xk",
			orderLabel:       "o1",
			rateLabel:        "1000:2000:3000",
			"0g-billing-mix": "noise",
		},
	}
}

func newSeparationEngine(t *testing.T, sandboxes []daytona.Sandbox, wallet string, admins []string) (*gin.Engine, *ensureTrackingBilling) {
	t.Helper()
	srv, _ := mockDaytona(t, sandboxes)
	dtona := daytona.NewClient(srv.URL, "key")
	bh := &ensureTrackingBilling{}
	h := NewHandler(dtona, bh, nil, nil, nil, nil, nil, nil, nil, "", admins, "", nil, zap.NewNop(), "", nil, nil, 0)
	r := gin.New()
	api := r.Group("/api", func(c *gin.Context) {
		c.Set("wallet_address", wallet)
		c.Next()
	})
	h.Register(api)
	return r, bh
}

func TestAccountSandbox_WalletRoutesForbidden_AdminCovered(t *testing.T) {
	wallet := "0xWALLET"
	admin := "0xADMIN"
	chainSb := daytona.Sandbox{ID: "sb-acct", State: "stopped", Labels: map[string]string{
		ownerLabel:   "acct:acc-1",
		billingLabel: "account",
	}}

	routes := []struct {
		name       string
		method     string
		path       string
		wantWallet int
		wantAdmin  int
	}{
		{"get", http.MethodGet, "/api/sandbox/sb-acct", http.StatusForbidden, http.StatusOK},
		{"delete", http.MethodDelete, "/api/sandbox/sb-acct", http.StatusForbidden, http.StatusOK},
		{"start", http.MethodPost, "/api/sandbox/sb-acct/start", http.StatusForbidden, http.StatusForbidden},
		{"stop", http.MethodPost, "/api/sandbox/sb-acct/stop", http.StatusForbidden, http.StatusOK},
		{"archive", http.MethodPost, "/api/sandbox/sb-acct/archive", http.StatusForbidden, http.StatusOK},
		{"ensure-billing", http.MethodPost, "/api/sandbox/sb-acct/ensure-billing", http.StatusForbidden, http.StatusOK},
		{"ssh-access", http.MethodPost, "/api/sandbox/sb-acct/ssh-access", http.StatusForbidden, http.StatusForbidden},
		{"labels", http.MethodPut, "/api/sandbox/sb-acct/labels", http.StatusForbidden, http.StatusForbidden},
		{"usage", http.MethodGet, "/api/sandbox/sb-acct/usage", http.StatusForbidden, http.StatusServiceUnavailable},
		{"preview-url", http.MethodGet, "/api/sandbox/sb-acct/ports/8080/preview-url", http.StatusForbidden, http.StatusForbidden},
		{"force-stop", http.MethodPost, "/api/sandbox/sb-acct/force-stop", http.StatusForbidden, http.StatusOK},
		{"force-delete", http.MethodDelete, "/api/sandbox/sb-acct/force", http.StatusForbidden, http.StatusOK},
		{"toolbox", http.MethodGet, "/api/toolbox/sb-acct/x", http.StatusForbidden, http.StatusForbidden},
	}

	for _, rt := range routes {
		r, _ := newSeparationEngine(t, []daytona.Sandbox{chainSb}, wallet, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(rt.method, rt.path, nil))
		if w.Code != rt.wantWallet {
			t.Errorf("%s: wallet on account sandbox: got %d want %d", rt.name, w.Code, rt.wantWallet)
		}

		rAdmin, _ := newSeparationEngine(t, []daytona.Sandbox{chainSb}, admin, []string{admin})
		wAdmin := httptest.NewRecorder()
		rAdmin.ServeHTTP(wAdmin, httptest.NewRequest(rt.method, rt.path, nil))
		if wAdmin.Code != rt.wantAdmin {
			t.Errorf("%s: admin on account sandbox: got %d want %d", rt.name, wAdmin.Code, rt.wantAdmin)
		}
	}
}

func TestAccountSandbox_EnsureSessionSkipped(t *testing.T) {
	admin := "0xADMIN"
	sb := accountSandbox("sb-acct")
	r, bh := newSeparationEngine(t, []daytona.Sandbox{sb}, admin, []string{admin})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/sandbox/sb-acct/ensure-billing", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("admin ensure-billing: got %d", w.Code)
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		bh.mu.Lock()
		n := len(bh.ensures)
		bh.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	bh.mu.Lock()
	defer bh.mu.Unlock()
	if len(bh.ensures) != 0 {
		t.Errorf("EnsureSession must be skipped on account sandboxes, got %v", bh.ensures)
	}
}

func TestHandleList_ExcludesAccountSandboxes(t *testing.T) {
	wallet := "0xWALLET"
	chainSb := daytona.Sandbox{ID: "sb-chain", State: "started", Labels: map[string]string{ownerLabel: wallet}}
	sameOwnerLabelled := daytona.Sandbox{ID: "sb-acct2", State: "started", Labels: map[string]string{
		ownerLabel:   wallet,
		billingLabel: "account",
	}}
	r, _ := newSeparationEngine(t, []daytona.Sandbox{chainSb, accountSandbox("sb-acct"), sameOwnerLabelled}, wallet, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/sandbox", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d", w.Code)
	}
	var out []daytona.Sandbox
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 {
		t.Fatalf("want the two chain sandboxes, got %v", out)
	}
	seenChain, seenLabelled := false, false
	for _, s := range out {
		if s.ID == "sb-acct" {
			t.Error("account sandbox leaked into wallet list")
		}
		if s.ID == "sb-chain" {
			seenChain = true
		}
		if s.ID == "sb-acct2" {
			seenLabelled = true
		}
	}
	if !seenChain || !seenLabelled {
		t.Errorf("want the chain and the wallet-owned labelled sandbox listed, got %v", out)
	}
}

func TestCheckOwner_AccountSandboxForbiddenForOwnerMatch(t *testing.T) {
	srv, _ := mockDaytona(t, []daytona.Sandbox{accountSandbox("sb-acct")})
	dtona := daytona.NewClient(srv.URL, "key")
	if err := CheckOwner(context.Background(), dtona, "sb-acct", "acct:acc-1"); err == nil {
		t.Error("a wallet equal to the account owner string must still be refused on an account sandbox")
	}
}

func TestCheckOwner_WalletOwnedLabelledSandboxReachable(t *testing.T) {
	sb := daytona.Sandbox{ID: "sb-wallet", State: "started", Labels: map[string]string{
		ownerLabel: "0xWALLET", billingLabel: "account"}}
	srv, _ := mockDaytona(t, []daytona.Sandbox{sb})
	dtona := daytona.NewClient(srv.URL, "key")
	if err := CheckOwner(context.Background(), dtona, "sb-wallet", "0xWALLET"); err != nil {
		t.Errorf("a wallet-owned sandbox carrying the account label must stay reachable by its owner: %v", err)
	}
	if err := CheckOwner(context.Background(), dtona, "sb-wallet", "0xOTHER"); err == nil {
		t.Error("another wallet must still be refused")
	}
}

func TestBrokerHooks_SkipAccountSandboxes(t *testing.T) {
	var mu sync.Mutex
	var deleted []string
	brokerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			deleted = append(deleted, r.URL.Path)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(brokerSrv.Close)

	srv, _ := mockDaytona(t, []daytona.Sandbox{accountSandbox("sb-acct")})
	dtona := daytona.NewClient(srv.URL, "key")
	key, _ := crypto.GenerateKey()
	admin := "0xADMIN"
	h := NewHandler(dtona, &ensureTrackingBilling{}, nil, nil, nil, nil, nil, nil, nil, "", []string{admin}, "", nil, zap.NewNop(), brokerSrv.URL, key, nil, 0)
	r := gin.New()
	api := r.Group("/api", func(c *gin.Context) {
		c.Set("wallet_address", admin)
		c.Next()
	})
	h.Register(api)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/sandbox/sb-acct/force-stop", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("admin force-stop: got %d", w.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(deleted) != 0 {
		t.Errorf("legacy broker hooks must skip account sandboxes, got %v", deleted)
	}
}
