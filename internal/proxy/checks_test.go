package proxy

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/billing"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func init() { issuerPause = 5 * time.Millisecond }

type slowChain struct {
	takes   time.Duration
	acked   bool
	balance *big.Int
	onRead  func()
	breaks  bool
	reads   atomic.Int32
}

func (s *slowChain) IsAcknowledged(ctx context.Context, _ common.Address) (bool, error) {
	if s.breaks {
		panic("a nil pointer")
	}
	return s.acked, s.pass(ctx)
}

func (s *slowChain) GetBalance(ctx context.Context, _, _ common.Address) (*big.Int, error) {
	s.reads.Add(1)
	if s.onRead != nil {
		s.onRead()
	}
	return s.balance, s.pass(ctx)
}

func (s *slowChain) pass(ctx context.Context) error {
	select {
	case <-time.After(s.takes):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func onSlowChain(t *testing.T, s *slowChain) (*Handler, *gin.Engine, *atomic.Int32) {
	t.Helper()
	h, r, _, created := newSealedCreateFixture(t)
	h.rdb = redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = h.rdb.Close() })
	h.balCheck, h.ackCheck = s, s
	h.createFee, h.computePricePerSec = big.NewInt(11), new(big.Int)
	h.SealIssuer = func(ctx context.Context) (SealIssuer, error) { return testSealIssuer(), s.pass(ctx) }
	return h, r, created
}

func post(r *gin.Engine, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return w
}

const sealedCreate = `{"snapshot":"sealed","sealed":true}`

func TestASealedCreateAsksTheChainEverythingAtOnce(t *testing.T) {
	s := &slowChain{takes: 300 * time.Millisecond, acked: true, balance: big.NewInt(1000)}
	_, r, created := onSlowChain(t, s)
	began := time.Now()
	if w := post(r, "/api/sandbox", sealedCreate); w.Code != http.StatusOK || created.Load() != 1 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if took := time.Since(began); took > 2*s.takes {
		t.Fatalf("three answers of %s each took %s", s.takes, took)
	}
}

func TestAStartAsksTheChainBothAtOnce(t *testing.T) {
	s := &slowChain{takes: 300 * time.Millisecond, acked: true, balance: big.NewInt(1000)}
	srv, _ := mockDaytona(t, []daytona.Sandbox{{ID: "sb-1", CPU: 2, Memory: 4, State: "stopped", Labels: map[string]string{"daytona-owner": "0xW"}}})
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	r := gin.New()
	NewHandler(daytona.NewClient(srv.URL, "test-key"), &mockBilling{}, s, s, nil, big.NewInt(100), big.NewInt(1), new(big.Int), new(big.Int),
		"0xPROV", nil, "", rdb, zap.NewNop(), "", nil, nil, 60).
		Register(r.Group("/api", func(c *gin.Context) { c.Set("wallet_address", "0xW"); c.Next() }))
	began := time.Now()
	if w := post(r, "/api/sandbox/sb-1/start", ""); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if took := time.Since(began); took > 2*s.takes {
		t.Fatalf("two answers of %s each took %s", s.takes, took)
	}

	s.acked = false
	before := billing.GetReserved(context.Background(), rdb, "0xW", "0xPROV")
	if w := post(r, "/api/sandbox/sb-1/start", ""); w.Code != http.StatusPaymentRequired || !strings.Contains(w.Body.String(), "not acknowledged") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if left := billing.GetReserved(context.Background(), rdb, "0xW", "0xPROV"); left.Cmp(before) != 0 {
		t.Fatalf("a refused start keeps %s reserved, before it %s", left, before)
	}
}

func TestTheMoneyIsReservedBeforeTheBalanceIsRead(t *testing.T) {
	s := &slowChain{acked: true, balance: big.NewInt(1000)}
	h, r, _ := onSlowChain(t, s)
	var reserved *big.Int
	s.onRead = func() { reserved = billing.GetReserved(context.Background(), h.rdb, "0xOWNER", h.providerAddress) }
	if w := post(r, "/api/sandbox", sealedCreate); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if reserved == nil || reserved.Int64() != 11 {
		t.Fatalf("%v was reserved when the balance was read", reserved)
	}
}

