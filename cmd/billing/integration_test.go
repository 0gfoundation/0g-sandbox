package main

// Component tests: the deposit way from a signed request to the settlement on
// chain, in one process. The provider's handlers, billing, settler, stop
// handler and chain client are the real ones, and so are both contracts
// (internal/chain/simchain). Daytona is made up, Redis is miniredis.

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/auth"
	"github.com/0gfoundation/0g-sandbox/internal/billing"
	"github.com/0gfoundation/0g-sandbox/internal/chain/simchain"
	"github.com/0gfoundation/0g-sandbox/internal/config"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/proxy"
	"github.com/0gfoundation/0g-sandbox/internal/settler"
)

// ── Daytona ──────────────────────────────────────────────────────────────────

// madeUpRuntime answers what a provider asks Daytona: it has one snapshot of
// 2 CPUs and 4 GB, and sandboxes with labels and a state.
type madeUpRuntime struct {
	mu        sync.Mutex
	made      int
	sandboxes map[string]*daytona.Sandbox
	client    *daytona.Client
}

func newMadeUpRuntime(t *testing.T) *madeUpRuntime {
	m := &madeUpRuntime{sandboxes: map[string]*daytona.Sandbox{}}
	mux := http.NewServeMux()
	answer := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	one := func(do func(http.ResponseWriter, *http.Request, *daytona.Sandbox)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if sb := m.sandboxes[r.PathValue("id")]; sb != nil {
				do(w, r, sb)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}
	mux.HandleFunc("GET /api/snapshots/small", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, daytona.Snapshot{ID: "snap-1", Name: "small", State: "active", CPU: 2, Mem: 4, Disk: 10})
	})
	mux.HandleFunc("POST /api/sandbox", func(w http.ResponseWriter, r *http.Request) {
		sb := &daytona.Sandbox{State: "started", CPU: 2, Memory: 4, Disk: 10}
		if err := json.NewDecoder(r.Body).Decode(&struct{ Labels *map[string]string }{&sb.Labels}); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		m.made++
		sb.ID = fmt.Sprintf("sb-%d", m.made)
		m.sandboxes[sb.ID] = sb
		w.WriteHeader(http.StatusCreated)
		answer(w, sb)
	})
	mux.HandleFunc("GET /api/sandbox", func(w http.ResponseWriter, _ *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		answer(w, slices.Collect(maps.Values(m.sandboxes)))
	})
	mux.HandleFunc("GET /api/sandbox/{id}", one(func(w http.ResponseWriter, _ *http.Request, sb *daytona.Sandbox) { answer(w, sb) }))
	mux.HandleFunc("DELETE /api/sandbox/{id}", one(func(_ http.ResponseWriter, _ *http.Request, sb *daytona.Sandbox) { delete(m.sandboxes, sb.ID) }))
	mux.HandleFunc("POST /api/sandbox/{id}/{do}", one(func(_ http.ResponseWriter, r *http.Request, sb *daytona.Sandbox) {
		sb.State = map[string]string{"start": "started", "stop": "stopped", "archive": "archived"}[r.PathValue("do")]
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	m.client = daytona.NewClient(srv.URL, "test-key")
	return m
}

func (m *madeUpRuntime) state(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sb := m.sandboxes[id]; sb != nil {
		return sb.State
	}
	return "gone"
}

func (m *madeUpRuntime) created() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.made
}

// ── The provider ─────────────────────────────────────────────────────────────

func init() { gin.SetMode(gin.TestMode) }

func newRedis(t *testing.T) *redis.Client {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { rdb.Close() })
	return rdb
}

// serve puts the provider's routes behind the wallet's signature.
func serve(t *testing.T, rdb *redis.Client, provider string, h *proxy.Handler) string {
	r := gin.New()
	h.Register(r.Group("/api", auth.MiddlewareWithOptions(rdb, auth.Options{ProviderAddress: provider, Strict: true, RequireRequestBinding: true})))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv.URL
}

// askSigned sends a request the wallet has signed for this provider and this request.
func askSigned(t *testing.T, url, provider string, k *ecdsa.PrivateKey, method, path, body string) (int, map[string]any) {
	t.Helper()
	sum := sha256.Sum256([]byte(body))
	id, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(path, "/api/sandbox"), "/"), "/")
	msg, _ := json.Marshal(auth.SignedRequest{
		Action: method + ":" + path, BodySHA256: hex.EncodeToString(sum[:]), Provider: provider, ResourceID: id,
		ExpiresAt: time.Now().Add(time.Minute).Unix(), Nonce: fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano()), Payload: json.RawMessage(`{}`),
	})
	sig, err := crypto.Sign(auth.HashMessage(msg), k)
	if err != nil {
		t.Fatal(err)
	}
	sig[64] += 27
	req, err := http.NewRequest(method, url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Wallet-Address", crypto.PubkeyToAddress(k.PublicKey).Hex())
	req.Header.Set("X-Signed-Message", base64.StdEncoding.EncodeToString(msg))
	req.Header.Set("X-Wallet-Signature", "0x"+hex.EncodeToString(sig))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		got = map[string]any{"body": string(raw)}
	}
	return resp.StatusCode, got
}

func waitFor(t *testing.T, what string, limit time.Duration, is func() bool) {
	t.Helper()
	for end := time.Now().Add(limit); !is(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("waited %s in vain: %s", limit, what)
		}
	}
}

// depositProvider is a provider as main puts it together, with a chain of its
// own. A second of its sandbox costs 2×1000 + 4×500 = 4000 neuron.
type depositProvider struct {
	*simchain.Chain
	runtime *madeUpRuntime
	rdb     *redis.Client
	url     string
}

func newDepositProvider(t *testing.T, periodSecs int64) *depositProvider {
	p := &depositProvider{Chain: simchain.New(t), runtime: newMadeUpRuntime(t), rdb: newRedis(t)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	onchain, provider, log := p.Client(), p.Provider(), zap.NewNop()
	perCPU, perGB, fee, err := onchain.GetServicePricing(ctx, provider)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Chain: p.Config(), Billing: config.BillingConfig{VoucherIntervalSec: periodSecs, SettleIntervalSec: 1}}
	signer := billing.NewSigner(onchain.ProviderKey(), onchain.ChainID(), onchain.ContractAddress(), provider, p.rdb, onchain, log)
	hooks := billing.NewEventHandler(p.rdb, provider.Hex(), new(big.Int), fee, perCPU, perGB, periodSecs, signer, log)
	stops := make(chan settler.StopSignal, 16)
	go settler.Run(ctx, cfg, p.rdb, onchain, signer, stops, alert.Nop{}, log)
	go runStopHandler(ctx, stops, p.runtime.client, p.rdb, alert.Nop{}, log, nil, productionStopHooks(false))
	go billing.RunGenerator(ctx, p.rdb, hooks, daytonaBillable{p.runtime.client}, nil, log)
	p.url = serve(t, p.rdb, provider.Hex(), proxy.NewHandler(p.runtime.client, hooks, onchain, onchain, onchain, fee, perCPU, perGB, new(big.Int), provider.Hex(), nil, "", p.rdb, log, "", onchain.ProviderKey(), onchain.ProviderKey(), periodSecs))
	return p
}

func (p *depositProvider) ask(t *testing.T, k *ecdsa.PrivateKey, method, path, body string) (int, map[string]any) {
	t.Helper()
	return askSigned(t, p.url, p.Provider().Hex(), k, method, path, body)
}

// onChain is what the wallet still has at the contract and what the provider earned.
func (p *depositProvider) onChain(t *testing.T, k *ecdsa.PrivateKey) (left, earned int64) {
	t.Helper()
	b, err := p.Settlement.GetBalance(&bind.CallOpts{}, crypto.PubkeyToAddress(k.PublicKey), p.Provider())
	if err != nil {
		t.Fatal(err)
	}
	e, err := p.Settlement.GetProviderEarnings(&bind.CallOpts{}, p.Provider())
	if err != nil {
		t.Fatal(err)
	}
	return b.Balance.Int64(), e.Int64()
}