func TestACreateIsRefusedForTheFirstReasonAndHoldsNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*Handler, *slowChain)
		body   string
		code   int
		says   string
	}{
		"nothing acknowledged, no money, no such snapshot's image": {func(h *Handler, s *slowChain) { s.acked, s.balance = false, new(big.Int) }, sealedCreate, http.StatusPaymentRequired, "not acknowledged"},
		"no money, no issuer": {func(h *Handler, s *slowChain) {
			s.balance = new(big.Int)
			h.SealIssuer = func(context.Context) (SealIssuer, error) { return SealIssuer{}, errors.New("no node") }
		}, sealedCreate, http.StatusPaymentRequired, "insufficient balance"},
		"no issuer": {func(h *Handler, _ *slowChain) {
			h.SealIssuer = func(context.Context) (SealIssuer, error) { return SealIssuer{}, errors.New("no node") }
		}, sealedCreate, http.StatusServiceUnavailable, "sealed issuer authentication unavailable"},
		"a check that breaks": {func(_ *Handler, s *slowChain) { s.breaks = true }, sealedCreate, http.StatusBadGateway, "acknowledgement check failed"},
	} {
		t.Run(name, func(t *testing.T) {
			s := &slowChain{takes: 20 * time.Millisecond, acked: true, balance: big.NewInt(1000)}
			h, r, created := onSlowChain(t, s)
			tc.change(h, s)
			w := post(r, "/api/sandbox", tc.body)
			if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.says) || created.Load() != 0 {
				t.Fatalf("%d %s, %d created", w.Code, w.Body.String(), created.Load())
			}
			if left := billing.GetReserved(context.Background(), h.rdb, "0xOWNER", h.providerAddress); left.Sign() != 0 {
				t.Fatalf("%s stays reserved", left)
			}
		})
	}
}

func TestANodeThatIsBehindForAMomentRefusesNoCreate(t *testing.T) {
	s := &slowChain{acked: true, balance: big.NewInt(1000)}
	h, r, created := onSlowChain(t, s)
	var reads atomic.Int32
	h.SealIssuer = func(context.Context) (SealIssuer, error) {
		if reads.Add(1) < issuerTries {
			return SealIssuer{}, errors.New("header not found")
		}
		return testSealIssuer(), nil
	}
	if w := post(r, "/api/sandbox", sealedCreate); w.Code != http.StatusOK || created.Load() != 1 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	h.SealIssuer = func(context.Context) (SealIssuer, error) {
		reads.Add(1)
		return SealIssuer{}, errors.New("header not found")
	}
	reads.Store(0)
	if w := post(r, "/api/sandbox", sealedCreate); w.Code != http.StatusServiceUnavailable || created.Load() != 1 || reads.Load() != issuerTries {
		t.Fatalf("%d %s after %d reads", w.Code, w.Body.String(), reads.Load())
	}
}

func TestACheckThatBreaksIsToldApartFromAClientWhoLeft(t *testing.T) {
	h, r, created := onSlowChain(t, &slowChain{acked: true, balance: big.NewInt(1000)})
	h.SealIssuer = func(context.Context) (SealIssuer, error) { panic("a nil pointer") }
	if w := post(r, "/api/sandbox", sealedCreate); w.Code != http.StatusInternalServerError || created.Load() != 0 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if left := billing.GetReserved(context.Background(), h.rdb, "0xOWNER", h.providerAddress); left.Sign() != 0 {
		t.Fatalf("%s stays reserved", left)
	}
}

func TestAnIssuerReadLongAgoIsReadAnewBeforeSigning(t *testing.T) {
	h := &Handler{log: zap.NewNop()}
	var reads atomic.Uint64
	h.SealIssuer = func(context.Context) (SealIssuer, error) {
		issuer := testSealIssuer()
		issuer.RegisteredAt = reads.Add(1)
		return issuer, nil
	}
	for at, want := range map[time.Duration]uint64{0: 7, issuerStaysFresh + time.Second: 1} {
		reads.Store(0)
		issuer := testSealIssuer()
		issuer.RegisteredAt = 7
		asked := begin(h.log, func() (issuerRead, error) { return issuerRead{issuer: issuer, at: time.Now().Add(-at)}, nil })
		if got, err := h.currentIssuer(context.Background(), asked); err != nil || got.RegisteredAt != want {
			t.Fatalf("read %s ago: %+v %v", at, got, err)
		}
	}
}