func (p *depositProvider) waitLeft(t *testing.T, k *ecdsa.PrivateKey, deposit, want int64) {
	t.Helper()
	var left, earned int64
	waitFor(t, fmt.Sprintf("%d neuron left on chain", want), 30*time.Second, func() bool {
		left, earned = p.onChain(t, k)
		return left <= want
	})
	if left != want || left+earned != deposit {
		t.Fatalf("on chain %d are left and %d earned, want %d and %d", left, earned, want, deposit-want)
	}
}

// ── The deposit way ──────────────────────────────────────────────────────────

// A create costs the fee and the first period, a start the period that begins.
func TestComponent_HappyPath(t *testing.T) {
	t.Parallel()
	p := newDepositProvider(t, 60)
	k := p.Wallet()
	p.Deposit(k, 1_000_000)
	p.Acknowledge(k)

	code, made := p.ask(t, k, "POST", "/api/sandbox", `{"snapshot":"small"}`)
	id, _ := made["id"].(string)
	if code >= 300 || p.runtime.state(id) != "started" {
		t.Fatalf("create: %d %v, the runtime says %s", code, made, p.runtime.state(id))
	}
	p.waitLeft(t, k, 1_000_000, 1_000_000-1_000-240_000)

	if code, got := p.ask(t, k, "POST", "/api/sandbox/"+id+"/stop", ""); code != http.StatusOK || p.runtime.state(id) != "stopped" {
		t.Fatalf("stop: %d %v, the runtime says %s", code, got, p.runtime.state(id))
	}
	waitFor(t, "the stop closes the session", 5*time.Second, func() bool { return p.rdb.Exists(context.Background(), "billing:compute:"+id).Val() == 0 })
	if code, got := p.ask(t, k, "POST", "/api/sandbox/"+id+"/start", ""); code != http.StatusOK || p.runtime.state(id) != "started" {
		t.Fatalf("start: %d %v, the runtime says %s", code, got, p.runtime.state(id))
	}
	p.waitLeft(t, k, 1_000_000, 1_000_000-1_000-2*240_000)
	if code, got := p.ask(t, k, "DELETE", "/api/sandbox/"+id, ""); code != http.StatusOK || p.runtime.state(id) != "gone" {
		t.Fatalf("delete: %d %v, the runtime says %s", code, got, p.runtime.state(id))
	}
}

// The deposit covers the create and three periods of a second each: the
// sandbox runs for them, is archived when the fourth cannot be paid, and does
// not start again.
func TestComponent_InsufficientBalance(t *testing.T) {
	t.Parallel()
	p := newDepositProvider(t, 1)
	k := p.Wallet()
	p.Deposit(k, 1_000+3*4_000)
	p.Acknowledge(k)

	code, made := p.ask(t, k, "POST", "/api/sandbox", `{"snapshot":"small"}`)
	id, _ := made["id"].(string)
	if code >= 300 {
		t.Fatalf("create: %d %v", code, made)
	}
	waitFor(t, "the sandbox is archived", 60*time.Second, func() bool { return p.runtime.state(id) == "archived" })
	p.waitLeft(t, k, 13_000, 0)
	waitFor(t, "session and stop marker are gone", 5*time.Second, func() bool {
		return p.rdb.Exists(context.Background(), "billing:compute:"+id, "stop:sandbox:"+id).Val() == 0
	})
	if code, got := p.ask(t, k, "POST", "/api/sandbox/"+id+"/start", ""); code != http.StatusPaymentRequired || p.runtime.state(id) != "archived" {
		t.Fatalf("a start without money: %d %v, the runtime says %s", code, got, p.runtime.state(id))
	}
}

// Without the user's word on the app, or without enough money, the runtime is
// not even asked.
func TestComponent_CreateRefused(t *testing.T) {
	t.Parallel()
	p := newDepositProvider(t, 60)
	k := p.Wallet()
	p.Deposit(k, 240_999)
	for _, want := range []string{"TEE signer not acknowledged", "insufficient balance"} {
		if code, got := p.ask(t, k, "POST", "/api/sandbox", `{"snapshot":"small"}`); code != http.StatusPaymentRequired || got["error"] != want {
			t.Fatalf("create: %d %v, want 402 %q", code, got, want)
		}
		p.Acknowledge(k)
	}
	if n := p.runtime.created(); n != 0 {
		t.Fatalf("the runtime made %d sandboxes", n)
	}
	p.Deposit(k, 1)
	if code, got := p.ask(t, k, "POST", "/api/sandbox", `{"snapshot":"small"}`); code >= 300 {
		t.Fatalf("create with exactly enough: %d %v", code, got)
	}
}

// ── Without a chain ──────────────────────────────────────────────────────────

type noopBillingHooks struct{}

func (noopBillingHooks) OnCreate(context.Context, string, string, int, int) {}
func (noopBillingHooks) OnStart(context.Context, string, string, int, int)  {}
func (noopBillingHooks) OnStop(context.Context, string)                     {}
func (noopBillingHooks) OnDelete(context.Context, string)                   {}
func (noopBillingHooks) OnArchive(context.Context, string)                  {}
func (noopBillingHooks) EnsureSession(context.Context, string, string)      {}

const someProvider = "0x00000000000000000000000000000000000000aA"

func testWallet(t *testing.T) *ecdsa.PrivateKey {
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestComponent_OwnershipFiltering(t *testing.T) {
	runtime, rdb := newMadeUpRuntime(t), newRedis(t)
	url := serve(t, rdb, someProvider, proxy.NewHandler(runtime.client, noopBillingHooks{}, nil, nil, nil, new(big.Int), new(big.Int), new(big.Int), new(big.Int), someProvider, nil, "", rdb, zap.NewNop(), "", nil, nil, 60))
	a, b := testWallet(t), testWallet(t)
	made := map[*ecdsa.PrivateKey]string{}
	for _, k := range []*ecdsa.PrivateKey{a, b} {
		code, sb := askSigned(t, url, someProvider, k, "POST", "/api/sandbox", `{"snapshot":"small","labels":{"daytona-owner":"0x01"}}`)
		if made[k], _ = sb["id"].(string); code >= 300 || made[k] == "" {
			t.Fatalf("create: %d %v", code, sb)
		}
	}
	for k, other := range map[*ecdsa.PrivateKey]*ecdsa.PrivateKey{a: b, b: a} {
		if _, list := askSigned(t, url, someProvider, k, "GET", "/api/sandbox", ""); !strings.Contains(fmt.Sprint(list), made[k]) || strings.Contains(fmt.Sprint(list), made[other]) {
			t.Errorf("the owner of %s is shown %v", made[k], list)
		}
		for _, c := range []struct {
			method, path string
			want         int
		}{
			{"GET", "/api/sandbox/" + made[k], http.StatusOK},
			{"GET", "/api/sandbox/" + made[other], http.StatusForbidden},
			{"POST", "/api/sandbox/" + made[other] + "/stop", http.StatusForbidden},
			{"DELETE", "/api/sandbox/" + made[other], http.StatusForbidden},
		} {
			if code, got := askSigned(t, url, someProvider, k, c.method, c.path, ""); code != c.want {
				t.Errorf("%s %s by the owner of %s: %d %v, want %d", c.method, c.path, made[k], code, got, c.want)
			}
		}
	}
	if runtime.state(made[a]) != "started" || runtime.state(made[b]) != "started" {
		t.Errorf("the sandboxes are %s and %s", runtime.state(made[a]), runtime.state(made[b]))
	}
}

// madeUpBroker takes down what a provider tells the deposit broker (cmd/broker).
type madeUpBroker struct {
	mu    sync.Mutex
	heard []string
	url   string
	topUp func()
}

func newMadeUpBroker(t *testing.T) *madeUpBroker {
	b := &madeUpBroker{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SandboxID string `json:"sandbox_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		b.mu.Lock()
		defer b.mu.Unlock()
		b.heard = append(b.heard, strings.TrimSpace(r.Method+" "+strings.TrimPrefix(r.URL.Path, "/api/session")+" "+body.SandboxID))
		if b.topUp != nil {
			b.topUp()
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	t.Cleanup(srv.Close)
	b.url = srv.URL
	return b
}

func (b *madeUpBroker) has(what string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Contains(b.heard, what)
}

func TestComponent_BrokerHearsOfCreateAndDelete(t *testing.T) {
	runtime, rdb, broker, k := newMadeUpRuntime(t), newRedis(t), newMadeUpBroker(t), testWallet(t)
	url := serve(t, rdb, someProvider, proxy.NewHandler(runtime.client, noopBillingHooks{}, nil, nil, nil, new(big.Int), new(big.Int), new(big.Int), new(big.Int), someProvider, nil, "", rdb, zap.NewNop(), broker.url, testWallet(t), nil, 60))
	if code, got := askSigned(t, url, someProvider, k, "POST", "/api/sandbox", `{"snapshot":"small"}`); code >= 300 {
		t.Fatalf("create: %d %v", code, got)
	}
	waitFor(t, "the broker hears of the create", 3*time.Second, func() bool { return broker.has("POST  sb-1") })
	if code, got := askSigned(t, url, someProvider, k, "DELETE", "/api/sandbox/sb-1", ""); code != http.StatusOK {
		t.Fatalf("delete: %d %v", code, got)
	}
	waitFor(t, "the broker hears of the delete", 3*time.Second, func() bool { return broker.has("DELETE /sb-1") })
}

type movableBalance struct{ atomic.Int64 }

func (b *movableBalance) GetBalance(context.Context, common.Address, common.Address) (*big.Int, error) {
	return big.NewInt(b.Load()), nil
}

// A start that the balance does not cover waits for the broker's top-up.
func TestComponent_BrokerTopUpOnStart(t *testing.T) {
	runtime, rdb, broker, k := newMadeUpRuntime(t), newRedis(t), newMadeUpBroker(t), testWallet(t)
	balance := &movableBalance{}
	balance.Store(1_000)
	h := proxy.NewHandler(runtime.client, noopBillingHooks{}, balance, nil, nil, new(big.Int), big.NewInt(1), big.NewInt(1), new(big.Int), someProvider, nil, "", rdb, zap.NewNop(), broker.url, testWallet(t), nil, 60)
	url := serve(t, rdb, someProvider, h)
	if code, got := askSigned(t, url, someProvider, k, "POST", "/api/sandbox", `{"snapshot":"small"}`); code >= 300 {
		t.Fatalf("create: %d %v", code, got)
	}
	waitFor(t, "the broker hears of the create", 3*time.Second, func() bool { return broker.has("POST  sb-1") })
	balance.Store(0)
	broker.mu.Lock()
	broker.heard = nil
	broker.mu.Unlock()
	if code, got := askSigned(t, url, someProvider, k, "POST", "/api/sandbox/sb-1/start", ""); code != http.StatusPaymentRequired {
		t.Fatalf("a start without a top-up: %d %v", code, got)
	}
	broker.mu.Lock()
	broker.topUp = func() { balance.Store(1_000) }
	broker.mu.Unlock()
	if code, got := askSigned(t, url, someProvider, k, "POST", "/api/sandbox/sb-1/start", ""); code != http.StatusOK {
		t.Fatalf("a start with a top-up: %d %v", code, got)
	}
	if !broker.has("POST  sb-1") {
		t.Errorf("the broker heard %q", broker.heard)
	}
}
